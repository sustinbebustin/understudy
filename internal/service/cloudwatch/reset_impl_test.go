package cloudwatch_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/outbox"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/cloudwatch"
)

// interrupted runs interrupt between the outbox's record of an attempt and
// CloudWatch's write of what the outbox reports about it.
type interrupted struct {
	svc       *cloudwatch.Service
	interrupt func()
}

func (r *interrupted) ActionEnded(ctx context.Context, c *kernel.Call, req delivery.Request, at clock.Instant, o delivery.Outcome) {
	r.interrupt()
	r.svc.ActionEnded(ctx, c, req, at, o)
}

func (r *interrupted) NotificationFailed(ctx context.Context, c *kernel.Call, topic aws.ARN, at clock.Instant) {
	r.interrupt()
	r.svc.NotificationFailed(ctx, c, topic, at)
}

// The outbox reports how a delivery ended after the write that records it,
// so a reset of everything can land between the two. The report is about a
// delivery accepted before the reset, so nothing of it is stored in the
// state that follows (docs/guide/snapshots.md, "Resetting"): no
// NumberOfNotificationsFailed point of a topic that is gone, and no Action
// item of an alarm that is gone. That is no failure to log either. Without
// the reset both are stored.
func TestResetBeforeADeliveryReportIsWrittenStoresNothing(t *testing.T) {
	for _, c := range []struct {
		name  string
		reset bool
		want  int
	}{
		{name: "reset", reset: true, want: 0},
		{name: "no reset", want: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			box := outbox.New()
			var errorLog bytes.Buffer
			kerneltest.Run(t, func(k *kerneltest.K) {
				k.Stub(snsapi.OpPublish, func(context.Context, *kernel.Call, *snsapi.PublishInput) (*snsapi.PublishOutput, *awserr.Error) {
					return &snsapi.PublishOutput{MessageId: new("m")}, nil
				})
				k.Stub(sqsapi.OpSendMessage, func(context.Context, *kernel.Call, *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
					return nil, sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")
				})
				svc := cloudwatch.New(k.Deps(cloudwatchapi.Service()), cloudwatch.Options{})
				reports := 0
				reporter := &interrupted{svc: svc, interrupt: func() {
					reports++
					if !c.reset {
						return
					}
					release := k.Kernel.Gate().Exclusive()
					defer release()
					box.Reset(kernel.ResetScope{})
					svc.Reset(kernel.ResetScope{})
				}}
				if err := box.Bind(k.Kernel, outbox.Options{Alarms: reporter, Notifications: reporter}); err != nil {
					k.Fatal(err)
				}
				h := &harness{K: k, svc: svc}

				if _, err := box.Enqueue(delivery.Request{
					Source: aws.ARN{Partition: "aws", Service: "sns", Region: "us-east-1", Account: "000000000000", Resource: "orders"}, Mechanism: delivery.SNSToSQS,
					Target: delivery.SQSQueue{ARN: aws.ARN{Partition: "aws", Service: "sqs", Region: "us-east-1", Account: "000000000000", Resource: "gone"}, Body: "{}"},
					Policy: delivery.SNSManaged{},
				}, ref.Cause{}, k.Clock.Now()); err != nil {
					h.Fatal(err)
				}
				synctest.Wait()
				if got := must(h, cloudwatchapi.OpListMetrics, &cloudwatchapi.ListMetricsInput{Namespace: new("AWS/SNS")}).Metrics; reports != 1 || len(got) != c.want {
					h.Errorf("after %d reports of a failed SNS delivery ListMetrics = %+v, want 1 report and %d metrics", reports, got, c.want)
				}

				must(h, cloudwatchapi.OpPutMetricAlarm, cwalarm("cpu", "Load", "ignore", h.arnIn("sns", "alerts")))
				must(h, cloudwatchapi.OpSetAlarmState, &cloudwatchapi.SetAlarmStateInput{AlarmName: "cpu", StateValue: cloudwatchapi.StateValueAlarm, StateReason: "set"})
				synctest.Wait()
				if got := h.history(&cloudwatchapi.DescribeAlarmHistoryInput{HistoryItemType: new(cloudwatchapi.HistoryItemTypeAction)}); reports != 2 || len(got) != c.want {
					h.Errorf("after %d reports DescribeAlarmHistory lists the Action items %v, want 2 reports and %d items", reports, summaries(got), c.want)
				}
			}, kerneltest.Services(cloudwatchapi.Service(), snsapi.Service(), sqsapi.Service()), kerneltest.Deliver(box),
				kerneltest.Log(slog.New(slog.NewTextHandler(&errorLog, &slog.HandlerOptions{Level: slog.LevelError}))))
			if errorLog.Len() != 0 {
				t.Errorf("logged as an error:\n%s", errorLog.String())
			}
		})
	}
}
