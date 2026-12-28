package enforce_test

import (
	"context"
	"testing"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/enforce"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// ownerPolicy is the statement of a topic's default policy
// (iam-enforcement-surfaces.md 7.2) for action on resource: any principal,
// under AWS:SourceOwner, the default account.
func ownerPolicy(action string, resource aws.ARN) string {
	return `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"` + action + `","Resource":"` + resource.String() + `",` +
		`"Condition":{"StringEquals":{"AWS:SourceOwner":"000000000000"}}}]}`
}

// Of the deliveries understudy makes as a service principal, only a
// CloudWatch alarm's publish to SNS carries aws:SourceOwner, the alarm's
// account (switch cloudwatch.alarm.sns.source-owner, inferred;
// iam-enforcement-surfaces.md 7.2): SNS lists CloudWatch among the services
// that set it "when publishing events to Amazon SNS", and neither S3 nor
// EventBridge. So a statement on that key alone, as a topic's default
// policy is, admits the alarm and refuses a rule and a bucket, and
// CloudWatch sends the key to no other service. A call the topic's service
// forwards for the alarm carries the source keys the kernel keeps for a
// delivery (kernel.Call.ForwardedDelivery) and not this one: no page says a
// service sends it to KMS. The forwarding handler is the test's;
// understudy's SNS calls no KMS (8.1).
func TestOnlyAnAlarmsPublishCarriesItsSourceOwner(t *testing.T) {
	alarm := mustARN("arn:aws:cloudwatch:us-east-1:000000000000:alarm:cpu")
	ownerKey := mustARN("arn:aws:kms:us-east-1:000000000000:key/0000aaaa-12ab-34cd-56ef-1234567890ab")
	keyPolicy := func(key string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"cloudwatch.amazonaws.com"},"Action":"kms:Decrypt","Resource":"*",` +
			`"Condition":{"StringEquals":{"` + key + `":"000000000000"}}}]}`
	}
	res := resources{
		topic.String():    parsed(acct, ownerPolicy("SNS:Publish", topic)),
		queue.String():    parsed(acct, ownerPolicy("sqs:SendMessage", queue)),
		keyK.String():     parsed(acct, keyPolicy("aws:SourceAccount")),
		ownerKey.String(): parsed(acct, keyPolicy("aws:SourceOwner")),
	}
	runEnforce(t, enforce.Enforce, &identities{}, res, func(k *kerneltest.K) {
		// send is the delivery the next relay call makes; forward is the key
		// SNS then asks KMS about as its caller, the zero ARN for none.
		var send func(ctx context.Context, c *kernel.Call) *awserr.Error
		var forward aws.ARN
		kernel.Bind(k.Kernel.Binder(relay.svc), relay.op, func(ctx context.Context, c *kernel.Call, _ *target) (*done, *awserr.Error) {
			if err := send(ctx, c); err != nil {
				return nil, err
			}
			return &done{}, nil
		}, registry.Full{})
		kernel.Bind(k.Kernel.Binder(snsPublish.svc), snsPublish.op, func(ctx context.Context, c *kernel.Call, _ *target) (*done, *awserr.Error) {
			if forward == (aws.ARN{}) {
				return &done{}, nil
			}
			return kernel.Invoke(ctx, k.Kernel, c, kmsDecrypt.op, kernel.Target{Scope: c.Scope(), As: kernel.AsCaller{}, Via: ref.KMSForward}, &target{ARN: forward})
		}, registry.Full{}, kernel.WithResources(func(_ *kernel.Call, in *target) []aws.ARN { return []aws.ARN{in.ARN} }))
		if err := k.Kernel.BindErr(); err != nil {
			k.Fatal(err)
		}
		deliver := func(service string, source aws.ARN, to testOp, on aws.ARN) *awserr.Error {
			send = func(ctx context.Context, c *kernel.Call) *awserr.Error {
				as := kernel.AsService{Name: service, Source: source, SourceAccount: acct}
				_, err := kernel.Invoke(ctx, k.Kernel, c, to.op, kernel.Target{Scope: c.Scope(), As: as, Via: ref.CloudWatchAlarm}, &target{ARN: on})
				return err
			}
			return callAs(k, relay, root, aws.ARN{}, nil)
		}
		wantServed(k, "an alarm publishing to the topic", deliver("cloudwatch.amazonaws.com", alarm, snsPublish, topic))
		// The owner is the alarm's account, not the topic's: the default
		// policy admits its own account's alarms only.
		wantDenied(k, "another account's alarm publishing to the topic", deliver("cloudwatch.amazonaws.com", mustARN("arn:aws:cloudwatch:us-east-1:111122223333:alarm:cpu"), snsPublish, topic), "")
		wantDenied(k, "a rule publishing to the topic", deliver("events.amazonaws.com", mustARN("arn:aws:events:us-east-1:000000000000:rule/nightly"), snsPublish, topic), "")
		wantDenied(k, "a bucket publishing to the topic", deliver("s3.amazonaws.com", mustARN("arn:aws:s3:::uploads"), snsPublish, topic), "")
		wantDenied(k, "CloudWatch sending to a queue", deliver("cloudwatch.amazonaws.com", alarm, sqsSend, queue), "")

		forward = keyK
		wantServed(k, "the KMS call SNS forwards, on aws:SourceAccount", deliver("cloudwatch.amazonaws.com", alarm, snsPublish, topic))
		forward = ownerKey
		wantDenied(k, "the KMS call SNS forwards, on aws:SourceOwner", deliver("cloudwatch.amazonaws.com", alarm, snsPublish, topic), "")
	})
}
