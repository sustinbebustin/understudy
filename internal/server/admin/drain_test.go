package admin_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/blob"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	serveradmin "github.com/sustinbebustin/understudy/internal/server/admin"
	"github.com/sustinbebustin/understudy/internal/snapshot"
	"github.com/sustinbebustin/understudy/internal/store"
)

// bracket records the order in which a reset or load drains, replaces the
// state, lifts the drain's hold and rearms. It is the drained service, the
// poller rearmer and the one service with state.
type bracket struct {
	lateService
	clock     *clock.Clock
	scheduler *clock.Scheduler
	steps     []string
	// sections is what Export answers.
	sections []store.Section
	// importErr is what Import answers.
	importErr error
	// blobsErr is what importing an archive's embedded blobs answers.
	blobsErr error
	// blobs is the store bracketHandler builds.
	blobs *blob.Store
	// liftedAt is emulator time when the hold was last lifted.
	liftedAt clock.Instant
}

func (b *bracket) Drain(context.Context, kernel.ResetScope) error {
	b.steps = append(b.steps, "drain")
	return nil
}

// RearmPollers lifts the hold. It arms a timer, as the pollers' first steps
// are, which a later Clear would drop.
func (b *bracket) RearmPollers() {
	b.steps = append(b.steps, "lift")
	b.liftedAt = b.clock.Now()
	b.scheduler.Arm(clock.TimerKey{Kind: "test.poll", ID: "m"}, b.liftedAt.Add(time.Hour))
}

func (b *bracket) Reset(kernel.ResetScope) { b.steps = append(b.steps, "reset") }
func (b *bracket) ResetAll()               { b.Reset(kernel.ResetScope{}) }
func (b *bracket) Export() ([]store.Section, error) {
	return b.sections, nil
}

func (b *bracket) Import([]store.Section) error {
	b.steps = append(b.steps, "import")
	return b.importErr
}
func (b *bracket) Rearm(clock.Instant) { b.steps = append(b.steps, "rearm") }

// A service's Rearm starts work at once, such as a wake of a queue an event
// source mapping polls, which a drain's hold still in place would refuse.
// So a reset and a load lift the hold, once, when the state, the clock and
// the scheduler are the new state's and before any service rearms.
func TestTheDrainsHoldEndsBeforeServicesRearm(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(k *kerneltest.K, h http.Handler, archive []byte) *httptest.ResponseRecorder
		want []string
		// restarts is set when the clock returns to how serve started it.
		restarts bool
	}{
		{
			name: "load",
			send: func(k *kerneltest.K, h http.Handler, archive []byte) *httptest.ResponseRecorder {
				return load(k, h, bytes.NewReader(archive))
			},
			want: []string{"drain", "reset", "import", "lift", "rearm"},
		},
		{
			name: "reset",
			send: func(k *kerneltest.K, h http.Handler, _ []byte) *httptest.ResponseRecorder {
				return reset(k, h, `{"services":["late"]}`)
			},
			want: []string{"drain", "reset", "lift", "rearm"},
		},
		{
			name: "reset with the clock",
			send: func(k *kerneltest.K, h http.Handler, _ []byte) *httptest.ResponseRecorder {
				return reset(k, h, `{"clock":true}`)
			},
			want:     []string{"drain", "reset", "lift", "rearm"},
			restarts: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kerneltest.Run(t, func(k *kerneltest.K) {
				now := k.Clock.Now()
				start := now.Add(-time.Hour)
				b := &bracket{clock: k.Clock, scheduler: k.Kernel.Timers().Scheduler()}
				h := bracketHandler(k, b, start)
				saved := serve(k, h, http.MethodPost, admin.Prefix+"/snapshots")
				if saved.Code != http.StatusOK {
					k.Fatalf("save = %d %s", saved.Code, saved.Body)
				}
				if rec := tc.send(k, h, saved.Body.Bytes()); rec.Code != http.StatusOK {
					k.Fatalf("%s = %d %s", tc.name, rec.Code, rec.Body)
				}
				if !slices.Equal(b.steps, tc.want) {
					k.Errorf("steps = %q, want %q", b.steps, tc.want)
				}
				if n := b.scheduler.Len(); n != 1 {
					k.Errorf("%d timers armed after the %s, want the one the pollers armed when the hold ended", n, tc.name)
				}
				want := now
				if tc.restarts {
					want = start
				}
				if b.liftedAt != want {
					k.Errorf("the hold ended at %s, want the clock already at %s", b.liftedAt, want)
				}
			})
		})
	}
}

