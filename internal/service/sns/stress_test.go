package sns_test

import (
	"math/big"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/snsapi"
)

// Publishers that publish to a FIFO topic at once, one message or a batch
// at a time, reach every subscribed FIFO queue with every message exactly
// once and, per message group, in the order of the sequence numbers SNS
// answered (sns.md 4.3, 5.3): a delivery never overtakes one its group
// numbered before it, however their hand-overs to the outbox interleave.
// Afterwards nothing is pending and no later attempt runs.
func TestStressFIFOTopicKeepsGroupOrderUnderConcurrentPublishers(t *testing.T) {
	const queues, groups, publishers, perPublisher = 3, 3, 6, 20
	run(t, func(h *harness) {
		topic := h.topic("events.fifo", map[string]string{"FifoTopic": "true"})
		for q := range queues {
			h.subscribe(topic, "sqs", "arn:aws:sqs:us-east-1:000000000000:q"+strconv.Itoa(q)+".fifo", map[string]string{"RawMessageDelivery": "true"})
		}
		var (
			mu       sync.Mutex
			sequence = map[string]*big.Int{} // by message body
		)
		numbered := func(body string, seq *string) {
			n, ok := new(big.Int), seq != nil
			if ok {
				n, ok = n.SetString(*seq, 10)
			}
			if !ok {
				h.Errorf("the publish of %s answered no decimal SequenceNumber", body)
				return
			}
			mu.Lock()
			sequence[body] = n
			mu.Unlock()
		}
		var wg sync.WaitGroup
		for p := range publishers {
			wg.Go(func() {
				group := "g" + strconv.Itoa(p%groups)
				body := func(i int) string { return group + ":" + strconv.Itoa(p) + "-" + strconv.Itoa(i) }
				for i := 0; i < perPublisher; {
					if i%10 != 5 {
						out, err := call(h, snsapi.OpPublish, &snsapi.PublishInput{TopicArn: &topic, Message: body(i), MessageGroupId: &group, MessageDeduplicationId: new(body(i))})
						if err != nil {
							h.Errorf("Publish = %s %q", err.ID.QueryCode, err.Message)
							return
						}
						numbered(body(i), out.SequenceNumber)
						i++
						continue
					}
					entries := make([]snsapi.PublishBatchRequestEntry, 5)
					for k := range entries {
						entries[k] = snsapi.PublishBatchRequestEntry{Id: strconv.Itoa(k), Message: body(i + k), MessageGroupId: &group, MessageDeduplicationId: new(body(i + k))}
					}
					out, err := call(h, snsapi.OpPublishBatch, &snsapi.PublishBatchInput{TopicArn: topic, PublishBatchRequestEntries: entries})
					if err != nil || len(out.Successful) != len(entries) {
						h.Errorf("PublishBatch = %+v, %v", out, err)
						return
					}
					for k, r := range out.Successful {
						numbered(body(i+k), r.SequenceNumber)
					}
					i += len(entries)
				}
			})
		}
		wg.Wait()
		h.settle()
		if h.Failed() {
			return
		}

		const total = publishers * perPublisher
		sent := h.sent.all()
		if len(sent) != queues*total {
			h.Fatalf("the queues received %d messages, want %d", len(sent), queues*total)
		}
		// last is, per queue and group, the sequence number received last.
		last := map[string]*big.Int{}
		seen := map[string]bool{}
		for _, in := range sent {
			queue := in.QueueUrl[strings.LastIndexByte(in.QueueUrl, '/')+1:]
			n, published := sequence[in.MessageBody]
			group, _, _ := strings.Cut(in.MessageBody, ":")
			switch {
			case !published:
				h.Fatalf("%s received %q, which nobody published", queue, in.MessageBody)
			case seen[queue+"/"+in.MessageBody]:
				h.Fatalf("%s received %s twice", queue, in.MessageBody)
			case in.MessageGroupId == nil || *in.MessageGroupId != group:
				h.Fatalf("%s received %s in group %v, want %s", queue, in.MessageBody, in.MessageGroupId, group)
			}
			seen[queue+"/"+in.MessageBody] = true
			if before := last[queue+"/"+group]; before != nil && before.Cmp(n) >= 0 {
				h.Fatalf("%s received %s, numbered %s, after a message of its group numbered %s", queue, in.MessageBody, n, before)
			}
			last[queue+"/"+group] = n
		}

		h.advance(24 * time.Hour)
		h.settle()
		if more := len(h.sent.all()) - len(sent); more != 0 {
			h.Errorf("%d more sends ran after every delivery had ended", more)
		}
	})
}
