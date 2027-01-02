package sqs

import (
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/ids"
)

// bodiesOf lists the ids and bodies of ms, what the tests below compare.
func bodiesOf(ms []Message) []string {
	out := make([]string, len(ms))
	for i := range ms {
		out[i] = string(ms[i].ID) + "=" + ms[i].Body
	}
	return out
}

// queuedBodies lists the ids and bodies of ms, as bodiesOf does.
func queuedBodies(ms *Messages) []string {
	var out []string
	for _, m := range ms.all() {
		out = append(out, string(m.ID)+"="+m.Body)
	}
	return out
}

// drawInstant draws one of the instants of drawMessage's messages.
func drawInstant(t *rapid.T, label string) clock.Instant {
	return clock.FromWire(time.Date(2026, 1, 1, 0, 0, rapid.IntRange(0, 9).Draw(t, label), 0, time.UTC))
}

// drawMessage draws the n-th message of a test.
func drawMessage(t *rapid.T, n int) Message {
	return Message{
		ID: ids.MessageID("m" + strconv.Itoa(n)), Body: "sent", GroupID: "g" + strconv.Itoa(rapid.IntRange(0, 9).Draw(t, "group")),
		RetentionStart: drawInstant(t, "retentionStart"), VisibleAt: drawInstant(t, "visibleAt"),
	}
}

// checkDerived compares what ms answers from what it derives from its
// messages, the messages past a retention, the receivable ones and the
// receivable message groups, with what reading all of want says.
func checkDerived(t *rapid.T, ms *Messages, want []Message) {
	const retention = time.Second
	now := drawInstant(t, "now")
	var expired, receivable, gotReceivable []int
	var names []string
	groups := map[string][]int{}
	for i := range want {
		m := &want[i]
		if m.expired(retention, now) {
			expired = append(expired, i)
		}
		if m.visible(now) {
			receivable = append(receivable, i)
		}
		if _, ok := groups[m.GroupID]; !ok {
			names = append(names, m.GroupID)
		}
		groups[m.GroupID] = append(groups[m.GroupID], i)
	}
	if got := ms.expired(retention, now); !slices.Equal(got, expired) {
		t.Fatalf("expired at %s = %v, want %v", now, got, expired)
	}
	for i, m := range ms.receivable(now) {
		if m.ID != want[i].ID {
			t.Fatalf("receivable message %d is %s, want %s", i, m.ID, want[i].ID)
		}
		gotReceivable = append(gotReceivable, i)
	}
	if !slices.Equal(gotReceivable, receivable) {
		t.Fatalf("receivable at %s = %v, want %v", now, gotReceivable, receivable)
	}
	names = slices.DeleteFunc(names, func(name string) bool { return !want[groups[name][0]].visible(now) })
	// A receive stops at the group that fills it.
	limit := rapid.IntRange(1, 10).Draw(t, "groupsRead")
	read := 0
	for group := range ms.receivableGroups(now) {
		if read == len(names) {
			t.Fatalf("more receivable message groups at %s than %q", now, names)
		}
		var at []int
		for _, p := range group.at {
			at = append(at, ms.indexOf(ms.seek(p)))
		}
		if name := names[read]; !slices.Equal(at, groups[name]) {
			t.Fatalf("receivable message group %d at %s holds messages %v, want those of %s, %v", read, now, at, name, groups[name])
		}
		read++
		if read == limit {
			return
		}
	}
	if read != len(names) {
		t.Fatalf("%d receivable message groups at %s, want %q", read, now, names)
	}
}

// A working copy's changes (Queue.clone) reach the stored record only when
// the write stores the copy back: rounds of appends, changes in place and
// removals, each committed or discarded, leave the stored messages exactly
// as a plain slice model says, and a discarded round changes nothing, nor
// does saving the queue and loading it back. What a working copy derives
// from its messages agrees with them throughout, though it shares some of
// it with the stored record.
func TestWorkingCopiesNeverChangeTheStoredQueue(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var stored Queue
		var model []Message
		next := 0
		for range rapid.IntRange(0, 4*messageChunkSize).Draw(t, "backlog") {
			m := drawMessage(t, next)
			next++
			stored.Messages.push(m)
			model = append(model, m)
		}
		for round := range rapid.IntRange(1, 8).Draw(t, "rounds") {
			before := queuedBodies(&stored.Messages)
			work, want := stored.clone(), slices.Clone(model)
			// Half the rounds only change messages in place, which must
			// show in a discarded copy by itself.
			ops := []int{1, 2}
			if rapid.Bool().Draw(t, "resizes") {
				ops = []int{0, 1, 2, 3}
			}
			for range rapid.IntRange(0, 3*messageChunkSize).Draw(t, "ops") {
				switch op := rapid.SampledFrom(ops).Draw(t, "op"); {
				case op == 0 || len(want) == 0:
					m := drawMessage(t, next)
					next++
					work.Messages.push(m)
					want = append(want, m)
				case op == 1:
					i := rapid.IntRange(0, len(want)-1).Draw(t, "change")
					body, visibleAt := "changed in round "+strconv.Itoa(round), drawInstant(t, "changedVisibleAt")
					m := work.Messages.change(i)
					m.Body, m.VisibleAt = body, visibleAt
					want[i].Body, want[i].VisibleAt = body, visibleAt
				case op == 2:
					checkDerived(t, &work.Messages, want)
				default:
					// Sparse removals let the queue grow past a chunk.
					var at []int
					oneIn := rapid.IntRange(1, 16).Draw(t, "oneIn")
					for i := range want {
						if rapid.IntRange(1, oneIn).Draw(t, "remove") == 1 {
							at = append(at, i)
						}
					}
					work.Messages.remove(at)
					for _, i := range slices.Backward(at) {
						want = slices.Delete(want, i, i+1)
					}
				}
			}
			if got := queuedBodies(&stored.Messages); !slices.Equal(got, before) {
				t.Fatalf("round %d: the working copy changed the stored record: %q, was %q", round, got, before)
			}
			if got := queuedBodies(&work.Messages); !slices.Equal(got, bodiesOf(want)) {
				t.Fatalf("round %d: working copy = %q, want %q", round, got, bodiesOf(want))
			}
			if rapid.Bool().Draw(t, "commit") {
				stored, model = work, want
			}
			if rapid.IntRange(0, 3).Draw(t, "reload") == 0 {
				stored = reloaded(t, &stored)
			}
		}
	})
}

