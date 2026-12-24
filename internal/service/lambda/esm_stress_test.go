package lambda_test

import (
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
)

// An SQS event source mapping that is disabled, enabled and resized again
// and again while senders fill its queue loses nothing: once it is left
// enabled the function has received every message sent, and the queue is
// empty. The function succeeds every time, so each invoked batch is
// deleted; a batch a disable made the poller give back returns to the
// queue and is invoked later. Lambda delivers at least once
// (lambda-events.md 3), so a message may reach the function again; none
// may be invented.
func TestStressSQSMappingKeepsEveryMessageWhileItChurns(t *testing.T) {
	const senders, perSender, updates = 6, 40, 60
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", map[sqsapi.QueueAttributeName]string{sqsapi.QueueAttributeNameVisibilityTimeout: "30"})
		m := h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(10))})
		h.quiesce()
		// update changes the mapping; a mapping still in a transition
		// refuses it with ResourceInUseException.
		update := func(in *lambdaapi.UpdateEventSourceMappingInput) bool {
			in.UUID = *m.UUID
			_, err := h.Invoke(h.Context(), lambdaapi.OpUpdateEventSourceMapping, in)
			if err != nil && err.ID.Shape != lambdaapi.IdentityResourceInUseException().Shape {
				h.Errorf("UpdateEventSourceMapping = %s: %s", err.ID.JSONType, err.Message)
			}
			return err == nil
		}
		var wg sync.WaitGroup
		for s := range senders {
			wg.Go(func() {
				for i := range perSender {
					in := &sqsapi.SendMessageInput{QueueUrl: url, MessageBody: strconv.Itoa(s) + "-" + strconv.Itoa(i)}
					if _, err := h.Invoke(h.Context(), sqsapi.OpSendMessage, in); err != nil {
						h.Errorf("SendMessage = %s: %s", err.ID.JSONType, err.Message)
					}
				}
			})
		}
		wg.Go(func() {
			for i := range updates {
				update(&lambdaapi.UpdateEventSourceMappingInput{Enabled: new(i%2 == 1), BatchSize: new(int32(1 + i%10))})
			}
		})
		wg.Wait()
		// Leave it enabled, then let what a disable gave back return.
		for range 100 {
			h.quiesce()
			if update(&lambdaapi.UpdateEventSourceMappingInput{Enabled: new(true)}) {
				break
			}
		}
		for range 10 {
			h.quiesce()
			if visible, inFlight := h.depth(url); visible+inFlight == 0 {
				break
			}
			h.advancePolled(31 * time.Second)
		}
		if visible, inFlight := h.depth(url); visible != 0 || inFlight != 0 {
			h.Errorf("the queue still holds %d visible and %d in-flight messages under an enabled mapping", visible, inFlight)
		}
		got := map[string]int{}
		for _, batch := range rec.bodies() {
			if len(batch) == 0 || len(batch) > 10 {
				h.Errorf("an invocation carried %d records, want 1 to 10", len(batch))
			}
			for _, body := range batch {
				got[body]++
			}
		}
		var missing []string
		for s := range senders {
			for i := range perSender {
				body := strconv.Itoa(s) + "-" + strconv.Itoa(i)
				if got[body] == 0 {
					missing = append(missing, body)
				}
				delete(got, body)
			}
		}
		if len(missing) > 0 {
			h.Errorf("the function never received %d of the %d messages sent: %v", len(missing), senders*perSender, missing)
		}
		if len(got) > 0 {
			h.Errorf("the function received messages nobody sent: %v", slices.Sorted(func(yield func(string) bool) {
				for b := range got {
					if !yield(b) {
						return
					}
				}
			}))
		}
	})
}
