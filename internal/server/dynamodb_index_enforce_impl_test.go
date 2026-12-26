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

// Under enforce a Query that names a secondary index is evaluated on the
// index ARN, table/<table>/index/<index>, a Scan that names one on the
// table ARN and the index ARN, and a read without IndexName on the table
// ARN (iam-enforcement-surfaces.md 10.5):
//
//   - The developer guide's policy that "allows queries on a secondary
//     index" names the index ARN alone, so it allows the index Query and
//     no read of the table (aws-doc). It does not allow the index Scan,
//     whose denial names the table: the one public report of that policy
//     on AWS quotes this denial (inferred; no AWS page or recording).
//   - A policy naming the table alone is denied an index read, and the
//     denial names the index, as a denial AWS sent is quoted doing for
//     Query; for Scan it is inferred. The grammar is the recorded one
//     (IAM-ENF-04, IAM-ENF-15).
//   - The guide's policy for a table and all of its indexes, the table
//     and index/*, allows every read.
//   - An explicit Deny on the index ARN denies the index read of its
//     action and no other read (inferred for Scan).
func TestIndexReadsUnderEnforceNeedTheIndexARN(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	message := jsonMessageAt("Message")
	implicitly := func(action, resource string) string {
		return "User: " + userU + " is not authorized to perform: " + action + " on resource: " + resource +
			" because no identity-based policy allows the " + action + " action"
	}
	explicitly := func(action, resource string) string {
		return "User: " + userU + " is not authorized to perform: " + action + " on resource: " + resource +
			" with an explicit deny in an identity-based policy"
	}
	allow := func(resources string) string {
		return `{"Effect":"Allow","Action":["dynamodb:Query","dynamodb:Scan"],"Resource":` + resources + `}`
	}
	denyOnIndex := func(action string) string {
		return `{"Effect":"Deny","Action":"` + action + `","Resource":"` + scoresIndex + `"}`
	}
	tableAndIndexes := allow(`["` + scoresTable + `","` + scoresTable + `/index/*"]`)
	// Each policy with the denial message every read answers; "" is a read
	// that gets past authorization.
	for _, tc := range []struct {
		name       string
		statements []string
		want       map[string]string
	}{
		{"allowed on the index alone", []string{allow(`"` + scoresIndex + `"`)}, map[string]string{
			"index Query": "",
			"index Scan":  implicitly("dynamodb:Scan", scoresTable),
			"table Query": implicitly("dynamodb:Query", scoresTable),
			"table Scan":  implicitly("dynamodb:Scan", scoresTable),
		}},
		{"allowed on the table alone", []string{allow(`"` + scoresTable + `"`)}, map[string]string{
			"index Query": implicitly("dynamodb:Query", scoresIndex),
			"index Scan":  implicitly("dynamodb:Scan", scoresIndex),
			"table Query": "",
			"table Scan":  "",
		}},
		{"allowed on the table and its indexes", []string{tableAndIndexes}, map[string]string{
			"index Query": "", "index Scan": "", "table Query": "", "table Scan": "",
		}},
		{"Query denied on the index", []string{tableAndIndexes, denyOnIndex("dynamodb:Query")}, map[string]string{
			"index Query": explicitly("dynamodb:Query", scoresIndex),
			"index Scan":  "",
			"table Query": "",
			"table Scan":  "",
		}},
		{"Scan denied on the index", []string{tableAndIndexes, denyOnIndex("dynamodb:Scan")}, map[string]string{
			"index Query": "",
			"index Scan":  explicitly("dynamodb:Scan", scoresIndex),
			"table Query": "",
			"table Scan":  "",
		}},
	} {
		putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[`+strings.Join(tc.statements, ",")+`]}`)
		for which, want := range tc.want {
			w := scoresRead(t, u, endpoint, which)
			switch {
			case want == "" && isDynamoDenial(w):
				t.Errorf("%s: %s = %d %s, want it past authorization", tc.name, which, w.status, w.body)
			case want != "" && (!isDynamoDenial(w) || message(w) != want):
				t.Errorf("%s: %s = %d %s\nwant 400 AccessDeniedException %q", tc.name, which, w.status, w.body, want)
			}
		}
	}
}

// GET /iam/policy for a principal whose only reads named an index grants
// each read's action on the resources understudy asked about: Query on the
// index and not on the table, Scan and DescribeContributorInsights on both.
// The policy passes on AWS whichever of the two AWS evaluates for the
// inferred pair (iam-enforcement-surfaces.md 10.5, 12.6).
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
	for resource, want := range map[string][]string{
		scoresIndex: {"dynamodb:DescribeContributorInsights", "dynamodb:Query", "dynamodb:Scan"},
		scoresTable: {"dynamodb:DescribeContributorInsights", "dynamodb:Scan"},
	} {
		if got := slices.Sorted(slices.Values(granted[resource])); !slices.Equal(got, want) {
			t.Errorf("policy grants %q on %s, want %q (document %s)", got, resource, want, p.Document)
		}
	}
}
