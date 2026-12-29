package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// iam:PassRole on the role a configuration call passes, under iam.enforce:
// EventBridge PutRule and PutTargets (RoleArn), SNS CreateTopic and
// SetTopicAttributes (a delivery-status role), SNS Subscribe and
// SetSubscriptionAttributes (SubscriptionRoleArn) and S3
// PutBucketReplication (Role). The Service Authorization Reference lists
// iam:PassRole for each with iam:PassedToService fixed to the service's
// principal (iam-enforcement-surfaces.md 10.2), and it applies only when a
// role is passed (10.4). No recording refuses one of these calls: that the
// refusal is the service's own denial identity in the documented grammar,
// answered after validation and before the resource is looked up, is
// inferred (switches events.passrole.denied, sns.passrole.denied and
// s3.passrole.denied, 12.8; recording case IAM-ENF-45, 13.39).

const (
	roleHanded = "arn:aws:iam::000000000000:role/passed"
	// passRoleDenied is the documented grammar's implicit denial of
	// iam:PassRole on roleHanded for the user u (4.1), as AWS recorded it
	// for Lambda (testdata/parity/lambda/IAM-ENF/26-no-passrole.json).
	passRoleDenied = "User: " + userU + " is not authorized to perform: iam:PassRole on resource: " + roleHanded +
		" because no identity-based policy allows the iam:PassRole action"
)

// passer is the caller's policy: every action of the service prefix and,
// unless passedTo is "", iam:PassRole on roleHanded when it is passed to
// the service principal passedTo.
func passer(prefix, passedTo string) string {
	pass := ""
	if passedTo != "" {
		pass = `,{"Effect":"Allow","Action":"iam:PassRole","Resource":"` + roleHanded + `","Condition":{"StringEquals":{"iam:PassedToService":"` + passedTo + `"}}}`
	}
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"` + prefix + `:*","Resource":"*"}` + pass + `]}`
}

// eventsAs sends an EventBridge action signed by s.
func eventsAs(t *testing.T, s signer, endpoint, action, body string) wire {
	t.Helper()
	return jsonCall(t, s, endpoint, "events", "1.1", "AWSEvents."+action, body)
}

// snsAs sends an SNS action signed by s.
func snsAs(t *testing.T, s signer, endpoint string, form url.Values) wire {
	t.Helper()
	form.Set("Version", "2010-03-31")
	return queryCall(t, s, endpoint, "sns", form)
}

// replication is a PutBucketReplication body that passes roleHanded.
const replication = `<ReplicationConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Role>` + roleHanded + `</Role>` +
	`<Rule><ID>all</ID><Status>Enabled</Status><Prefix></Prefix><Destination><Bucket>arn:aws:s3:::passrole-dst</Bucket></Destination></Rule></ReplicationConfiguration>`

// versionedBucket creates the bucket passrole-src with versioning enabled,
// which a replication configuration needs, as root.
func versionedBucket(t *testing.T, endpoint string) {
	t.Helper()
	if w := s3Put(t, dummy, endpoint+"/passrole-src", "", nil); w.status != http.StatusOK {
		t.Fatalf("CreateBucket = %d %s", w.status, w.body)
	}
	const enabled = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>`
	if w := s3Put(t, dummy, endpoint+"/passrole-src?versioning", enabled, nil); w.status != http.StatusOK {
		t.Fatalf("PutBucketVersioning = %d %s", w.status, w.body)
	}
}

// eventsPasses are the EventBridge calls that pass roleHanded, by name:
// a rule with a RoleArn and a target with one on the rule base.
func eventsPasses(t *testing.T, endpoint string) map[string]func(signer) wire {
	t.Helper()
	return map[string]func(signer) wire{
		"PutRule": func(s signer) wire {
			return eventsAs(t, s, endpoint, "PutRule", `{"Name":"roled","EventPattern":"{\"source\":[\"app\"]}","RoleArn":"`+roleHanded+`"}`)
		},
		"PutTargets": func(s signer) wire {
			return eventsAs(t, s, endpoint, "PutTargets",
				`{"Rule":"base","Targets":[{"Id":"plain","Arn":"arn:aws:sqs:us-east-1:000000000000:q"},{"Id":"roled","Arn":"arn:aws:sqs:us-east-1:000000000000:q","RoleArn":"`+roleHanded+`"}]}`)
		},
	}
}