// A load that fails part way has no whole state whose work must run: the
// handler rearms what the load left, then lifts the hold, once, before it
// answers, so a caller's next invocation starts.
func TestAFailedLoadLiftsTheDrainsHold(t *testing.T) {
	kerneltest.Run(t, func(k *kerneltest.K) {
		b := &bracket{clock: k.Clock, scheduler: k.Kernel.Timers().Scheduler(), importErr: errors.New("the section does not decode")}
		h := bracketHandler(k, b, k.Clock.Now())
		saved := serve(k, h, http.MethodPost, admin.Prefix+"/snapshots")
		if saved.Code != http.StatusOK {
			k.Fatalf("save = %d %s", saved.Code, saved.Body)
		}
		rec := load(k, h, bytes.NewReader(saved.Body.Bytes()))
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "partially loaded") {
			k.Fatalf("load = %d %s, want 500 saying the state is partially loaded", rec.Code, rec.Body)
		}
		if want := []string{"drain", "reset", "import", "rearm", "lift"}; !slices.Equal(b.steps, want) {
			k.Errorf("steps = %q, want %q", b.steps, want)
		}
	})
}

// A load that fails before it replaces anything, here while it copies the
// archive's blobs in, leaves the state whole and says so. Its work must
// run, so the hold ends before the services rearm, as after a load that
// succeeded: a Step Functions task a Rearm starts is not refused.
func TestALoadThatReplacesNothingLiftsTheHoldBeforeTheRearm(t *testing.T) {
	kerneltest.Run(t, func(k *kerneltest.K) {
		b := &bracket{clock: k.Clock, scheduler: k.Kernel.Timers().Scheduler()}
		h := bracketHandler(k, b, k.Clock.Now())
		pinned, _, err := b.blobs.Put(k.Context(), strings.NewReader("code"), 4)
		if err != nil {
			k.Fatal(err)
		}
		b.sections = []store.Section{{Path: "us-east-1.json", Version: 1, Data: []byte("{}"), Blobs: []string{pinned.String()}}}
		archive := save(k, h, false)
		b.blobsErr = errors.New("no space left on device")
		rec := load(k, h, bytes.NewReader(archive))
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "before it replaced any state, which is unchanged") {
			k.Fatalf("load = %d %s, want 500 saying the state is unchanged", rec.Code, rec.Body)
		}
		if want := []string{"drain", "lift", "rearm"}; !slices.Equal(b.steps, want) {
			k.Errorf("steps = %q, want %q", b.steps, want)
		}
	})
}

// bracketBlobs is the blob store of a bracket's Coordinator, whose Import
// fails once the bracket says so.
type bracketBlobs struct {
	*blob.Store
	b *bracket
}

func (s bracketBlobs) Import(ctx context.Context, src fs.FS) (func() error, error) {
	if s.b.blobsErr != nil {
		return nil, s.b.blobsErr
	}
	return s.Store.Import(ctx, src)
}

// bracketHandler is the admin handler over b, whose clock a reset returns
// to start.
func bracketHandler(k *kerneltest.K, b *bracket, start clock.Instant) *serveradmin.Handler {
	k.Helper()
	blobs, err := blob.NewMemory(k.TempDir(), 0)
	if err != nil {
		k.Fatal(err)
	}
	k.Cleanup(func() {
		if err := blobs.Close(); err != nil {
			k.Error(err)
		}
	})
	coord, err := snapshot.NewCoordinator(snapshot.Config{
		Gate: k.Kernel.Gate(), Blobs: bracketBlobs{blobs, b}, Runtime: fixedRuntime{now: k.Clock.Now()}, Effects: k.Kernel, Writer: "test",
		Services: []snapshot.Stateful{b},
	})
	if err != nil {
		k.Fatal(err)
	}
	b.blobs = blobs
	return handlerWith(k, func(o *serveradmin.Options) {
		o.Snapshots, o.Services, o.Drainer, o.Pollers = coord, []serveradmin.Service{b}, b, b
		o.ClockStart = func() (clock.Instant, clock.Mode) { return start, clock.Frozen{} }
	})
}
