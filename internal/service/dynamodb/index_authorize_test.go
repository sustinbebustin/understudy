package dynamodb_test

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// A read that names a secondary index is authorized on the index,
// table/<table>/index/<index>; without IndexName it is authorized on the
// table (iam-enforcement-surfaces.md 10.5).
//
//   - Query is asked on the index alone, as AWS documents: the developer
//     guide's policy that "allows queries on a secondary index" lists the
//     index ARN and no table.
//   - Scan and DescribeContributorInsights are asked on the table and then
//     on the index (inferred). No AWS page shows an index-only policy for
//     either, the Service Authorization Reference marks the table as their
//     required resource type and lists the index beside it, and the one
//     public report of a Scan of an index has AWS denying an index-only
//     policy on the table. Asking on both refuses every policy AWS could
//     refuse, and the table comes first so that policy's denial names the
//     table, as the report quotes it.
//
// A TableName given as an ARN, which DynamoDB accepts wherever a table name
// goes, yields the same ARNs.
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
		want []string
	}{
		{"Query of an index", query, `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex","KeyConditionExpression":"GameTitle = :g","ExpressionAttributeValues":{":g":{"S":"Meteor Blasters"}}}`, []string{"dynamodb:Query " + index}},
		{"Query of an index, the table by ARN", query, `{"TableName":"` + table + `","IndexName":"TopScoreDateTimeIndex","KeyConditionExpression":"GameTitle = :g","ExpressionAttributeValues":{":g":{"S":"Meteor Blasters"}}}`, []string{"dynamodb:Query " + index}},
		{"Query of the table", query, `{"TableName":"GameScores","KeyConditionExpression":"UserId = :u","ExpressionAttributeValues":{":u":{"S":"u1"}}}`, []string{"dynamodb:Query " + table}},
		{"Scan of an index", scan, `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex"}`, []string{"dynamodb:Scan " + table, "dynamodb:Scan " + index}},
		{"Scan of an index, the table by ARN", scan, `{"TableName":"` + table + `","IndexName":"TopScoreDateTimeIndex"}`, []string{"dynamodb:Scan " + table, "dynamodb:Scan " + index}},
		{"Scan of the table", scan, `{"TableName":"GameScores"}`, []string{"dynamodb:Scan " + table}},
		{"DescribeContributorInsights of an index", insights, `{"TableName":"GameScores","IndexName":"TopScoreDateTimeIndex"}`, []string{"dynamodb:DescribeContributorInsights " + table, "dynamodb:DescribeContributorInsights " + index}},
		{"DescribeContributorInsights of the table", insights, `{"TableName":"GameScores"}`, []string{"dynamodb:DescribeContributorInsights " + table}},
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
				if !slices.Equal(got, tc.want) {
					h.Errorf("step 8 asked about %q, want exactly %q in that order", got, tc.want)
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
// label, each with its own value: index-arn, aws-doc, for Query, whose
// index-only policy the developer guide shows; table-and-index-arn,
// inferred, for Scan and DescribeContributorInsights
// (iam-enforcement-surfaces.md 10.5, 12.8). The inferred entry's reason
// says what is known against it: the public report of AWS deciding a Scan
// of an index on the table. IAM-ENF-44 settles both.
func TestIndexResourceSwitchIsListedPerLabel(t *testing.T) {
	type entry struct {
		value string
		ops   []string
	}
	run(t, func(h *harness) {
		want := map[evidence.Label]entry{
			evidence.AWSDoc:   {"index-arn", []string{"dynamodb.Query"}},
			evidence.Inferred: {"table-and-index-arn", []string{"dynamodb.DescribeContributorInsights", "dynamodb.Scan"}},
		}
		got := map[evidence.Label]entry{}
		for _, e := range h.svc.Switches() {
			if e.Name != "dynamodb.authorize.index-resource" {
				continue
			}
			if _, twice := got[e.Label]; twice {
				h.Errorf("switch %s is listed twice as %s, want once per label", e.Name, e.Label)
			}
			if e.Record != "IAM-ENF-44" || e.Ref != "docs/research/iam-enforcement-surfaces.md#10.5" {
				h.Errorf("switch %s (%s): record %q, ref %q; want IAM-ENF-44, section 10.5", e.Name, e.Label, e.Record, e.Ref)
			}
			reason, unsettled := e.Settles.(fidelity.NoScenario)
			if !unsettled || !strings.Contains(reason.Reason, "IAM-ENF-44 waits in the recording queue") {
				h.Errorf("switch %s (%s) is settled by %+v, want the recording queue item named", e.Name, e.Label, e.Settles)
			}
			if against := strings.Contains(reason.Reason, "a public report has AWS deciding a Scan of an index on the table"); against != (e.Label == evidence.Inferred) {
				h.Errorf("switch %s (%s): reason %q; only the inferred entry carries the report against it", e.Name, e.Label, reason.Reason)
			}
			got[e.Label] = entry{e.Value, slices.Sorted(slices.Values(e.Ops))}
		}
		if !maps.EqualFunc(got, want, func(g, w entry) bool { return g.value == w.value && slices.Equal(g.ops, w.ops) }) {
			h.Errorf("dynamodb.authorize.index-resource by label = %v, want %v", got, want)
		}
	})
}
