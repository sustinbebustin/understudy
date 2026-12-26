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

// onIndex pairs action, the operation's own, with the secondary index a
// call names in place of its table: AWS authorizes a read of an index on
// table/<table>/index/<index>, and a policy naming the table alone does not
// allow it (iam-enforcement-surfaces.md 10.5; switch
// dynamodb.authorize.index-resource). A call without IndexName keeps the
// table. named returns the call's TableName, a name or a table ARN, and its
// IndexName. The table stays among the resources the call touches (tables),
// so a fault rule scoped to it matches a read of its indexes too.
func onIndex[In any](action string, named func(*In) (table string, index *string)) kernel.BindOption {
	return kernel.WithResourcesFor([]registry.IAMAction{dynamoAction(action)}, func(c *kernel.Call, in *In) []aws.ARN {
		table, index := named(in)
		arn := tableARN(c.Scope(), table)
		if index != nil {
			arn.Resource += "/index/" + *index
		}
		return []aws.ARN{arn}
	})
}

// indexResourceSwitches are switch dynamodb.authorize.index-resource: an
// operation bound with onIndex is authorized on the index its call names.
// AWS documents it for Query, whose developer guide policy that "allows
// queries on a secondary index" names the index ARN alone. Scan and
// DescribeContributorInsights follow by inference: the Service
// Authorization Reference lists the index resource type for them as it
// does for Query, and nothing says the index replaces the table there. So
// the switch is listed once per label (iam-enforcement-surfaces.md 10.5).
func indexResourceSwitches() []fidelity.Entry {
	entry := func(label evidence.Label, ops ...*registry.Operation) fidelity.Entry {
		ids := make([]string, 0, len(ops))
		for _, op := range ops {
			ids = append(ids, op.ID.String())
		}
		return authz.EnforcementSwitch("dynamodb.authorize.index-resource", "index-arn", label, "10.5", "IAM-ENF-44", ids)
	}
	return []fidelity.Entry{
		entry(evidence.AWSDoc, dynamodbapi.OpQueryRaw.Descriptor()),
		entry(evidence.Inferred, dynamodbapi.OpDescribeContributorInsightsRaw.Descriptor(), dynamodbapi.OpScanRaw.Descriptor()),
	}
}
