package sqs

import (
	"strconv"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/clock"
)

// A receive that finds the whole backlog hidden does not read it again until
// a message can be visible, nor looks for expired messages until one can be
// past the retention. The test moves the messages' times back without
// Messages.change, which would note it, so a receive that still finds
// nothing read no message.
func TestAnotherPollDoesNotReadTheHiddenBacklog(t *testing.T) {
	t.Parallel()
	const backlog, retention = 4 * messageChunkSize, time.Hour
	now := clock.FromWire(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	visibleAt := now.Add(time.Minute)
	for _, tt := range []struct {
		name string
		fifo *FIFO
	}{
		{name: "standard"},
		{name: "fifo", fifo: &FIFO{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			queue := Queue{FIFO: tt.fifo}
			for n := range backlog {
				queue.Messages.push(Message{GroupID: strconv.Itoa(n), RetentionStart: now, VisibleAt: visibleAt})
			}
			// A standard receive always reads the tail.
			if len(queue.Messages.tail) > 0 {
				t.Fatalf("%d messages are in the tail, want all in sealed chunks", len(queue.Messages.tail))
			}
			taken := func(at clock.Instant) int {
				take, move := plan(&State{}, queueRef{}, &queue, 10, at)
				return len(take) + len(move)
			}
			if n := taken(now); n > 0 {
				t.Fatalf("a receive finds %d messages, want every one hidden", n)
			}
			if at := queue.Messages.expired(retention, now); len(at) > 0 {
				t.Fatalf("messages %v are expired, want none", at)
			}

			for _, c := range queue.Messages.chunks {
				for j := range c.msgs {
					c.msgs[j].VisibleAt = now
					c.msgs[j].RetentionStart = now.Add(-retention)
				}
			}
			if n := taken(visibleAt.Add(-time.Nanosecond)); n > 0 {
				t.Errorf("a receive before any message can be visible finds %d: it read the backlog again", n)
			}
			if at := queue.Messages.expired(retention, now.Add(retention-time.Nanosecond)); len(at) > 0 {
				t.Errorf("before any message can be past the retention, %d are found expired: the backlog was read", len(at))
			}

			if n := taken(visibleAt); n != 10 {
				t.Errorf("a receive once the messages are visible finds %d, want 10", n)
			}
			if at := queue.Messages.expired(retention, now.Add(retention)); len(at) != backlog {
				t.Errorf("%d messages are found expired at the end of the retention, want %d", len(at), backlog)
			}
		})
	}
}

// A FIFO receive passes the message groups that are blocked without looking
// at each, so a consumer polling while its workers hold every group pays the
// same however many there are. Looking at each would cost 200 times as much
// here; the fastest of many rounds keeps a busy machine out of the figures.
func TestPollingBlockedGroupsCostsTheSameHoweverMany(t *testing.T) {
	now := clock.FromWire(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	poll := func(groups int) time.Duration {
		queue := Queue{FIFO: &FIFO{}}
		for n := range groups {
			queue.Messages.push(Message{GroupID: strconv.Itoa(n), RetentionStart: now, VisibleAt: now.Add(time.Minute)})
		}
		fastest := time.Duration(0)
		for round := range 30 {
			start := time.Now()
			for range 100 {
				if take, move := plan(&State{}, queueRef{}, &queue, 10, now); len(take)+len(move) > 0 {
					t.Fatalf("a receive takes %v and moves %v, want every group blocked", take, move)
				}
			}
			if took := time.Since(start); round == 0 || took < fastest {
				fastest = took
			}
		}
		return fastest / 100
	}
	few, many := poll(100), poll(20_000)
	if many > 20*few {
		t.Errorf("an empty receive takes %s with 20000 message groups blocked and %s with 100: it looks at every group", many, few)
	}
}
