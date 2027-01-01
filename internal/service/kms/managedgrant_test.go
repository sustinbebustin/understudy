package kms_test

import (
	"context"
	"testing"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/api/kmsapi"
	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// The policy of alias/aws/sqs grants the account's principals through SQS,
// never a service principal: "if you are using an AWS-managed KMS key, you
// can't modify the default key policy. Therefore, to provide access to other
// services and cross-accounts, use customer managed key"
// (iam-enforcement-surfaces.md 7.1). So the data key SQS generates for a
// user's message is recorded as granted by the key, and the one it
// generates for another account's user, or for a message SNS delivers, is
// not.
func TestAManagedKeyGrantsOnlyItsAccountsPrincipals(t *testing.T) {
	topic, err := aws.ParseARN("arn:aws:sns:us-east-1:000000000000:orders")
	if err != nil {
		t.Fatal(err)
	}
	other, err := aws.ParseAccountID("111111111111")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		caller  aws.AccountID
		sender  kernel.PrincipalMode
		granted bool
	}{
		"the caller sends":             {aws.DefaultAccount(), kernel.AsCaller{}, true},
		"another account's user sends": {other, kernel.AsCaller{}, false},
		"SNS delivers":                 {aws.DefaultAccount(), kernel.AsService{Name: "sns.amazonaws.com", Source: topic}, false},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(h *harness) {
				owner := h.Scope
				h.Scope.Account = tc.caller
				h.Stub(sqsapi.OpSendMessage, func(ctx context.Context, c *kernel.Call, _ *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
					if _, err := kernel.Invoke(ctx, h.Kernel, c, kmsapi.OpGenerateDataKey,
						kernel.Target{Scope: c.Scope(), As: kernel.AsCaller{}, Via: ref.KMSForward},
						&kmsapi.GenerateDataKeyInput{KeyId: "alias/aws/sqs", KeySpec: new(kmsapi.DataKeySpecAes256)}); err != nil {
						return nil, err
					}
					return &sqsapi.SendMessageOutput{}, nil
				})
				h.Stub(snsapi.OpPublish, func(ctx context.Context, c *kernel.Call, _ *snsapi.PublishInput) (*snsapi.PublishOutput, *awserr.Error) {
					if _, err := kernel.Invoke(ctx, h.Kernel, c, sqsapi.OpSendMessage,
						kernel.Target{Scope: owner, As: tc.sender, Via: ref.SNSDelivery}, &sqsapi.SendMessageInput{QueueUrl: "keyed", MessageBody: "hello"}); err != nil {
						return nil, err
					}
					return &snsapi.PublishOutput{}, nil
				})
				must(h, snsapi.OpPublish, &snsapi.PublishInput{Message: "hello"})
				uses := h.Access.Usage(access.Filter{Service: "kms"})
				if len(uses) != 1 || uses[0].GrantedByResource != tc.granted {
					h.Errorf("kms uses = %+v; want one, granted by the key: %t", uses, tc.granted)
				}
			}, kerneltest.Services(sqsapi.Service(), snsapi.Service()))
		})
	}
}
