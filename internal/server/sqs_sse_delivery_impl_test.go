package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// SNS, EventBridge and S3 deliveries into an SSE-KMS queue. SQS asks KMS for a
// data key on every send (switch sqs.sse-kms.data-key) as the sender, so a
// delivering service is judged against the queue key's policy: AWS
// requires that policy to allow the service principal kms:GenerateDataKey
// and kms:Decrypt, which the aws/sqs managed key's policy cannot, and
// which a customer managed key's default policy does not
// (iam-enforcement-surfaces.md 7.1, 7.5, 8.1, aws-doc). Under iam.enforce
// off nothing is judged and every key delivers. A refused delivery is
// journaled as the service principal's kms:GenerateDataKey denial and
// dead-lettered after one attempt, as a policy refusal is (8.2, 12.4);
// what AWS writes in an EventBridge dead letter's ERROR_CODE for it is
// unrecorded, so the code is not asserted.

const keyedQueueARN = "arn:aws:sqs:us-east-1:000000000000:keyed"

// keyedDelivery is the result of one delivery into the queue keyed: what
// the queue and the delivery's dead-letter queue hold, the journaled
// outcomes of the delivery, the access-denied advisories, and the key
// policy statements GET /iam/policy says the delivery needs.
type keyedDelivery struct {
	delivered, letters, outcomes, denied []string
	key                                  string
	needs                                []admin.ResourcePolicy
}

// deliverIntoKeyedQueue runs a server under mode, creates the queue keyed
// under the key keyOf returns, admits principal (sns.amazonaws.com,
// events.amazonaws.com or s3.amazonaws.com) to it and to the dead-letter
// queue letters by queue policy, and has principal's service deliver one
// message into keyed with letters as its dead-letter queue; an S3
// notification has none.
func deliverIntoKeyedQueue(t *testing.T, mode server.IAMEnforce, principal string, keyOf keyMaker) keyedDelivery {
	t.Helper()
	c, endpoint, _ := enforced(t, mode)
	key := keyOf(t, endpoint)
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"keyed","Attributes":{"KmsMasterKeyId":"`+key+`"}}`)
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"letters"}`)
	setQueuePolicy(t, endpoint, "keyed", accountPolicy(principal, "keyed", "000000000000"))
	setQueuePolicy(t, endpoint, "letters", accountPolicy(principal, "letters", "000000000000"))
	const lettersARN = "arn:aws:sqs:us-east-1:000000000000:letters"
	switch principal {
	case "sns.amazonaws.com":
		topic := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}), "TopicArn")
		mustSNS(t, endpoint, url.Values{
			"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {keyedQueueARN},
			"Attributes.entry.1.key":   {"RedrivePolicy"},
			"Attributes.entry.1.value": {`{"deadLetterTargetArn":"` + lettersARN + `"}`},
		})
		mustSNS(t, endpoint, url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"hello"}})
	case "events.amazonaws.com":
		putTickThroughRule(t, endpoint, `{"Id":"q","Arn":"`+keyedQueueARN+`","DeadLetterConfig":{"Arn":"`+lettersARN+`"}}`)
	case "s3.amazonaws.com":
		if got := s3Call(t, dummy, http.MethodPut, endpoint+"/uploads", ""); got.status != http.StatusOK {
			t.Fatalf("CreateBucket = %d %s", got.status, got.body)
		}
		notification := `<NotificationConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><QueueConfiguration>` +
			`<Queue>` + keyedQueueARN + `</Queue><Event>s3:ObjectCreated:*</Event></QueueConfiguration></NotificationConfiguration>`
		// Without validation S3 sends no s3:TestEvent, so the object's
		// notification is the one delivery.
		if got := s3Put(t, dummy, endpoint+"/uploads?notification", notification, map[string]string{"X-Amz-Skip-Destination-Validation": "true"}); got.status != http.StatusOK {
			t.Fatalf("PutBucketNotificationConfiguration = %d %s", got.status, got.body)
		}
		if got := s3Call(t, dummy, http.MethodPut, endpoint+"/uploads/hello.txt", "hello"); got.status != http.StatusOK {
			t.Fatalf("PutObject = %d %s", got.status, got.body)
		}
	default:
		t.Fatalf("no delivery set up for %s", principal)
	}
	if _, err := c.Settle(t.Context(), 10*time.Second); err != nil {
		t.Fatal(err)
	}
	policy, err := c.IAMPolicy(t.Context(), "arn:aws:iam::000000000000:root")
	if err != nil {
		t.Fatal(err)
	}
	return keyedDelivery{
		key: key,
		needs: slices.DeleteFunc(policy.ResourcePolicies, func(p admin.ResourcePolicy) bool {
			return !strings.HasPrefix(p.Action, "kms:")
		}),
		delivered: queueBodies(t, c, endpoint, "keyed"),
		letters:   queueBodies(t, c, endpoint, "letters"),
		outcomes:  outcomesTo(t, c, keyedQueueARN),
		denied:    enforcementAdvisories(t, c, "access-denied"),
	}
}

// keyMaker returns the KmsMasterKeyId a queue is created under.
type keyMaker func(t *testing.T, endpoint string) string

