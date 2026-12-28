package authz_test

import (
	"testing"

	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/identity"
)

// A forward-access call that names the service forwarding it carries
// kms:ViaService as <service>.<region>.amazonaws.com
// (iam-enforcement-surfaces.md 9.2), so an AWS managed key's policy, which
// admits the account's principals only through its service, can match.
func TestBuildContextSuppliesTheForwardingService(t *testing.T) {
	key := on("arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab", "111122223333")
	in := contextInput(userOf("111122223333", "ana", "AIDAANAEXAMPLE000001"), "kms:Decrypt", key)
	in.Via = authz.ForwardAccess{ViaService: "secretsmanager.us-east-1.amazonaws.com"}
	checkKeys(t, "forward access through Secrets Manager", authz.BuildContext(in), map[string]presence{
		"kms:ViaService":    present("secretsmanager.us-east-1.amazonaws.com"),
		"aws:ViaAWSService": present("true"),
		"aws:SourceArn":     absent,
		"aws:SourceAccount": absent,
	})
}

// A delivery carries aws:SourceOwner only when it says it sends one: a
// CloudWatch alarm publishing to a topic does, and an EventBridge rule does
// not, which is why a topic's default policy admits the one and refuses the
// other (iam-enforcement-surfaces.md 7.2, inferred).
func TestBuildContextSuppliesTheSourceOwnerADeliverySends(t *testing.T) {
	topic := on("arn:aws:sns:us-east-1:111122223333:alerts", "111122223333")
	alarm := contextInput(identity.ServicePrincipal{Name: "cloudwatch.amazonaws.com"}, "sns:Publish", topic)
	alarm.Via = authz.Delivery{
		Source:        arnOf("arn:aws:cloudwatch:us-east-1:111122223333:alarm:cpu"),
		SourceAccount: account("111122223333"), SourceOwner: account("111122223333"),
	}
	checkKeys(t, "an alarm's notification", authz.BuildContext(alarm), map[string]presence{
		"aws:SourceArn":     present("arn:aws:cloudwatch:us-east-1:111122223333:alarm:cpu"),
		"aws:SourceAccount": present("111122223333"),
		"aws:SourceOwner":   present("111122223333"),
	})
	rule := contextInput(identity.ServicePrincipal{Name: "events.amazonaws.com"}, "sns:Publish", topic)
	rule.Via = authz.Delivery{Source: arnOf("arn:aws:events:us-east-1:111122223333:rule/r"), SourceAccount: account("111122223333")}
	checkKeys(t, "a rule's delivery", authz.BuildContext(rule), map[string]presence{
		"aws:SourceAccount": present("111122223333"),
		"aws:SourceOwner":   absent,
	})
	direct := contextInput(userOf("111122223333", "ana", "AIDAANAEXAMPLE000001"), "sns:Publish", topic)
	// IAM-ENF-17: a direct call carries no AWS:SourceOwner.
	checkKeys(t, "a direct call", authz.BuildContext(direct), map[string]presence{"aws:SourceOwner": absent})
}

// The KMS call SQS makes to store what SNS delivers carries the delivery's
// aws:SourceArn and aws:SourceAccount beside kms:ViaService, so AWS's
// least-privilege key policy for an encrypted queue, which admits
// sns.amazonaws.com under StringEquals aws:SourceAccount
// (sqs-least-privilege-policy.html, AllowSNSToSendToSQS), can match
// (iam-enforcement-surfaces.md 8.1).
func TestBuildContextSuppliesTheSourceOfAForwardedDelivery(t *testing.T) {
	key := on("arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab", "111122223333")
	in := contextInput(identity.ServicePrincipal{Name: "sns.amazonaws.com"}, "kms:GenerateDataKey", key)
	in.Via = authz.ForwardAccess{
		ViaService: "sqs.us-east-1.amazonaws.com",
		For:        &authz.Delivery{Source: arnOf("arn:aws:sns:us-east-1:111122223333:orders"), SourceAccount: account("111122223333")},
	}
	checkKeys(t, "SQS calling KMS for SNS", authz.BuildContext(in), map[string]presence{
		"kms:ViaService":    present("sqs.us-east-1.amazonaws.com"),
		"aws:SourceArn":     present("arn:aws:sns:us-east-1:111122223333:orders"),
		"aws:SourceAccount": present("111122223333"),
	})
}
