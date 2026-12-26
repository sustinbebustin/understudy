package dynamodb_test

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// A read that names a secondary index is authorized on the index,
// table/<table>/index/<index>, and on nothing else; without IndexName it is
// authorized on the table (iam-enforcement-surfaces.md 10.5). For Query
// AWS documents it: the developer guide's policy that "allows queries on a
// secondary index" lists the index ARN alone. Scan and
// DescribeContributorInsights rest on the Service Authorization Reference,
// which lists the index resource type for both. A TableName given as an
// ARN, which DynamoDB accepts wherever a table name goes, yields the same
// index ARN.
func TestIndexReadsAreAuthorizedOnTheIndex(t *testing.T) {
	const (
		table = "arn:aws:dynamodb:us-east-1:111111111111:table/GameScores"
		index = table + "/index/TopScoreDateTimeIndex"
	)
	query, scan, insights := dynamodbapi.OpQuery.Descriptor().ID, dynamodbapi.OpScan.Descriptor().ID, dynamodbapi.OpDescribeContributorInsights.Descriptor().ID
	for _, tc := range []struct {
		name string
		op   ref.OperationID
		body string
		want string
	}{
		{"Query of an index", query, `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex","KeyConditionExpression":"GameTitle = :g","ExpressionAttributeValues":{":g":{"S":"Meteor Blasters"}}}`, "dynamodb:Query " + index},
		{"Query of an index, the table by ARN", query, `{"TableName":"` + table + `","IndexName":"TopScoreDateTimeIndex","KeyConditionExpression":"GameTitle = :g","ExpressionAttributeValues":{":g":{"S":"Meteor Blasters"}}}`, "dynamodb:Query " + index},
		{"Query of the table", query, `{"TableName":"GameScores","KeyConditionExpression":"UserId = :u","ExpressionAttributeValues":{":u":{"S":"u1"}}}`, "dynamodb:Query " + table},
		{"Scan of an index", scan, `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex"}`, "dynamodb:Scan " + index},
		{"Scan of an index, the table by ARN", scan, `{"TableName":"` + table + `","IndexName":"TopScoreDateTimeIndex"}`, "dynamodb:Scan " + index},
		{"Scan of the table", scan, `{"TableName":"GameScores"}`, "dynamodb:Scan " + table},
		{"DescribeContributorInsights of an index", insights, `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex"}`, "dynamodb:DescribeContributorInsights " + index},
		{"DescribeContributorInsights of the table", insights, `{"TableName":"GameScores"}`, "dynamodb:DescribeContributorInsights " + table},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := &scanGate{op: tc.op, verdict: kernel.Allowed{}}
			runWithOptions(t, &fakeLocal{}, []kerneltest.Option{kerneltest.Authorizer(gate)}, func(h *harness) {
				h.call(tc.op.Name, tc.body)
				asked := gate.questions()
				if len(asked) != 1 {
					h.Fatalf("the Authorizer was asked %+v, want one question", asked)
				}
				got := make([]string, 0, len(asked[0].Pairs))
				for _, p := range asked[0].Pairs {
					on := "*"
					if r, ok := p.Resource.(kernel.ResourceARN); ok {
						on = r.ARN.String()
					}
					got = append(got, p.Action.String()+" "+on)
				}
				if !slices.Equal(got, []string{tc.want}) {
					h.Errorf("step 8 asked about %q, want only %q", got, tc.want)
				}
			})
		})
	}
}

// The index is the resource of the action only: the call still touches its
// table, so a request-phase fault rule scoped to the table ARN matches a
// read of one of the table's indexes as it matches a read of the table
// (ARCHITECTURE.md 11).
func TestAnIndexReadStaysATableCallForFaultRules(t *testing.T) {
	throttling := dynamodbapi.IdentityThrottlingException().Shape
	run(t, func(h *harness) {
		if _, err := h.Faults.Add(fault.Rule{
			Match:   fault.Match{Operations: []ref.OperationID{dynamodbapi.OpQueryRaw.Descriptor().ID}, Resource: fault.NewARNGlob("arn:aws:dynamodb:*:*:table/GameScores")},
			Phase:   fault.Request,
			Action:  fault.Error{Shape: throttling},
			Trigger: fault.Always{},
		}); err != nil {
			h.Fatal(err)
		}
		got := h.call("Query", `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex","KeyConditionExpression":"GameTitle = :g","ExpressionAttributeValues":{":g":{"S":"Meteor Blasters"}}}`)
		if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Type != "com.amazonaws.dynamodb.v20120810#"+throttling.Name() {
			h.Errorf("Query of an index = %d %s, want the table rule's %s", got.Status, got.Body, throttling)
		}
		if seen := h.local.requests(); len(seen) != 0 {
			h.Errorf("Local received %+v, want nothing: the rule answers before the handler", seen)
		}
	})
}

// The service lists switch dynamodb.authorize.index-resource once per
// label: aws-doc for Query, whose index-only policy the developer guide
// shows, and inferred for Scan and DescribeContributorInsights, which
// follow Query on the strength of the Service Authorization Reference
// (iam-enforcement-surfaces.md 10.5, 12.8). IAM-ENF-44 settles it.
func TestIndexResourceSwitchIsListedPerLabel(t *testing.T) {
	run(t, func(h *harness) {
		want := map[evidence.Label][]string{
			evidence.AWSDoc:   {"dynamodb.Query"},
			evidence.Inferred: {"dynamodb.DescribeContributorInsights", "dynamodb.Scan"},
		}
		got := map[evidence.Label][]string{}
		for _, e := range h.svc.Switches() {
			if e.Name != "dynamodb.authorize.index-resource" {
				continue
			}
			if e.Value != "index-arn" || e.Record != "IAM-ENF-44" || e.Ref != "docs/research/iam-enforcement-surfaces.md#10.5" {
				h.Errorf("switch %s = %q, record %q, ref %q; want index-arn, IAM-ENF-44, section 10.5", e.Name, e.Value, e.Record, e.Ref)
			}
			got[e.Label] = append(got[e.Label], e.Ops...)
		}
		if !maps.EqualFunc(got, want, func(g, w []string) bool { return slices.Equal(slices.Sorted(slices.Values(g)), w) }) {
			h.Errorf("dynamodb.authorize.index-resource ops by label = %v, want %v", got, want)
		}
	})
}
