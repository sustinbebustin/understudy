package sqs_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
)

// manyAttributes returns n message attributes a0 to a<n-1> of all three
// types: String "v<i>", Number "<i>" and Binary {<i>}, by i modulo 3.
func manyAttributes(n int) map[string]sqsapi.MessageAttributeValue {
	out := make(map[string]sqsapi.MessageAttributeValue, n)
	for i := range n {
		name := "a" + strconv.Itoa(i)
		switch i % 3 {
		case 0:
			out[name] = sqsapi.MessageAttributeValue{DataType: "String", StringValue: new("v" + strconv.Itoa(i))}
		case 1:
			out[name] = sqsapi.MessageAttributeValue{DataType: "Number", StringValue: new(strconv.Itoa(i))}
		default:
			out[name] = sqsapi.MessageAttributeValue{DataType: "Binary", BinaryValue: []byte{byte(i)}}
		}
	}
	return out
}

// The digests of manyAttributes(11) and manyAttributes(100) under the
// algorithm AWS publishes for MD5OfMessageAttributes (sqs.md 6.3), computed
// outside the repo by a Python script that reproduces sqs.md 6.3's
// AWS-recorded vectors. Attributes are digested in the byte order of their
// names, so a10 to a19 come before a2.
const (
	md5Of11Attributes  = "73f765cff6afc3912a2e6832a1d25130"
	md5Of100Attributes = "a72ada767d7f47a92de686ff5a21cb24"
)

// sqs.md 6.1: a message takes up to 100 message attributes, on a standard
// and on a FIFO queue ("A message can contain up to 100 metadata
// attributes", AWS's message quotas page, read 2026-12-30; the limit was 10
// until 2026-12-21). The 101st is refused; the code and text are those
// AWS recorded for the 11th under the old limit, with the new numbers
// (inferred, switch sqs.message-attributes.over-limit).
func TestSendMessageTakes100MessageAttributes(t *testing.T) {
	run(t, func(h *harness) {
		queues := []struct {
			name, url string
			group     *string
		}{
			{"standard", h.queue("many", nil), nil},
			{"FIFO", h.fifoQueue("many.fifo", map[sqsapi.QueueAttributeName]string{"ContentBasedDeduplication": "true"}), new("g")},
		}
		for _, q := range queues {
			for _, tc := range []struct {
				count int
				want  string
			}{{11, md5Of11Attributes}, {100, md5Of100Attributes}} {
				body := q.name + " " + strconv.Itoa(tc.count)
				out, err := h.send(&sqsapi.SendMessageInput{QueueUrl: q.url, MessageBody: body, MessageGroupId: q.group, MessageAttributes: manyAttributes(tc.count)})
				if err != nil {
					h.Errorf("%s queue, %d attributes: SendMessage = %s: %s", q.name, tc.count, err.ID.QueryCode, err.Message)
					continue
				}
				if got := val(out.MD5OfMessageAttributes); got != tc.want {
					h.Errorf("%s queue, %d attributes: MD5OfMessageAttributes = %s, want %s", q.name, tc.count, got, tc.want)
				}
				msgs := h.mustReceive(&sqsapi.ReceiveMessageInput{QueueUrl: q.url, MessageAttributeNames: []string{"All"}})
				if len(msgs) != 1 || val(msgs[0].Body) != body {
					h.Fatalf("%s queue, %d attributes: received %d messages, want the one sent", q.name, tc.count, len(msgs))
				}
				m := msgs[0]
				if len(m.MessageAttributes) != tc.count || val(m.MD5OfMessageAttributes) != tc.want {
					h.Errorf("%s queue: received %d attributes with digest %s, want %d with %s", q.name, len(m.MessageAttributes), val(m.MD5OfMessageAttributes), tc.count, tc.want)
				}
				if last := m.MessageAttributes["a"+strconv.Itoa(tc.count-1)]; last.DataType == "" {
					h.Errorf("%s queue: attribute a%d is missing from the received message", q.name, tc.count-1)
				}
				h.mustDelete(q.url, &m)
			}
			_, err := h.send(&sqsapi.SendMessageInput{QueueUrl: q.url, MessageBody: "over", MessageGroupId: q.group, MessageAttributes: manyAttributes(101)})
			wantError(h.T, err, "InvalidParameterValue", "Number of message attributes [101] exceeds the allowed maximum [100].")
			if got := h.receiveBodies(q.url, 10); len(got) != 0 {
				h.Errorf("%s queue holds %q after the refused send", q.name, got)
			}
		}
	})
}

