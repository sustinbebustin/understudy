package lambda_test

import (
	"bytes"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/journal"
)

// givenBack counts the times a poller released the pins of a batch it held
// without invoking it (giveBack): its HoldVisibility calls in RELEASE mode.
// A batch whose invocation succeeded is deleted, which needs no release.
func givenBack(h *execHarness) int {
	calls := esmCalls(h, sqsapi.OpHoldVisibility.Descriptor().ID)
	n := 0
	for i := range calls {
		if call, ok := calls[i].Detail.(journal.APICall); ok && bytes.Contains(call.Input.JSON(), []byte(`"`+sqsapi.HoldVisibilityModeRelease+`"`)) {
			n++
		}
	}
	return n
}

// An SQS event source mapping that is disabled, enabled and resized again
// and again while senders fill its queue loses nothing. A round is a burst
// of sends and one update, then a second of emulator time, half the
// batching window, so batches wait in their window across rounds. A
// disable that finds a batch held has the poller give it back to the queue
// for a later invocation, not delete it. Once the mapping is left enabled the
// function has received every message sent, and the queue is empty. The
// function succeeds every time, so each invoked batch is deleted. Lambda
// delivers at least once (lambda-events.md 3), so a message may reach the
// function again; none may be invented.
//
// The races between a step and an update that re-enables the mapping or
// asks for another step have windows a few instructions wide, which this
// schedule does not reach: TestESMReenabledDuringDisablingStepKeepsPolling
// and TestStepEndFollowsARequestMadeWhileItRan hold them open.
func TestStressSQSMappingKeepsEveryMessageWhileItChurns(t *testing.T) {
	const cycles, senders, perRound, batchSize = 6, 4, 3, 10
	rec := &recorder{}
	runESM(t, rec, func(h *execHarness) {
		url, arn := h.queue("orders", map[sqsapi.QueueAttributeName]string{sqsapi.QueueAttributeNameVisibilityTimeout: "30"})
		m := h.mapQueue(arn, lambdaapi.CreateEventSourceMappingInput{BatchSize: new(int32(batchSize)), MaximumBatchingWindowInSeconds: new(int32(2))})
		h.quiesce()
		update := func(in *lambdaapi.UpdateEventSourceMappingInput) {
			in.UUID = *m.UUID
			if _, err := h.Invoke(h.Context(), lambdaapi.OpUpdateEventSourceMapping, in); err != nil {
				h.Errorf("UpdateEventSourceMapping = %s: %s", err.ID.JSONType, err.Message)
			}
		}
		body := func(round, s, i int) string {
			return strconv.Itoa(round) + "-" + strconv.Itoa(s) + "-" + strconv.Itoa(i)
		}
		// round sends a burst from every sender while change, when not nil,
		// updates the mapping, then lets a second pass.
		round := func(n int, change *lambdaapi.UpdateEventSourceMappingInput) {
			var wg sync.WaitGroup
			for s := range senders {
				wg.Go(func() {
					for i := range perRound {
						in := &sqsapi.SendMessageInput{QueueUrl: url, MessageBody: body(n, s, i)}
						if _, err := h.Invoke(h.Context(), sqsapi.OpSendMessage, in); err != nil {
							h.Errorf("SendMessage = %s: %s", err.ID.JSONType, err.Message)
						}
					}
				})
			}
			if change != nil {
				wg.Go(func() { update(change) })
			}
			wg.Wait()
			h.quiesce()
			h.advancePolled(time.Second)
		}
		for c := range cycles {
			// A batch size the burst overfills several times, so the poller
			// invokes while the senders run.
			round(4*c, &lambdaapi.UpdateEventSourceMappingInput{BatchSize: new(int32(1 + c%5))})
			// The full size again, set before the burst: of its messages and
			// the few the last round left, the poller invokes one batch and
			// holds the rest in a window that outlasts the round.
			update(&lambdaapi.UpdateEventSourceMappingInput{BatchSize: new(int32(batchSize))})
			round(4*c+1, nil)
			disable := &lambdaapi.UpdateEventSourceMappingInput{Enabled: new(false)}
			if c%2 == 0 {
				// Every other disable comes before its round's burst, when
				// it is sure to find that batch held; the others race the
				// burst, which may fill the batch and have it invoked first.
				before := givenBack(h)
				update(disable)
				h.quiesce()
				if givenBack(h) == before {
					h.Errorf("cycle %d: the disable gave no batch back; the round before should leave one held", c)
				}
				disable = nil
			}
			round(4*c+2, disable)
			round(4*c+3, &lambdaapi.UpdateEventSourceMappingInput{Enabled: new(true)})
		}
		// The last round left it enabled; what a disable gave back returns
		// when its visibility timeout ends.
		for range 10 {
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
			if len(batch) == 0 || len(batch) > batchSize {
				h.Errorf("an invocation carried %d records, want 1 to %d", len(batch), batchSize)
			}
			for _, b := range batch {
				got[b]++
			}
		}
		var missing []string
		for n := range 4 * cycles {
			for s := range senders {
				for i := range perRound {
					b := body(n, s, i)
					if got[b] == 0 {
						missing = append(missing, b)
					}
					delete(got, b)
				}
			}
		}
		if len(missing) > 0 {
			h.Errorf("the function never received %d of the %d messages sent: %v", len(missing), 4*cycles*senders*perRound, missing)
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