// Under enforce a caller allowed every events action and no iam:PassRole
// is refused a PutRule and a PutTargets that pass a role, with
// EventBridge's denial identity (AccessDeniedException at 400, switch
// events.denial.status) naming iam:PassRole on the role, and nothing is
// stored: of the two targets of the refused PutTargets, the one without a
// role is not stored either. The same calls without a role are served. A
// grant of the pass to another service still refuses, and one to
// events.amazonaws.com admits both: the pass carries iam:PassedToService
// events.amazonaws.com (iam-enforcement-surfaces.md 8.4, 10.2).
func TestEventBridgeRefusesARoleTheCallerMayNotPass(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	eventsCall(t, endpoint, "PutRule", `{"Name":"base","EventPattern":"{\"source\":[\"app\"]}"}`)
	calls := eventsPasses(t, endpoint)
	wantDenied := func(what string, w wire) {
		t.Helper()
		var body struct{ Message string }
		if err := json.Unmarshal([]byte(w.body), &body); err != nil || w.status != http.StatusBadRequest || jsonType(w) != "AccessDeniedException" || body.Message != passRoleDenied {
			t.Errorf("%s = %d %s, want 400 AccessDeniedException %q", what, w.status, w.body, passRoleDenied)
		}
	}

	putUserPolicy(t, endpoint, passer("events", ""))
	for _, name := range []string{"PutRule", "PutTargets"} {
		wantDenied(name+" without iam:PassRole", calls[name](u))
	}
	if w := eventsAs(t, dummy, endpoint, "DescribeRule", `{"Name":"roled"}`); w.status != http.StatusBadRequest || jsonType(w) != "ResourceNotFoundException" {
		t.Errorf("the refused PutRule left a rule: DescribeRule = %d %s", w.status, w.body)
	}
	listed := eventsAs(t, dummy, endpoint, "ListTargetsByRule", `{"Rule":"base"}`)
	var targets struct{ Targets []json.RawMessage }
	if err := json.Unmarshal([]byte(listed.body), &targets); err != nil || listed.status != http.StatusOK || len(targets.Targets) != 0 {
		t.Errorf("the refused PutTargets left targets: ListTargetsByRule = %d %s", listed.status, listed.body)
	}
	if w := eventsAs(t, u, endpoint, "PutRule", `{"Name":"plain","EventPattern":"{\"source\":[\"app\"]}"}`); w.status != http.StatusOK {
		t.Errorf("PutRule without a RoleArn = %d %s, want 200: no role is passed", w.status, w.body)
	}
	if w := eventsAs(t, u, endpoint, "PutTargets", `{"Rule":"plain","Targets":[{"Id":"q","Arn":"arn:aws:sqs:us-east-1:000000000000:q"}]}`); w.status != http.StatusOK {
		t.Errorf("PutTargets without a RoleArn = %d %s, want 200: no role is passed", w.status, w.body)
	}

	putUserPolicy(t, endpoint, passer("events", "lambda.amazonaws.com"))
	for _, name := range []string{"PutRule", "PutTargets"} {
		wantDenied(name+" with iam:PassRole to lambda.amazonaws.com", calls[name](u))
	}
	putUserPolicy(t, endpoint, passer("events", "events.amazonaws.com"))
	for _, name := range []string{"PutRule", "PutTargets"} {
		if w := calls[name](u); w.status != http.StatusOK {
			t.Errorf("%s with iam:PassRole to events.amazonaws.com = %d %s, want 200", name, w.status, w.body)
		}
	}
}