// sqs.md 6.1: every attribute's name, type and value counts toward the
// size limit, with 100 attributes as with one ("All parts of the message
// attribute, including Name, Type, and Value, are part of the message size
// restriction", AWS's MessageAttributeValue reference): a message exactly
// at MaximumMessageSize passes and one byte more is too long.
func TestMessageAttributesCountTowardTheSizeLimit(t *testing.T) {
	run(t, func(h *harness) {
		url := h.queue("sized", map[sqsapi.QueueAttributeName]string{"MaximumMessageSize": "2048"})
		attrs := manyAttributes(100)
		size := 0
		for name, v := range attrs {
			size += len(name) + len(v.DataType) + len(v.BinaryValue)
			if v.StringValue != nil {
				size += len(*v.StringValue)
			}
		}
		// 290 bytes of names, 600 of types and 194 of values.
		if size != 1084 {
			h.Fatalf("the 100 attributes measure %d bytes, want 1084", size)
		}
		atLimit := strings.Repeat("b", 2048-size)
		if _, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: atLimit, MessageAttributes: attrs}); err != nil {
			h.Fatalf("a message of 2048 bytes with 100 attributes: %s: %s", err.ID.QueryCode, err.Message)
		}
		_, err := h.send(&sqsapi.SendMessageInput{QueueUrl: url, MessageBody: atLimit + "b", MessageAttributes: attrs})
		wantError(h.T, err, "InvalidParameterValue", "One or more parameters are invalid. Reason: Message must be shorter than 2048 bytes.")
	})
}

// sqs.md 6.2: each SendMessageBatch entry takes up to 100 message
// attributes; an entry with 101 fails alone, with the single send's
// refusal (inferred, as in TestSendMessageTakes100MessageAttributes).
func TestSendMessageBatchTakes100MessageAttributesPerEntry(t *testing.T) {
	run(t, func(h *harness) {
		url := h.queue("entries", nil)
		out, err := h.sendBatch(url,
			sqsapi.SendMessageBatchRequestEntry{Id: "n11", MessageBody: "eleven", MessageAttributes: manyAttributes(11)},
			sqsapi.SendMessageBatchRequestEntry{Id: "n101", MessageBody: "over", MessageAttributes: manyAttributes(101)},
			sqsapi.SendMessageBatchRequestEntry{Id: "n100", MessageBody: "hundred", MessageAttributes: manyAttributes(100)},
		)
		if err != nil {
			h.Fatalf("SendMessageBatch = %s: %s", err.ID.QueryCode, err.Message)
		}
		sent := map[string]string{}
		for _, s := range out.Successful {
			sent[s.Id] = val(s.MD5OfMessageAttributes)
		}
		if len(sent) != 2 || sent["n11"] != md5Of11Attributes || sent["n100"] != md5Of100Attributes {
			h.Errorf("Successful = %v, want n11 and n100 with their digests", sent)
		}
		failed := make([]string, 0, len(out.Failed))
		for _, f := range out.Failed {
			failed = append(failed, failure(f))
		}
		if !slices.Equal(failed, []string{"n101 true InvalidParameterValue Number of message attributes [101] exceeds the allowed maximum [100]."}) {
			h.Errorf("Failed = %q, want n101 alone", failed)
		}
		got := h.receiveBodies(url, 10)
		slices.Sort(got)
		if !slices.Equal(got, []string{"eleven", "hundred"}) {
			h.Errorf("queued %q, want the two entries within the limit", got)
		}
	})
}
