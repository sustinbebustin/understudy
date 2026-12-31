package e2e_test

import "testing"

// TestSettleCoversTheWorkerBehindAPublish publishes one message at a time
// and reads the worker's record of it as soon as settle answers, with no
// polling. settle is understudy's own operation, so the reference is its
// documented contract: it "waits until no delivery, invocation or poll is
// pending" (docs/guide/ci.md). The chain from a publish to the Go worker
// has all three: the SNS delivery to the worker's queue, the event source
// mapping's poll of that queue, and the invocation. The poll starts when
// the delivery's send wakes the mapping's poller, by which time settle is
// already waiting on the delivery, so an answer between the wake and the
// poll shows here as a record that does not exist yet.
func TestSettleCoversTheWorkerBehindAPublish(t *testing.T) {
	pipe(t)
	const rounds = 20
	var early []string
	for range rounds {
		id := newID(t)
		publish(t, message{ID: id}, map[string]string{"kind": "order"})
		settle(t)
		if _, ok := getObject(t, processedKey(goWorker, id)); !ok {
			early = append(early, id)
			// The record still arrives; wait so the next round starts idle.
			waitProcessed(t, goWorker, id)
		}
	}
	if len(early) > 0 {
		t.Errorf("settle answered before %s had processed its message in %d of %d rounds (%v); want every record written by the time settle answers", goWorker, len(early), rounds, early)
	}
}
