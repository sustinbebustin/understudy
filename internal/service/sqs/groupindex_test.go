package sqs

import (
	"strconv"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/clock"
)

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