// iam:PassedToService is a key of the iam:PassRole evaluation alone: the
// Service Authorization Reference lists it on the iam:PassRole row of
// PutTargets and not on events:PutTargets
// (iam-enforcement-surfaces.md 10.2). So a Deny of events:PutTargets
// conditioned on it never matches, the key being absent there, and the
// same condition on a Deny of iam:PassRole refuses the pass.
func TestPassedToServiceIsAKeyOfThePassAlone(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	eventsCall(t, endpoint, "PutRule", `{"Name":"base","EventPattern":"{\"source\":[\"app\"]}"}`)
	put := eventsPasses(t, endpoint)["PutTargets"]
	policy := func(denied string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["events:*","iam:PassRole"],"Resource":"*"},` +
			`{"Effect":"Deny","Action":"` + denied + `","Resource":"*","Condition":{"StringEquals":{"iam:PassedToService":"events.amazonaws.com"}}}]}`
	}

	putUserPolicy(t, endpoint, policy("events:PutTargets"))
	if w := put(u); w.status != http.StatusOK {
		t.Errorf("PutTargets under a Deny of events:PutTargets on iam:PassedToService = %d %s, want 200: events:PutTargets carries no such key", w.status, w.body)
	}
	putUserPolicy(t, endpoint, policy("iam:PassRole"))
	const explicit = "User: " + userU + " is not authorized to perform: iam:PassRole on resource: " + roleHanded + " with an explicit deny in an identity-based policy"
	var body struct{ Message string }
	if w := put(u); json.Unmarshal([]byte(w.body), &body) != nil || w.status != http.StatusBadRequest || jsonType(w) != "AccessDeniedException" || body.Message != explicit {
		t.Errorf("PutTargets under a Deny of iam:PassRole on iam:PassedToService = %d %s, want 400 AccessDeniedException %q", w.status, w.body, explicit)
	}
}

// snsPasses are the SNS calls that pass roleHanded, in order: a topic
// created with a delivery-status role, one set on the topic base, and a
// SubscriptionRoleArn at Subscribe and on the subscription sub.
func snsPasses(t *testing.T, endpoint, sub string) []struct {
	name string
	send func(signer) wire
} {
	t.Helper()
	const base = "arn:aws:sns:us-east-1:000000000000:base"
	return []struct {
		name string
		send func(signer) wire
	}{
		{"CreateTopic", func(s signer) wire {
			return snsAs(t, s, endpoint, url.Values{
				"Action": {"CreateTopic"}, "Name": {"roled"},
				"Attributes.entry.1.key": {"LambdaFailureFeedbackRoleArn"}, "Attributes.entry.1.value": {roleHanded},
			})
		}},
		{"SetTopicAttributes", func(s signer) wire {
			return snsAs(t, s, endpoint, url.Values{
				"Action": {"SetTopicAttributes"}, "TopicArn": {base},
				"AttributeName": {"SQSSuccessFeedbackRoleArn"}, "AttributeValue": {roleHanded},
			})
		}},
		{"Subscribe", func(s signer) wire {
			return snsAs(t, s, endpoint, url.Values{
				"Action": {"Subscribe"}, "TopicArn": {base}, "Protocol": {"sqs"},
				"Endpoint":               {"arn:aws:sqs:us-east-1:000000000000:roled"},
				"Attributes.entry.1.key": {"SubscriptionRoleArn"}, "Attributes.entry.1.value": {roleHanded},
			})
		}},
		{"SetSubscriptionAttributes", func(s signer) wire {
			return snsAs(t, s, endpoint, url.Values{
				"Action": {"SetSubscriptionAttributes"}, "SubscriptionArn": {sub},
				"AttributeName": {"SubscriptionRoleArn"}, "AttributeValue": {roleHanded},
			})
		}},
	}
}

// snsFixtures creates, as root, the topic base and a subscription of a
// queue to it, and returns the subscription's ARN.
func snsFixtures(t *testing.T, endpoint string) string {
	t.Helper()
	if w := snsAs(t, dummy, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"base"}}); w.status != http.StatusOK {
		t.Fatalf("CreateTopic = %d %s", w.status, w.body)
	}
	subscribed := snsAs(t, dummy, endpoint, url.Values{
		"Action": {"Subscribe"}, "TopicArn": {"arn:aws:sns:us-east-1:000000000000:base"},
		"Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-east-1:000000000000:q"},
	})
	if subscribed.status != http.StatusOK {
		t.Fatalf("Subscribe = %d %s", subscribed.status, subscribed.body)
	}
	return xmlElement(t, subscribed.body, "SubscriptionArn")
}

// Under enforce a caller allowed every sns action and no iam:PassRole is
// refused each SNS call that passes a role, with SNS's denial identity
// (AuthorizationError, Sender, 403) and iam:PassRole spelled as IAM spells
// it, and nothing is stored. A call that passes no role is served, and a
// grant of the pass to sns.amazonaws.com admits all four
// (iam-enforcement-surfaces.md 10.2, 10.4).
func TestSNSRefusesARoleTheCallerMayNotPass(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	calls := snsPasses(t, endpoint, snsFixtures(t, endpoint))

	putUserPolicy(t, endpoint, passer("sns", ""))
	for _, c := range calls {
		w := c.send(u)
		if e := parseXMLError(t, w); w.status != http.StatusForbidden || e.Code != "AuthorizationError" || e.Type != "Sender" || e.Message != passRoleDenied {
			t.Errorf("%s without iam:PassRole = %d %s, want 403 AuthorizationError %q", c.name, w.status, w.body, passRoleDenied)
		}
	}
	if w := snsAs(t, dummy, endpoint, url.Values{"Action": {"GetTopicAttributes"}, "TopicArn": {"arn:aws:sns:us-east-1:000000000000:roled"}}); w.status != http.StatusNotFound {
		t.Errorf("the refused CreateTopic left a topic: GetTopicAttributes = %d %s", w.status, w.body)
	}
	if w := snsAs(t, dummy, endpoint, url.Values{"Action": {"GetTopicAttributes"}, "TopicArn": {"arn:aws:sns:us-east-1:000000000000:base"}}); strings.Contains(w.body, roleHanded) {
		t.Errorf("the refused SetTopicAttributes stored the role: %s", w.body)
	}
	if w := snsAs(t, u, endpoint, url.Values{
		"Action": {"SetTopicAttributes"}, "TopicArn": {"arn:aws:sns:us-east-1:000000000000:base"},
		"AttributeName": {"DisplayName"}, "AttributeValue": {"x"},
	}); w.status != http.StatusOK {
		t.Errorf("SetTopicAttributes DisplayName = %d %s, want 200: no role is passed", w.status, w.body)
	}

	putUserPolicy(t, endpoint, passer("sns", "sns.amazonaws.com"))
	for _, c := range calls {
		if w := c.send(u); w.status != http.StatusOK {
			t.Errorf("%s with iam:PassRole to sns.amazonaws.com = %d %s, want 200", c.name, w.status, w.body)
		}
	}
}

// Under enforce a caller allowed every s3 action and no iam:PassRole is
// refused a PutBucketReplication, with S3's denial identity (AccessDenied,
// 403) and IAM's text for its own action, as S3 relays KMS's
// (iam-enforcement-surfaces.md 3.2), and no configuration is stored; a
// grant of the pass to s3.amazonaws.com admits it (10.2).
func TestS3RefusesAReplicationRoleTheCallerMayNotPass(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	versionedBucket(t, endpoint)

	putUserPolicy(t, endpoint, passer("s3", ""))
	w := s3Put(t, u, endpoint+"/passrole-src?replication", replication, nil)
	// A served put answers no body, which is not an error document.
	denied := w.status == http.StatusForbidden
	if denied {
		e := parseXMLError(t, w)
		denied = e.S3Code == "AccessDenied" && e.S3Message == passRoleDenied
	}
	if !denied {
		t.Errorf("PutBucketReplication without iam:PassRole = %d %s, want 403 AccessDenied %q", w.status, w.body, passRoleDenied)
	}
	if got := s3Call(t, dummy, http.MethodGet, endpoint+"/passrole-src?replication", ""); got.status != http.StatusNotFound {
		t.Errorf("the refused PutBucketReplication left a configuration: GetBucketReplication = %d %s", got.status, got.body)
	}

	putUserPolicy(t, endpoint, passer("s3", "s3.amazonaws.com"))
	if w := s3Put(t, u, endpoint+"/passrole-src?replication", replication, nil); w.status != http.StatusOK {
		t.Errorf("PutBucketReplication with iam:PassRole to s3.amazonaws.com = %d %s, want 200", w.status, w.body)
	}
}

// passEverywhere makes, as u, one role-passing call of each service and
// fails the test unless each is served.
func passEverywhere(t *testing.T, endpoint string, u signer) {
	t.Helper()
	eventsCall(t, endpoint, "PutRule", `{"Name":"base","EventPattern":"{\"source\":[\"app\"]}"}`)
	sub := snsFixtures(t, endpoint)
	versionedBucket(t, endpoint)
	events := eventsPasses(t, endpoint)
	for _, name := range []string{"PutRule", "PutTargets"} {
		if w := events[name](u); w.status != http.StatusOK {
			t.Fatalf("%s = %d %s", name, w.status, w.body)
		}
	}
	for _, c := range snsPasses(t, endpoint, sub) {
		if w := c.send(u); w.status != http.StatusOK {
			t.Fatalf("%s = %d %s", c.name, w.status, w.body)
		}
	}
	if w := s3Put(t, u, endpoint+"/passrole-src?replication", replication, nil); w.status != http.StatusOK {
		t.Fatalf("PutBucketReplication = %d %s", w.status, w.body)
	}
}

// Under advise the calls are served and each would-be denial of
// iam:PassRole on the passed role is journaled, once per call
// (iam-enforcement-surfaces.md 12.1).
func TestPassRoleUnderAdviseIsServedAndJournaled(t *testing.T) {
	c, endpoint, u := enforced(t, server.IAMEnforceAdvise)
	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["events:*","sns:*","s3:*"],"Resource":"*"}]}`)
	passEverywhere(t, endpoint, u)
	var passes []string
	for _, text := range enforcementAdvisories(t, c, "access-would-deny") {
		if strings.Contains(text, "iam:PassRole") && strings.Contains(text, roleHanded) {
			passes = append(passes, text)
		}
	}
	// Two EventBridge calls, four SNS calls and one S3 call pass the role.
	if len(passes) != 7 {
		t.Errorf("access-would-deny advisories of iam:PassRole on %s = %q, want 7, one per call", roleHanded, passes)
	}
}

