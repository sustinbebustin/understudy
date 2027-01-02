package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/blob"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/delivery"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/outbox"
	serveradmin "github.com/sustinbebustin/understudy/internal/server/admin"
	"github.com/sustinbebustin/understudy/internal/snapshot"
	"github.com/sustinbebustin/understudy/internal/store"
)

// heldSink hands a write's deliveries to the outbox as the kernel does, but
// holds the second one until resume is closed: the instant between two
// hand-overs of one committed write, for as long as a test needs it. One
// write at a time delivers to it.
type heldSink struct {
	box    *outbox.Outbox
	resume chan struct{}
	handed int
}

func (s *heldSink) Deliver(d kernel.Delivery) error {
	s.handed++
	if s.handed == 2 {
		<-s.resume
	}
	return s.box.Deliver(d)
}

// inbox is the state the deliveries reach: the message bodies each scope's
// queues received, in cells a reset and a load replace.
type inbox struct {
	lateService
	cells *store.Partitioned[aws.Scope, []string]
}

func (s *inbox) Reset(rs kernel.ResetScope) {
	s.cells.Reset(func(scope aws.Scope) bool { return !rs.Covers(scope) })
}

// wholeService is a service as the Coordinator loads it, which resets every
// scope.
type wholeService struct{ serveradmin.Service }

func (w wholeService) ResetAll() { w.Reset(kernel.ResetScope{}) }

func stringCells(k *kerneltest.K) *store.Partitioned[aws.Scope, []string] {
	return store.NewPartitioned(k.Kernel.Gate(), store.Codec{Marshal: json.Marshal, Unmarshal: json.Unmarshal}, func(aws.Scope) []string { return nil })
}

// handover is an admin handler over an outbox and the state its deliveries
// reach, in a kernel whose sink holds the second hand-over of a write.
type handover struct {
	*kerneltest.K
	sink  *heldSink
	inbox *inbox
	api   *serveradmin.Handler
	logs  *bytes.Buffer
	// empty is an archive of the state before any write.
	empty []byte
	// written is closed once the write publish makes has handed over its
	// last delivery.
	written chan struct{}
}

func runHandover(t *testing.T, fn func(h *handover)) {
	t.Helper()
	sink := &heldSink{box: outbox.New()}
	kerneltest.Run(t, func(k *kerneltest.K) {
		// Made in the bubble, where a goroutine waiting on it counts as idle.
		sink.resume = make(chan struct{})
		if err := sink.box.Bind(k.Kernel, outbox.Options{Faults: k.Faults}); err != nil {
			k.Fatal(err)
		}
		h := &handover{K: k, sink: sink, inbox: &inbox{cells: stringCells(k)}, logs: &bytes.Buffer{}, written: make(chan struct{})}
		k.Stub(sqsapi.OpSendMessage, func(_ context.Context, c *kernel.Call, in *sqsapi.SendMessageInput) (*sqsapi.SendMessageOutput, *awserr.Error) {
			return kernel.Write(c, h.inbox.cells, c.Scope(), func(got *[]string, _ clock.Instant, _ *kernel.Tx) (*sqsapi.SendMessageOutput, *awserr.Error) {
				*got = append(*got, in.MessageBody)
				return &sqsapi.SendMessageOutput{MessageId: new("m")}, nil
			})
		})
		blobs, err := blob.NewMemory(k.TempDir(), 0)
		if err != nil {
			k.Fatal(err)
		}
		k.Cleanup(func() {
			if err := blobs.Close(); err != nil {
				k.Error(err)
			}
		})
		services := []serveradmin.Service{sink.box, h.inbox}
		stateful := make([]snapshot.Stateful, len(services))
		for i, s := range services {
			stateful[i] = wholeService{s}
		}
		coord, err := snapshot.NewCoordinator(snapshot.Config{
			Gate: k.Kernel.Gate(), Blobs: blobs, Runtime: fixedRuntime{now: k.Clock.Now()}, Effects: k.Kernel, Writer: "test", Services: stateful,
		})
		if err != nil {
			k.Fatal(err)
		}
		h.api = handlerWith(k, func(o *serveradmin.Options) {
			o.Snapshots, o.Blobs, o.Services = coord, blobs, services
			o.Log = slog.New(slog.NewTextHandler(h.logs, nil))
		})
		h.empty = save(k, h.api, false)
		fn(h)
	}, kerneltest.Services(sqsapi.Service(), snsapi.Service()), kerneltest.Deliver(sink))
}

