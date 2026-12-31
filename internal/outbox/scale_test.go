package outbox_test

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/outbox"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// backlogs are the kinds of delivery that can be pending in the scope a
// FIFO delivery lands in; each builds the i-th of them.
var backlogs = []struct {
	name string
	req  func(i int) delivery.Request
}{
	{"one-other-group", func(i int) delivery.Request { return toFIFO("other", strconv.Itoa(i)) }},
	{"group-per-message", func(i int) delivery.Request { return toFIFO("other-"+strconv.Itoa(i), strconv.Itoa(i)) }},
	{"standard-queue", func(int) delivery.Request { return toQueue("orders", delivery.SNSManaged{}) }},
}

// allocated is the heap bytes fn allocates.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A delivery into a FIFO message group reads the group's lane, not the
// scope's whole backlog, so it costs the same whatever else is pending and
// a burst drains in linear time. A copy of the backlog per delivery would
// cost about 5 MB here, far past the 4x margin.
func TestFIFODeliveryCostDoesNotGrowWithTheBacklog(t *testing.T) {
	const backlog, sample = 5_000, 100
	for _, tt := range backlogs {
		t.Run(tt.name, func(t *testing.T) {
			run(t, func(k *kerneltest.K, o *outbox.Outbox) {
				stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
				cause := source(k)
				deliver := func() uint64 {
					return allocated(func() {
						for i := range sample {
							enqueue(k, o, toFIFO("g", strconv.Itoa(i)), cause)
						}
						settled(k)
					}) / sample
				}
				empty := deliver()
				later := k.Clock.Now().Add(time.Hour)
				for i := range backlog {
					if _, err := o.Enqueue(tt.req(i), cause, later); err != nil {
						k.Fatal(err)
					}
				}
				full := deliver()
				if n := len(o.Resources(k.Scope)); n != backlog {
					k.Fatalf("%d deliveries pending, want the backlog of %d", n, backlog)
				}
				if full > 4*empty {
					k.Errorf("a FIFO delivery beside %d pending ones allocates %d bytes, one on its own %d: deliveries copy the backlog", backlog, full, empty)
				}
			})
		})
	}
	t.Run("own-group", func(t *testing.T) {
		// drain is the bytes allocated to enqueue and deliver n messages of
		// one group.
		drain := func(n int) (total uint64) {
			run(t, func(k *kerneltest.K, o *outbox.Outbox) {
				q := stubQueues(k, func(int, *sqsapi.SendMessageInput) *awserr.Error { return nil })
				cause := source(k)
				later := k.Clock.Now().Add(time.Hour)
				total = allocated(func() {
					for i := range n {
						if _, err := o.Enqueue(toFIFO("g", strconv.Itoa(i)), cause, later); err != nil {
							k.Fatal(err)
						}
					}
					advance(k, time.Hour)
				})
				if got := len(q.sent()); got != n {
					k.Fatalf("%d messages delivered, want %d", got, n)
				}
			})
			return total
		}
		const group = backlog / 2
		few, many := drain(sample)/sample, drain(group)/group
		if many > 4*few {
			t.Errorf("each delivery of a group of %d allocates %d bytes, of a group of %d %d: deliveries copy their lane", group, many, sample, few)
		}
	})
}

// Every message of a burst over several FIFO groups arrives exactly once
// and each group in the order its writes committed (sns.md 4.3, 10),
// whatever order the deliveries reach the outbox in, while some attempts
// fail and retry, and across a snapshot load halfway through.
func TestFIFOBurstKeepsOrderAndLosesNothing(t *testing.T) {
	const groups, perGroup = 7, 40
	want := map[string][]string{}
	burst := make([]kernel.Delivery, 0, groups*perGroup)
	for i := range groups * perGroup {
		group, body := "g"+strconv.Itoa(i%groups), "m"+strconv.Itoa(i)
		want[group] = append(want[group], body)
		burst = append(burst, kernel.Delivery{Request: toFIFO(group, body), Order: uint64(i + 1)})
	}
	// Hand each stretch of the burst over last first, as slow hand-overs can.
	for stretch := range slices.Chunk(burst, 5*groups) {
		slices.Reverse(stretch)
	}

	arrived := map[string][]string{}
	// receive answers a send: every third fails and is retried, the rest
	// arrive.
	receive := func(n int, in *sqsapi.SendMessageInput) *awserr.Error {
		if n%3 == 0 {
			return throttled("")
		}
		arrived[*in.MessageGroupId] = append(arrived[*in.MessageGroupId], in.MessageBody)
		return nil
	}
	pending := 0
	run(t, func(k *kerneltest.K, o *outbox.Outbox) {
		saved := false
		stubQueues(k, func(n int, in *sqsapi.SendMessageInput) *awserr.Error {
			// Halfway through, every attempt fails until the save, which
			// then holds a retrying head and the messages behind it in
			// each group.
			if !saved && n > groups*perGroup/2 {
				return throttled("")
			}
			return receive(n, in)
		})
		cause := source(k)
		for _, d := range burst {
			d.Cause, d.Accepted = cause, k.Clock.Now().Add(time.Second)
			if err := o.Deliver(d); err != nil {
				k.Fatal(err)
			}
		}
		advance(k, 3*time.Second)
		sections, err := o.Export()
		if err != nil {
			k.Fatal(err)
		}
		pending = len(o.Resources(k.Scope))

		saved = true
		// A load resets and imports under the gate's exclusive side.
		release := k.Kernel.Gate().Exclusive()
		o.Reset(kernel.ResetScope{})
		err = o.Import(sections)
		release()
		if err != nil {
			k.Fatal(err)
		}
		o.Rearm(k.Clock.Now())
		advance(k, time.Hour)
		if left := o.Resources(k.Scope); len(left) != 0 {
			k.Errorf("%d deliveries still pending, want none", len(left))
		}
	})
	if pending == 0 || pending == len(burst) {
		t.Fatalf("%d of %d deliveries pending at the save, want some delivered and some not", pending, len(burst))
	}
	for group, bodies := range want {
		if !slices.Equal(arrived[group], bodies) {
			t.Errorf("group %s received %v, want %v", group, arrived[group], bodies)
		}
	}
	if len(arrived) != groups {
		t.Errorf("%d groups received messages, want %d", len(arrived), groups)
	}
}