// /iam/policy grants each service's pass on the iam:PassedToService the
// call carried, so the policy it renders admits the same calls under
// enforce and no pass to another service (iam-enforcement-surfaces.md 10.2,
// 12.6).
func TestPassRolePolicyNamesTheServiceTheRoleIsPassedTo(t *testing.T) {
	c, endpoint, u := enforced(t, server.IAMEnforceOff)
	passEverywhere(t, endpoint, u)
	statements := passRoleStatements(t, c)
	got := make([]string, 0, len(statements))
	for _, s := range statements {
		if s.Resource != roleHanded {
			t.Errorf("an iam:PassRole statement on %s, want %s", s.Resource, roleHanded)
		}
		got = append(got, s.Condition)
	}
	slices.Sort(got)
	want := []string{
		`{"StringEquals":{"iam:PassedToService":"events.amazonaws.com"}}`,
		`{"StringEquals":{"iam:PassedToService":"s3.amazonaws.com"}}`,
		`{"StringEquals":{"iam:PassedToService":"sns.amazonaws.com"}}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("conditions of the iam:PassRole statements = %q, want %q", got, want)
	}
}

// passRoleStatement is an iam:PassRole statement of a rendered policy: its
// resource and its Condition as rendered, "" for none.
type passRoleStatement struct{ Resource, Condition string }

// passRoleStatements are the iam:PassRole statements of the /iam/policy
// document for the user u.
func passRoleStatements(t *testing.T, c *admin.Client) []passRoleStatement {
	t.Helper()
	var doc struct {
		Statement []struct {
			Action    json.RawMessage
			Resource  string
			Condition json.RawMessage
		}
	}
	policy := userPolicyOf(t, c, userU)
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatalf("/iam/policy = %s: %v", policy, err)
	}
	var out []passRoleStatement
	for _, s := range doc.Statement {
		if string(s.Action) == `"iam:PassRole"` {
			out = append(out, passRoleStatement{Resource: s.Resource, Condition: string(s.Condition)})
		}
	}
	return out
}
