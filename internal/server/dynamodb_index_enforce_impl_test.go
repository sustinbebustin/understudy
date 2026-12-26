package server_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// The table and index these tests name, those of the developer guide's
// index-only policy (iam-enforcement-surfaces.md 10.5). Neither need
// exist: authorization runs before the handler (step 8), which answers 501
// while DynamoDB is off.
const (
	scoresTable = "arn:aws:dynamodb:us-east-1:000000000000:table/GameScores"
	scoresIndex = scoresTable + "/index/TopScoreDateTimeIndex"
)

// The reads these tests send, by name.
var scoresReads = map[string]struct{ op, body string }{
	"index Query": {"Query", `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex","KeyConditionExpression":"GameTitle = :g","ExpressionAttributeValues":{":g":{"S":"Meteor Blasters"}}}`},
	"index Scan":  {"Scan", `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex"}`},
	"table Query": {"Query", `{"TableName":"GameScores","KeyConditionExpression":"UserId = :u","ExpressionAttributeValues":{":u":{"S":"u1"}}}`},
	"table Scan":  {"Scan", `{"TableName":"GameScores"}`},
}

// scoresRead sends the read named which, signed by s.
func scoresRead(t *testing.T, s signer, endpoint, which string) wire {
	t.Helper()
	r, ok := scoresReads[which]
	if !ok {
		t.Fatalf("no read named %q", which)
	}
	return jsonCall(t, s, endpoint, "dynamodb", "1.0", "DynamoDB_20120810."+r.op, r.body)
}

// isDynamoDenial reports whether w is DynamoDB's denial identity, 400
// AccessDeniedException (iam-enforcement-surfaces.md 12.3; IAM-ENF-04).
func isDynamoDenial(w wire) bool {
	return w.status == http.StatusBadRequest && jsonType(w) == "AccessDeniedException"
}

// Under enforce a Query or Scan that names a secondary index is evaluated
// on the index ARN, table/<table>/index/<index>, and one without on the
// table ARN (iam-enforcement-surfaces.md 10.5):
//
//   - The developer guide's policy that "allows queries on a secondary
//     index" names the index ARN alone, so it allows the index reads and
//     not the table's (aws-doc for Query; Scan follows the Service
//     Authorization Reference's index resource type, inferred).
//   - A policy naming the table alone is denied an index read, and the
//     denial names the index, as a denial AWS sent is quoted doing for
//     Query; the grammar is the recorded one (IAM-ENF-04, IAM-ENF-15).
//   - An explicit Deny on the index ARN denies the index read.
func TestIndexReadsUnderEnforceNeedTheIndexARN(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	message := jsonMessageAt("Message")
	implicitly := func(action, resource string) string {
		return "User: " + userU + " is not authorized to perform: " + action + " on resource: " + resource +
			" because no identity-based policy allows the " + action + " action"
	}
	allow := func(resources string) string {
		return `{"Effect":"Allow","Action":["dynamodb:Query","dynamodb:Scan"],"Resource":` + resources + `}`
	}
	policy := func(statements ...string) string {
		return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
	}

	putUserPolicy(t, endpoint, policy(allow(`"`+scoresIndex+`"`)))
	for _, which := range []string{"index Query", "index Scan"} {
		if w := scoresRead(t, u, endpoint, which); isDynamoDenial(w) {
			t.Errorf("allowed on the index alone: %s = %d %s, want it past authorization", which, w.status, w.body)
		}
	}
	for which, want := range map[string]string{
		"table Query": implicitly("dynamodb:Query", scoresTable),
		"table Scan":  implicitly("dynamodb:Scan", scoresTable),
	} {
		if w := scoresRead(t, u, endpoint, which); !isDynamoDenial(w) || message(w) != want {
			t.Errorf("allowed on the index alone: %s = %d %s\nwant 400 AccessDeniedException %q", which, w.status, w.body, want)
		}
	}

	putUserPolicy(t, endpoint, policy(allow(`"`+scoresTable+`"`)))
	for which, want := range map[string]string{
		"index Query": implicitly("dynamodb:Query", scoresIndex),
		"index Scan":  implicitly("dynamodb:Scan", scoresIndex),
	} {
		if w := scoresRead(t, u, endpoint, which); !isDynamoDenial(w) || message(w) != want {
			t.Errorf("allowed on the table alone: %s = %d %s\nwant 400 AccessDeniedException %q", which, w.status, w.body, want)
		}
	}
	for _, which := range []string{"table Query", "table Scan"} {
		if w := scoresRead(t, u, endpoint, which); isDynamoDenial(w) {
			t.Errorf("allowed on the table alone: %s = %d %s, want it past authorization", which, w.status, w.body)
		}
	}

	putUserPolicy(t, endpoint, policy(
		allow(`["`+scoresTable+`","`+scoresTable+`/index/*"]`),
		`{"Effect":"Deny","Action":"dynamodb:Query","Resource":"`+scoresIndex+`"}`))
	want := "User: " + userU + " is not authorized to perform: dynamodb:Query on resource: " + scoresIndex + " with an explicit deny in an identity-based policy"
	if w := scoresRead(t, u, endpoint, "index Query"); !isDynamoDenial(w) || message(w) != want {
		t.Errorf("Query denied on the index: index Query = %d %s\nwant 400 AccessDeniedException %q", w.status, w.body, want)
	}
	for _, which := range []string{"index Scan", "table Query"} {
		if w := scoresRead(t, u, endpoint, which); isDynamoDenial(w) {
			t.Errorf("Query denied on the index: %s = %d %s, want it past authorization", which, w.status, w.body)
		}
	}
}

// GET /iam/policy for a principal whose only reads named an index grants
// each read's action on the index and nothing on the table, so the policy
// passes on AWS, which evaluates the index ARN
// (iam-enforcement-surfaces.md 10.5, 12.6).
func TestIAMPolicyNamesTheIndexAnIndexReadUsed(t *testing.T) {
	c, endpoint, u := enforced(t, server.IAMEnforceOff)
	scoresRead(t, u, endpoint, "index Query")
	scoresRead(t, u, endpoint, "index Scan")
	jsonCall(t, u, endpoint, "dynamodb", "1.0", "DynamoDB_20120810.DescribeContributorInsights", `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex"}`)
	p, err := c.IAMPolicy(t.Context(), userU)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Statement []struct {
			Action   any
			Resource any
		}
	}
	if err := json.Unmarshal(p.Document, &doc); err != nil {
		t.Fatalf("policy %s: %v", p.Document, err)
	}
	granted := map[string][]string{}
	for _, st := range doc.Statement {
		for _, r := range asStrings(st.Resource) {
			granted[r] = append(granted[r], asStrings(st.Action)...)
		}
	}
	want := []string{"dynamodb:DescribeContributorInsights", "dynamodb:Query", "dynamodb:Scan"}
	if got := slices.Sorted(slices.Values(granted[scoresIndex])); !slices.Equal(got, want) {
		t.Errorf("policy grants %q on %s, want %q (document %s)", got, scoresIndex, want, p.Document)
	}
	if got := granted[scoresTable]; len(got) != 0 {
		t.Errorf("policy grants %q on %s, want nothing: no call read the table (document %s)", got, scoresTable, p.Document)
	}
}