// largestBurst is the most deliveries one BenchmarkBurst iteration makes.
const largestBurst = 4_000

// bench is an outbox on a running kernel with a frozen clock and an SQS
// that accepts every message and signals arrived. A synctest bubble takes
// no benchmark, so newBench builds what kerneltest.Run builds.
type bench struct {
	*testing.B

	now     clock.Instant
	o       *outbox.Outbox
	arrived chan struct{}
}

func newBench(b *testing.B) *bench {
	b.Helper()
	timers := kernel.NewTimers()
	clk, err := clock.New(clock.Options{Mode: clock.Frozen{}, Timers: timers.Scheduler()})
	if err != nil {
		b.Fatal(err)
	}
	j, err := journal.New(journal.Options{Clock: clk})
	if err != nil {
		b.Fatal(err)
	}
	reg, err := registry.New(sqsapi.Service())
	if err != nil {
		b.Fatal(err)
	}
	seed := uint64(1)
	src := ids.NewSeeded(seed)
	faults := fault.New(&seed, src, kernel.NewCatalogue(reg))
	// Room for a whole burst, so no delivery waits for the benchmark.
	x := &bench{B: b, now: clk.Now(), o: outbox.New(), arrived: make(chan struct{}, largestBurst)}
	k, err := kernel.New(kernel.Options{
		Registry: reg, Clock: clk, Timers: timers, IDs: src, Journal: j, Faults: faults,
		Access: &access.Recorder{}, Identity: identity.New(src, aws.DefaultAccount()), Deliver: x.o,
	})
	if err != nil {
		b.Fatal(err)
	}
	if err := x.o.Bind(k, outbox.Options{Faults: faults}); err != nil {
		b.Fatal(err)
	}
	id := "m"
	kernel.Bind(k.Binder(sqsapi.OpSendMessage.Descriptor().Service), sqsapi.OpSendMessage,
		func(context.Context, *kernel.Call, *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
			x.arrived <- struct{}{}
			return &sqsapi.SendMessageOutput{MessageId: &id}, nil
		}, registry.Full{})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- k.Run(ctx) }()
	b.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			b.Error(err)
		}
	})
	return x
}

// enqueue makes n deliveries pending, due at.
func (b *bench) enqueue(n int, req func(i int) delivery.Request, at clock.Instant) {
	b.Helper()
	for i := range n {
		if _, err := b.o.Enqueue(req(i), ref.Cause{}, at); err != nil {
			b.Fatal(err)
		}
	}
}

// deliver enqueues n deliveries due now and waits until all arrived. It
// does not settle the kernel: Settle reads every armed timer each time it
// wakes, which would count the backlog in.
func (b *bench) deliver(n int, req func(i int) delivery.Request) {
	b.Helper()
	b.enqueue(n, req, b.now)
	for range n {
		<-b.arrived
	}
}

// BenchmarkFIFODelivery measures one delivery into a FIFO group while a
// backlog of other deliveries is pending in the scope.
func BenchmarkFIFODelivery(b *testing.B) {
	for _, tt := range backlogs {
		for _, n := range []int{0, 1_000, 4_000, 16_000} {
			b.Run(fmt.Sprintf("%s/backlog=%d", tt.name, n), func(b *testing.B) {
				x := newBench(b)
				x.enqueue(n, tt.req, x.now.Add(24*time.Hour))
				b.ReportAllocs()
				for b.Loop() {
					x.deliver(1, func(int) delivery.Request { return toFIFO("g", "m") })
				}
			})
		}
	}
}

// BenchmarkBurst measures a burst of deliveries from the first enqueue to
// the last arrival, per delivery, into a standard queue, one FIFO group and
// a FIFO group per message.
func BenchmarkBurst(b *testing.B) {
	for _, tt := range []struct {
		name string
		req  func(i int) delivery.Request
	}{
		{"standard", func(int) delivery.Request { return toQueue("orders", delivery.SNSManaged{}) }},
		{"one-group", func(i int) delivery.Request { return toFIFO("g", strconv.Itoa(i)) }},
		{"group-per-message", func(i int) delivery.Request { return toFIFO(strconv.Itoa(i), strconv.Itoa(i)) }},
	} {
		for _, n := range []int{500, 1_000, 2_000, largestBurst} {
			b.Run(fmt.Sprintf("%s/n=%d", tt.name, n), func(b *testing.B) {
				x := newBench(b)
				b.ReportAllocs()
				for b.Loop() {
					x.deliver(n, tt.req)
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(n), "ns/delivery")
			})
		}
	}
}