// publish commits one write that delivers to two queues and returns once
// its first delivery is handed over and its second is held.
func (h *handover) publish() {
	h.Helper()
	source := stringCells(h.K)
	go func() {
		defer close(h.written)
		_, err := kernel.Write(h.Call(sqsapi.OpListQueues.Descriptor()), source, h.Scope, func(_ *[]string, _ clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
			for _, queue := range []string{"first", "second"} {
				tx.Deliver(delivery.Request{
					Source:    aws.ARN{Partition: "aws", Service: "sns", Region: "us-east-1", Account: "000000000000", Resource: "orders"},
					Mechanism: delivery.SNSToSQS,
					Target:    delivery.SQSQueue{ARN: aws.ARN{Partition: "aws", Service: "sqs", Region: "us-east-1", Account: "000000000000", Resource: queue}, Body: queue},
					Policy:    delivery.SNSManaged{},
				})
			}
			return struct{}{}, nil
		})
		if err != nil {
			h.Errorf("the publishing write = %v, want it committed and delivered", err.AsError())
		}
	}()
	synctest.Wait()
	if n, _ := h.Kernel.PendingEffects(); n != 2 {
		h.Fatalf("%d effects pending while the second hand-over is held, want the write's 2", n)
	}
}

// received is what the current state holds of the deliveries.
func (h *handover) received() []string {
	cell, ok := h.inbox.cells.Lookup(h.Scope)
	if !ok {
		return nil
	}
	return store.Read(cell, func(got *[]string) []string { return *got })
}

// replacements are the calls that replace the state: a reset of everything
// and a load of the archive of the empty state.
func replacements() map[string]func(ctx context.Context, h *handover) *http.Request {
	return map[string]func(context.Context, *handover) *http.Request{
		"reset": func(ctx context.Context, _ *handover) *http.Request {
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, admin.Prefix+"/reset", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			return req
		},
		"load": func(ctx context.Context, h *handover) *http.Request {
			req := httptest.NewRequestWithContext(ctx, http.MethodPut, admin.Prefix+"/snapshots", bytes.NewReader(h.empty))
			req.Header.Set("Content-Type", admin.Tar)
			return req
		},
	}
}

// A write commits under the gate and hands its deliveries over after it. A
// reset or load that arrives between two hand-overs waits for the rest, so
// every delivery of the write is in the state it replaces: none is pending
// in the new state, and none reaches it. A client that goes away during the
// wait does not cut it short.
func TestAReplacedStateKeepsTheDeliveriesOfItsWrites(t *testing.T) {
	for name, request := range replacements() {
		for _, leaves := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/client leaves %t", name, leaves), func(t *testing.T) {
				runHandover(t, func(h *handover) {
					h.publish()
					ctx, leave := context.WithCancel(h.Context())
					defer leave()
					rec := httptest.NewRecorder()
					answered := make(chan struct{})
					go func() {
						defer close(answered)
						h.api.ServeHTTP(rec, request(ctx, h))
					}()
					synctest.Wait()
					if leaves {
						leave()
						synctest.Wait()
					}
					close(h.sink.resume)
					<-answered
					<-h.written
					if rec.Code != http.StatusOK {
						h.Fatalf("%s = %d %s, want 200", name, rec.Code, rec.Body)
					}
					if p, err := h.Kernel.Settle(h.Context(), time.Minute); err != nil {
						h.Fatalf("Settle = %v, %v", p, err)
					}
					if pending := h.sink.box.Resources(h.Scope); len(pending) != 0 {
						h.Errorf("deliveries pending after the %s = %v, want none", name, pending)
					}
					if got := h.received(); len(got) != 0 {
						h.Errorf("the state after the %s received %q, want nothing from before it", name, got)
					}
					if h.logs.Len() != 0 {
						h.Errorf("the %s logged %s, want nothing", name, h.logs)
					}
				})
			})
		}
	}
}

// A hand-over that never ends does not hold a reset or load hostage: after
// snapshot.EffectsWait it goes on, and warns how many effects it left.
func TestAReplacementGoesOnWithoutAStuckHandOver(t *testing.T) {
	for name, request := range replacements() {
		t.Run(name, func(t *testing.T) {
			runHandover(t, func(h *handover) {
				h.publish()
				start := time.Now()
				rec := httptest.NewRecorder()
				h.api.ServeHTTP(rec, request(h.Context(), h))
				if rec.Code != http.StatusOK {
					h.Errorf("%s = %d %s, want 200", name, rec.Code, rec.Body)
				}
				if waited := time.Since(start); waited != snapshot.EffectsWait {
					h.Errorf("the %s answered after %s, want %s", name, waited, snapshot.EffectsWait)
				}
				if got := h.logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") || !strings.Contains(got, "pending_effects=2") {
					h.Errorf("log after the %s = %q, want one warning with pending_effects=2", name, got)
				}
				close(h.sink.resume)
				<-h.written
			})
		})
	}
}
