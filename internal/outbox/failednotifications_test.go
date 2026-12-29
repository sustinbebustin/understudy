package outbox_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/outbox"
)

// failedNotification is one failure an outbox.NotificationReporter heard.
type failedNotification struct {
	topic aws.ARN
	at    clock.Instant
}

// failureLog records the failures it hears.
type failureLog struct{ heard recorder[failedNotification] }

func (l *failureLog) NotificationFailed(_ context.Context, _ *kernel.Call, topic aws.ARN, at clock.Instant) {
	l.heard.add(failedNotification{topic: topic, at: at})
}

// wantFailures checks the failures heard: all of the orders topic, at the
// given offsets from t0.
func (l *failureLog) wantFailures(k *kerneltest.K, t0 clock.Instant, want ...time.Duration) {
	k.Helper()
	heard := l.heard.all()
	got := make([]time.Duration, len(heard))
	for i, f := range heard {
		got[i] = f.at.Sub(t0)
		if f.topic != topic() {
			k.Errorf("failure %d is of %s, want %s", i, f.topic, topic())
		}
	}
	if !slices.Equal(got, want) {
		k.Errorf("failures at %v, want %v", got, want)
	}
}

// A delivery to an HTTP endpoint counts every failed attempt, retries
// included (sns-http-delivery.md 6.6; SNSH-05: 19 for 19 failed attempts).
func TestEveryFailedHTTPAttemptIsReported(t *testing.T) {
	l := &failureLog{}
	runHTTPWith(t, answeringHook(http.StatusServiceUnavailable), outbox.Options{Notifications: l}, func(k *kerneltest.K, o *outbox.Outbox) {
		t0 := k.Clock.Now()
		enqueue(k, o, toHook(k, "http://127.0.0.1:8080/hook", delivery.HTTPNotification, defaultHTTPPolicy()), source(k))
		settled(k)
		advance(k, time.Hour)
		l.wantFailures(k, t0, 0, 20*time.Second, 40*time.Second, time.Minute)
	})
}

// A delivery to a function counts once, however many attempts were made
// (cloudwatch-alarms.md 3.9, aws-doc): here at the fifth, after three
// immediate retries and one a second later (sns.md 7.2).
func TestAFailedLambdaNotificationIsReportedOnce(t *testing.T) {
	l := &failureLog{}
	runWith(t, outbox.Options{Notifications: l}, func(k *kerneltest.K, o *outbox.Outbox) {
		var invokes recorder[string]
		k.Stub(lambdaapi.OpInvoke, func(_ context.Context, _ *kernel.Call, in *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, *awserr.Error) {
			if invokes.add(in.FunctionName) < 4 {
				return nil, lambdaapi.ErrTooManyRequestsException("Rate Exceeded.")
			}
			return nil, lambdaapi.ErrResourceNotFoundException("Function not found: " + in.FunctionName)
		})
		t0 := k.Clock.Now()
		enqueue(k, o, delivery.Request{
			Source: topic(), Mechanism: delivery.SNSToLambda, Policy: delivery.SNSManaged{},
			Target: delivery.LambdaFunction{ARN: arn("lambda", "function:worker"), Event: []byte(`{}`), Invocation: delivery.InvocationEvent},
		}, source(k))
		settled(k)
		l.wantFailures(k, t0)
		advance(k, time.Hour)
		if n := len(invokes.all()); n != 5 {
			k.Errorf("attempts = %d, want 5", n)
		}
		l.wantFailures(k, t0, time.Second)
	})
}

// A delivery a fault rule drops failed as any other does; one its queue
// accepts did not, and one that is not SNS's own is no notification of a
// topic, whatever its target.
func TestOnlyFailedSNSDeliveriesAreReported(t *testing.T) {
	fromRule := toQueue("orders", delivery.None{})
	fromRule.Source, fromRule.Mechanism = arn("events", "rule/orders"), delivery.EventsToSQS
	for _, c := range []struct {
		name   string
		req    delivery.Request
		answer *awserr.Error
		drop   bool
		want   []time.Duration
	}{
		{name: "accepted", req: toQueue("orders", delivery.SNSManaged{})},
		{name: "dropped by a fault rule", req: toQueue("orders", delivery.SNSManaged{}), drop: true, want: []time.Duration{0}},
		{name: "an EventBridge delivery", req: fromRule, answer: sqsapi.ErrQueueDoesNotExist("The specified queue does not exist.")},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := &failureLog{}
			runWith(t, outbox.Options{Notifications: l}, func(k *kerneltest.K, o *outbox.Outbox) {
				stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return c.answer })
				if c.drop {
					if _, err := k.Faults.Add(fault.Rule{
						Match: fault.Match{Mechanisms: []delivery.Mechanism{delivery.SNSToSQS}}, Phase: fault.Delivery,
						Action: fault.DropDelivery{}, Trigger: fault.NextN{N: 1},
					}); err != nil {
						k.Fatal(err)
					}
				}
				t0 := k.Clock.Now()
				enqueue(k, o, c.req, source(k))
				settled(k)
				advance(k, time.Hour)
				if n := len(deliveries(k)); n != 1 {
					k.Fatalf("delivery events = %d, want 1", n)
				}
				l.wantFailures(k, t0, c.want...)
			})
		})
	}
}

// A request egress refuses was never sent, so it is no failure of the
// endpoint (sns-http-delivery.md 7.3).
func TestARefusedHTTPNotificationIsNotReported(t *testing.T) {
	l := &failureLog{}
	runHTTPWith(t, answeringHook(http.StatusOK), outbox.Options{Notifications: l}, func(k *kerneltest.K, o *outbox.Outbox) {
		t0 := k.Clock.Now()
		enqueue(k, o, toHook(k, "http://unlisted.example:8080/hook", delivery.HTTPNotification, defaultHTTPPolicy()), source(k))
		settled(k)
		_, ds := httpDeliveries(k)
		if len(ds) != 1 {
			k.Fatalf("deliveries = %+v, want one", ds)
		}
		if _, refused := ds[0].Outcome.(journal.Refused); !refused {
			k.Errorf("outcome = %#v, want refused", ds[0].Outcome)
		}
		l.wantFailures(k, t0)
	})
}

// A timed-out attempt failed when its 15 seconds were up, not when it was
// sent, so on a running clock it counts in the minute it ended.
func TestATimedOutHTTPAttemptFailsWhenItEnds(t *testing.T) {
	l := &failureLog{}
	runHTTPWith(t, answeringHook(0), outbox.Options{Notifications: l}, func(k *kerneltest.K, o *outbox.Outbox) {
		if _, err := k.Clock.Resume(); err != nil {
			k.Fatal(err)
		}
		t0 := k.Clock.Now()
		enqueue(k, o, toHook(k, "http://127.0.0.1:8080/hook", delivery.HTTPNotification, noRetryHTTPPolicy()), source(k))
		settled(k)
		l.wantFailures(k, t0, 15*time.Second)
	})
}