// reloaded is q saved and loaded back.
func reloaded(t *rapid.T, q *Queue) Queue {
	c := codec()
	data, err := c.Marshal(&State{Queues: map[string]Queue{"q": *q}})
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := c.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st.Queues["q"]
}

// A queue reference in the state is stored as the queue's ARN and read
// back as the same queue; one that is not an SQS queue ARN fails the
// load instead of quietly naming no queue.
func TestQueueReferencesLoadOnlyAsQueueARNs(t *testing.T) {
	c := codec()
	policy := func(target string) []byte {
		return []byte(`{"queues":{"src":{"name":"src","created":"2026-01-01T00:00:00Z","modified":"2026-01-01T00:00:00Z","attributes":{"maximumMessageSize":1048576,"messageRetentionPeriod":345600,"visibilityTimeout":30,"sqsManagedSseEnabled":true,"kmsDataKeyReusePeriodSeconds":300,"redrivePolicy":{"deadLetterTargetArn":"` + target + `","maxReceiveCount":3}}}}}`)
	}
	var st State
	if err := c.Unmarshal(policy("arn:aws:sqs:us-east-1:000000000000:dlq"), &st); err != nil {
		t.Fatal(err)
	}
	if got := st.Queues["src"].Attributes.RedrivePolicy.DeadLetterTarget.arn().String(); got != "arn:aws:sqs:us-east-1:000000000000:dlq" {
		t.Errorf("loaded target = %s", got)
	}
	for _, bad := range []string{"dlq", "arn:aws:sns:us-east-1:000000000000:dlq", "arn:aws:sqs:us-east-1:0:dlq", "arn:aws:sqs:us-east-1:000000000000:dlq:extra"} {
		if err := c.Unmarshal(policy(bad), &State{}); err == nil {
			t.Errorf("a redrive target of %q loaded", bad)
		}
	}
}

// DedupCache answers like a plain map with windows, whatever generations
// and prunes it went through, through a snapshot round trip too, and a
// working copy's additions reach the stored cache only when committed. As
// SendMessage does, a key is added only while no open entry holds it.
func TestDedupCacheActsAsAMapOfWindows(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		start := clock.FromWire(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		now := start
		var stored DedupCache
		model := map[string]Dedup{}
		keys := rapid.IntRange(1, 3*dedupGenerationSize).Draw(t, "keys")
		check := func(c *DedupCache, m map[string]Dedup, what string) {
			for k := range keys {
				key := strconv.Itoa(k)
				d, open := m[key]
				open = open && now.Before(d.Expires)
				got, ok := c.get(key, now)
				if ok != open || (ok && got != d) {
					t.Fatalf("%s: get(%s) at %s = %+v, %v; want %+v, %v", what, key, now, got, ok, d, open)
				}
			}
		}
		for range rapid.IntRange(1, 6).Draw(t, "rounds") {
			work, want := stored, map[string]Dedup{}
			maps.Copy(want, model)
			work.lend()
			for range rapid.IntRange(0, 4*dedupGenerationSize).Draw(t, "ops") {
				now = now.Add(time.Duration(rapid.IntRange(0, 3).Draw(t, "advance")) * time.Second)
				key := strconv.Itoa(rapid.IntRange(0, keys-1).Draw(t, "key"))
				if _, open := work.get(key, now); open {
					continue
				}
				d := Dedup{MessageID: ids.MessageID(key + "@" + now.String()), Expires: now.Add(time.Duration(rapid.IntRange(1, 600).Draw(t, "window")) * time.Second)}
				work.put(key, d)
				want[key] = d
				if rapid.IntRange(0, 9).Draw(t, "prune") == 0 {
					work.prune(now)
				}
			}
			check(&work, want, "working copy")
			if rapid.Bool().Draw(t, "commit") {
				stored, model = work, want
			}
			check(&stored, model, "stored")
		}
		c := codec()
		data, err := c.Marshal(&State{Queues: map[string]Queue{"q.fifo": {Name: "q.fifo", FIFO: &FIFO{Dedup: stored}}}})
		if err != nil {
			t.Fatal(err)
		}
		var loaded State
		if err := c.Unmarshal(data, &loaded); err != nil {
			t.Fatal(err)
		}
		dedup := loaded.Queues["q.fifo"].FIFO.Dedup
		check(&dedup, model, "loaded")
	})
}