// The keys a queue can be under: the aws/sqs managed key, a customer
// managed key with the default key policy, and one whose policy also
// allows the delivering service principal.
func managedSQSKey(*testing.T, string) string { return "alias/aws/sqs" }

func defaultPolicyKey(t *testing.T, endpoint string) string {
	t.Helper()
	return createKey(t, endpoint)
}

// keyAllowing returns a key maker whose key policy keeps the default
// statement and allows principal kms:GenerateDataKey and kms:Decrypt, the
// statement the SNS, S3 and EventBridge guides tell a user to add, under
// condition, a policy Condition object, or under none for "{}".
func keyAllowing(principal, condition string) keyMaker {
	return func(t *testing.T, endpoint string) string {
		t.Helper()
		policy := `{"Version":"2012-10-17","Statement":[` +
			`{"Sid":"Enable IAM User Permissions","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"kms:*","Resource":"*"},` +
			`{"Sid":"Deliveries","Effect":"Allow","Principal":{"Service":"` + principal + `"},"Action":["kms:GenerateDataKey","kms:Decrypt"],"Resource":"*","Condition":` + condition + `}]}`
		body, err := json.Marshal(map[string]string{"Policy": policy})
		if err != nil {
			t.Fatal(err)
		}
		var created struct{ KeyMetadata struct{ Arn string } }
		if w := jsonCall(t, dummy, endpoint, "kms", "1.1", "TrentService.CreateKey", string(body)); w.status != http.StatusOK || json.Unmarshal([]byte(w.body), &created) != nil {
			t.Fatalf("CreateKey = %d %s", w.status, w.body)
		}
		return created.KeyMetadata.Arn
	}
}

func TestDeliveriesIntoAnSSEKMSQueue(t *testing.T) {
	for _, principal := range []string{"sns.amazonaws.com", "events.amazonaws.com"} {
		for _, c := range []struct {
			name      string
			mode      server.IAMEnforce
			key       keyMaker
			delivered bool
		}{
			{"off, aws/sqs", server.IAMEnforceOff, managedSQSKey, true},
			{"off, customer key", server.IAMEnforceOff, defaultPolicyKey, true},
			{"enforce, aws/sqs", server.IAMEnforceEnforce, managedSQSKey, false},
			{"enforce, customer key with the default policy", server.IAMEnforceEnforce, defaultPolicyKey, false},
			{"enforce, customer key allowing the service", server.IAMEnforceEnforce, keyAllowing(principal, "{}"), true},
		} {
			t.Run(principal+"/"+c.name, func(t *testing.T) {
				got := deliverIntoKeyedQueue(t, c.mode, principal, c.key)
				if c.delivered {
					if len(got.delivered) != 1 || len(got.letters) != 0 {
						t.Errorf("queue holds %q and dead-letter queue %q; want the one message delivered, no dead letter", got.delivered, got.letters)
					}
					return
				}
				got.refused(t, principal, "dead-lettered", 1)
			})
		}
	}
}

// refused checks that the key refused principal's delivery: nothing
// reached the queue, one attempt ended as outcome with letters dead
// letters, and the denial of kms:GenerateDataKey is journaled.
func (d keyedDelivery) refused(t *testing.T, principal, outcome string, letters int) {
	t.Helper()
	if len(d.delivered) != 0 || len(d.letters) != letters {
		t.Errorf("queue holds %q and dead-letter queue %q; want nothing delivered and %d dead letters", d.delivered, d.letters, letters)
	}
	if len(d.outcomes) != 1 || d.outcomes[0] != outcome {
		t.Errorf("delivery outcomes = %q, want one %s attempt", d.outcomes, outcome)
	}
	if !slices.ContainsFunc(d.denied, func(text string) bool {
		return strings.Contains(text, principal) && strings.Contains(text, "kms:GenerateDataKey")
	}) {
		t.Errorf("access-denied advisories = %q, want one for %s calling kms:GenerateDataKey", d.denied, principal)
	}
}

