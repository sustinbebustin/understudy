package dynamodb

import (
	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// indexPairing is which resources an operation's action is authorized on
// when its call names a secondary index (iam-enforcement-surfaces.md 10.5;
// switch dynamodb.authorize.index-resource).
type indexPairing uint8

const (
	// indexAlone asks on table/<table>/index/<index> and not on the table,
	// as AWS documents for Query: the developer guide's policy that "allows
	// queries on a secondary index" names the index ARN alone.
	indexAlone indexPairing = iota
	// tableThenIndex asks on the table and then on the index, for an
	// operation with no documented index-only policy (Scan,
	// DescribeContributorInsights). The Service Authorization Reference
	// marks the table as the required resource type and lists the index
	// beside it, and the one public report of a Scan of an index has AWS
	// denying an index-only policy on the table. Whether AWS decides on
	// the index too is unknown, so asking on both refuses every policy AWS
	// could refuse; the table comes first so the index-only policy's denial
	// names the table, as that report quotes it. Inferred.
	tableThenIndex
)

// onIndex pairs action, the operation's own, with the resources a read of a
// secondary index is authorized on, which pairing chooses. A call without
// IndexName is asked on its table alone. named returns the call's
// TableName, a name or a table ARN, and its IndexName. The table stays
// among the resources the call touches (tables) whatever the pairing, so a
// fault rule scoped to it matches a read of its indexes too.
func onIndex[In any](action string, pairing indexPairing, named func(*In) (table string, index *string)) kernel.BindOption {
	return kernel.WithResourcesFor([]registry.IAMAction{dynamoAction(action)}, func(c *kernel.Call, in *In) []aws.ARN {
		name, indexName := named(in)
		table := tableARN(c.Scope(), name)
		if indexName == nil {
			return []aws.ARN{table}
		}
		index := table
		index.Resource += "/index/" + *indexName
		if pairing == tableThenIndex {
			return []aws.ARN{table, index}
		}
		return []aws.ARN{index}
	})
}

// scanOfIndexReport is what is known against the inferred value of switch
// dynamodb.authorize.index-resource, carried in its reason
// (iam-enforcement-surfaces.md 10.5).
const scanOfIndexReport = "a public report has AWS deciding a Scan of an index on the table: a policy naming the index alone was denied there; " +
	"whether AWS decides it on the index too is unknown, so understudy asks on both"

// indexResourceSwitches are switch dynamodb.authorize.index-resource, the
// resources an operation bound with onIndex is authorized on when its call
// names an index, listed once per label: index-arn (indexAlone), aws-doc,
// for Query, and table-and-index-arn (tableThenIndex), inferred, for Scan
// and DescribeContributorInsights (iam-enforcement-surfaces.md 10.5).
func indexResourceSwitches() []fidelity.Entry {
	entry := func(value string, label evidence.Label, ops ...*registry.Operation) fidelity.Entry {
		ids := make([]string, 0, len(ops))
		for _, op := range ops {
			ids = append(ids, op.ID.String())
		}
		return authz.EnforcementSwitch("dynamodb.authorize.index-resource", value, label, "10.5", "IAM-ENF-44", ids)
	}
	both := entry("table-and-index-arn", evidence.Inferred, dynamodbapi.OpDescribeContributorInsightsRaw.Descriptor(), dynamodbapi.OpScanRaw.Descriptor())
	if queued, ok := both.Settles.(fidelity.NoScenario); ok {
		both.Settles = fidelity.NoScenario{Reason: queued.Reason + "; " + scanOfIndexReport}
	}
	return []fidelity.Entry{entry("index-arn", evidence.AWSDoc, dynamodbapi.OpQueryRaw.Descriptor()), both}
}