// EventBridge publishing to an encrypted topic is the pair whose KMS call
// carries no source keys: "Adding the aws:SourceAccount, aws:SourceArn, and
// aws:SourceOrgID to a AWS KMS policy is not supported for
// EventBridge-to-encrypted topics" (iam-enforcement-surfaces.md 8.1). So a
// key that admits EventBridge only without them serves the topic, and
// refuses the same rule's delivery into an encrypted queue, whose KMS call
// carries them. understudy's SNS calls no KMS today; this fails if it starts
// to and forwards the event's source keys.
func TestEventBridgeSendsAnEncryptedTopicNoSourceKeys(t *testing.T) {
	withoutSource := keyAllowing("events.amazonaws.com", `{"Null":{"aws:SourceArn":"true","aws:SourceAccount":"true"}}`)
	t.Run("queue", func(t *testing.T) {
		deliverIntoKeyedQueue(t, server.IAMEnforceEnforce, "events.amazonaws.com", withoutSource).refused(t, "events.amazonaws.com", "dead-lettered", 1)
	})
	t.Run("topic", func(t *testing.T) {
		c, endpoint, _ := enforced(t, server.IAMEnforceEnforce)
		topic := element(t, mustSNS(t, endpoint, url.Values{
			"Action": {"CreateTopic"}, "Name": {"alerts"},
			"Attributes.entry.1.key": {"KmsMasterKeyId"}, "Attributes.entry.1.value": {withoutSource(t, endpoint)},
			"Attributes.entry.2.key": {"Policy"}, "Attributes.entry.2.value": {`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"events.amazonaws.com"},` +
				`"Action":"sns:Publish","Resource":"arn:aws:sns:us-east-1:000000000000:alerts"}]}`},
		}), "TopicArn")
		mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"inbox"}`)
		setQueuePolicy(t, endpoint, "inbox", accountPolicy("sns.amazonaws.com", "inbox", "000000000000"))
		mustSNS(t, endpoint, url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-east-1:000000000000:inbox"}})
		putTickThroughRule(t, endpoint, `{"Id":"t","Arn":"`+topic+`"}`)
		if got, denied := queueBodies(t, c, endpoint, "inbox"), enforcementAdvisories(t, c, "access-denied"); len(got) != 1 || len(denied) != 0 {
			t.Errorf("the topic's subscriber holds %q, access-denied advisories %q; want the one event and nothing refused", got, denied)
		}
	})
}

// putTickThroughRule creates the rule nightly with target, a PutTargets
// entry, and puts one event it matches.
func putTickThroughRule(t *testing.T, endpoint, target string) {
	t.Helper()
	for _, call := range []struct{ operation, body string }{
		{"PutRule", `{"Name":"nightly","EventPattern":"{\"source\":[\"app\"]}"}`},
		{"PutTargets", `{"Rule":"nightly","Targets":[` + target + `]}`},
		{"PutEvents", `{"Entries":[{"Source":"app","DetailType":"tick","Detail":"{\"hello\":1}"}]}`},
	} {
		if w := jsonCall(t, dummy, endpoint, "events", "1.1", "AWSEvents."+call.operation, call.body); w.status != http.StatusOK {
			t.Fatalf("%s = %d %s", call.operation, w.status, w.body)
		}
	}
}

// The KMS call SQS makes for a delivery carries the delivery's
// aws:SourceAccount and aws:SourceArn, so a key policy that guards against
// the confused deputy with either admits it (iam-enforcement-surfaces.md
// 8.1). SNS is documented: the SQS Developer Guide's key policy statement
// AllowSNSToSendToSQS admits sns.amazonaws.com under StringEquals
// aws:SourceAccount
// (https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-least-privilege-policy.html),
// and the AWS CDK's SqsSubscription under ArnEquals aws:SourceArn, the
// topic's ARN. The bucket and the rule are inferred, from the guide's list
// of services that support aws:SourceArn with an encrypted queue
// (sqs-key-management.html) and from what each sends on sqs:SendMessage
// (switch sqs.sse-kms.delivery-source-keys).
func TestDeliveriesIntoAnSSEKMSQueueCarryTheirSource(t *testing.T) {
	for _, s := range []struct {
		principal, source, other string
		// outcome and letters are how a refused delivery ends; S3
		// notifications have no dead-letter queue.
		outcome string
		letters int
	}{
		{"sns.amazonaws.com", "arn:aws:sns:us-east-1:000000000000:orders", "arn:aws:sns:us-east-1:000000000000:other", "dead-lettered", 1},
		{"events.amazonaws.com", "arn:aws:events:us-east-1:000000000000:rule/nightly", "arn:aws:events:us-east-1:000000000000:rule/other", "dead-lettered", 1},
		{"s3.amazonaws.com", "arn:aws:s3:::uploads", "arn:aws:s3:::other", "dropped", 0},
	} {
		for _, c := range []struct {
			name, condition string
			delivered       bool
		}{
			{"its account", `{"StringEquals":{"aws:SourceAccount":"000000000000"}}`, true},
			{"its source", `{"ArnEquals":{"aws:SourceArn":"` + s.source + `"}}`, true},
			{"another account", `{"StringEquals":{"aws:SourceAccount":"111111111111"}}`, false},
			{"another source", `{"ArnEquals":{"aws:SourceArn":"` + s.other + `"}}`, false},
		} {
			t.Run(s.principal+"/"+c.name, func(t *testing.T) {
				got := deliverIntoKeyedQueue(t, server.IAMEnforceEnforce, s.principal, keyAllowing(s.principal, c.condition))
				if !c.delivered {
					got.refused(t, s.principal, s.outcome, s.letters)
					return
				}
				if len(got.delivered) != 1 || len(got.letters) != 0 || len(got.denied) != 0 {
					t.Errorf("queue holds %q, dead-letter queue %q, access-denied advisories %q; want the one message delivered and nothing refused", got.delivered, got.letters, got.denied)
				}
				want := []admin.ResourcePolicy{{Target: got.key, Principal: s.principal, Action: "kms:GenerateDataKey", Source: s.source, SourceAccount: "000000000000"}}
				if !slices.Equal(got.needs, want) {
					t.Errorf("GET /iam/policy says the delivery needs the key policy statements %+v, want %+v", got.needs, want)
				}
			})
		}
	}
}
