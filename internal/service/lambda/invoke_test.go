package lambda_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/blob"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/fault"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/lambda"
	"github.com/sustinbebustin/understudy/internal/service/lambda/codestore"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool/pooltest"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
)

// dockerEndpoint is the endpoint the harness says Docker is at.
const dockerEndpoint = "unix:///var/run/docker.sock"

// execHarness is a kernel with the Lambda control plane, its Execution
// over a pool of fake containers, a stub IAM that holds the execution
// roles, and stub CloudWatch Logs handlers that keep what function logs
// deliver.
type execHarness struct {
	*harness
	x        *lambda.Execution
	launcher *pooltest.FakeLauncher
	runtime  *pooltest.FakeRuntime
	images   *fakeImages
	code     *codestore.Store
	blobs    *blob.Store
	output   *fakeOutput
	roles    *iamRoles
	logs     *logSink
}

// execConfig is what the harness builds the Execution from: the control
// plane's options, whose Images the harness sets, the options of its pool
// of fake containers, nil when Docker is down, and the ExecutionOptions,
// whose Pool the harness sets from them.
type execConfig struct {
	svc  lambda.Options
	pool *pool.Options
	exec lambda.ExecutionOptions
	// bindLogs binds CloudWatch Logs; the harness's logSink by default.
	bindLogs func(k *kerneltest.K)
}

// execOptions adjusts the harness's execConfig.
type execOptions func(*execConfig)

// noDocker builds the Execution without a pool, as when Docker is down.
func noDocker(c *execConfig) { c.pool, c.exec.Images, c.exec.Code = nil, nil, nil }

// globalCap bounds the pool's environments to n.
func globalCap(n int) execOptions { return func(c *execConfig) { c.pool.GlobalCap = n } }

// clockTransitions makes versions Pending and updates InProgress until the
// emulator clock passes the settle delay.
func clockTransitions(c *execConfig) { c.svc.StateTransitions = lambda.TransitionsClock }

func runExec(t *testing.T, handler pooltest.Handler, fn func(h *execHarness), opts ...execOptions) {
	t.Helper()
	runExecOn(t, handler, nil, fn, opts...)
}

// runExecOn is runExec on a kernel with kopts.
func runExecOn(t *testing.T, handler pooltest.Handler, kopts []kerneltest.Option, fn func(h *execHarness), opts ...execOptions) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		withExec(k, handler, nil, fn, opts...)
	}, append([]kerneltest.Option{kerneltest.Services(lambdaapi.Service(), iamapi.Service(), logsapi.Service())}, kopts...)...)
}

// linkTo forwards the kernel's Linker to the Execution, which is built
// after the kernel, as the server has to.
type linkTo struct {
	mu sync.Mutex
	x  *lambda.Execution
}

func (l *linkTo) Link(p identity.Principal, remote netip.AddrPort) kernel.Link {
	l.mu.Lock()
	x := l.x
	l.mu.Unlock()
	if x == nil {
		return kernel.Unlinked{}
	}
	return x.Link(p, remote)
}

func (l *linkTo) set(x *lambda.Execution) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.x = x
}

// runLinkedExec is runExec on a kernel whose Linker is the Execution, as
// the server wires it, in a synctest bubble with a frozen clock.
func runLinkedExec(t *testing.T, handler pooltest.Handler, fn func(h *execHarness)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		timers := kernel.NewTimers()
		clk, err := clock.New(clock.Options{Mode: clock.Frozen{}, Timers: timers.Scheduler()})
		if err != nil {
			t.Fatal(err)
		}
		j, err := journal.New(journal.Options{Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		reg, err := registry.New(lambdaapi.Service(), iamapi.Service(), logsapi.Service())
		if err != nil {
			t.Fatal(err)
		}
		src := ids.NewSeeded(1)
		idStore := identity.New(src, aws.DefaultAccount())
		link := &linkTo{}
		kern, err := kernel.New(kernel.Options{Registry: reg, Clock: clk, Timers: timers, IDs: src, Journal: j, Identity: idStore, Linker: link, Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		k := &kerneltest.K{
			T: t, Kernel: kern, Clock: clk, Journal: j, Identity: idStore,
			Scope:    aws.Scope{Partition: aws.PartitionAWS(), Account: aws.DefaultAccount(), Region: aws.DefaultRegion()},
			Endpoint: kernel.Endpoint{Scheme: "http", Host: "localhost:4566"},
		}
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan error, 1)
		go func() { stopped <- kern.Run(ctx) }()
		defer func() {
			cancel()
			if err := <-stopped; err != nil {
				t.Errorf("kernel.Run = %v", err)
			}
			if err := kern.BindErr(); err != nil {
				t.Errorf("bind mistakes: %v", err)
			}
		}()
		withExec(k, handler, link, fn)
	})
}

// withExec builds the Lambda control plane and its Execution over a pool
// of fake containers in k, runs fn and closes them. A non-nil link is
// pointed at the Execution.
func withExec(k *kerneltest.K, handler pooltest.Handler, link *linkTo, fn func(h *execHarness), opts ...execOptions) {
	blobs, err := blob.NewMemory("", 0)
	if err != nil {
		k.Fatal(err)
	}
	code, err := codestore.Open(k.TempDir())
	if err != nil {
		k.Fatal(err)
	}
	deps := k.Deps(lambdaapi.Service())
	deps.Blob = blobs
	h := &execHarness{
		launcher: pooltest.NewFakeLauncher(),
		runtime:  pooltest.NewFakeRuntime(handler),
		images:   &fakeImages{},
		code:     code,
		blobs:    blobs,
		output:   newFakeOutput(),
		roles:    newIAMRoles(),
		logs:     &logSink{},
	}
	cfg := execConfig{
		svc:  lambda.Options{Images: h.images},
		pool: &pool.Options{Launcher: printingLauncher{FakeLauncher: h.launcher, output: h.output}, Runtime: h.runtime, Clock: k.Clock},
		exec: lambda.ExecutionOptions{Docker: dockerEndpoint, Images: h.images, Code: code, Logs: h.output},

		bindLogs: func(k *kerneltest.K) { h.logs.stub(k.Kernel) },
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	svc := lambda.New(deps, cfg.svc)
	h.harness = &harness{K: k, svc: svc}
	runCtx, stopRun := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	if cfg.pool == nil {
		ran <- nil
	} else {
		p, err := pool.New(*cfg.pool)
		if err != nil {
			k.Fatal(err)
		}
		go func() { ran <- p.Run(runCtx) }()
		cfg.exec.Pool = p
	}
	h.x, err = lambda.NewExecution(svc, deps, cfg.exec)
	if err != nil {
		k.Fatal(err)
	}
	if link != nil {
		link.set(h.x)
	}
	h.roles.stub(k.Kernel)
	cfg.bindLogs(k)
	defer func() {
		if err := h.x.Close(context.Background()); err != nil {
			k.Errorf("Close: %v", err)
		}
		stopRun()
		if err := <-ran; err != nil {
			k.Errorf("pool Run: %v", err)
		}
		if err := code.Close(); err != nil {
			k.Error(err)
		}
		if err := blobs.Close(); err != nil {
			k.Error(err)
		}
	}()
	fn(h)
}

// invoke runs Invoke as a client request and fails the test on an error.
func (h *execHarness) invoke(in *lambdaapi.InvokeInput) *lambdaapi.InvokeOutput {
	h.Helper()
	return call(h.harness, lambdaapi.OpInvoke, in)
}

func (h *execHarness) invokeFails(in *lambdaapi.InvokeInput) *awserr.Error {
	h.Helper()
	return fail(h.harness, lambdaapi.OpInvoke, in)
}

// drainAll drains every scope and then rearms the pollers, which ends the
// drain's hold on invocations: the admin API's reset of everything, with
// no state to replace in between.
func (h *execHarness) drainAll() {
	h.Helper()
	if err := h.x.Drain(h.Context(), kernel.ResetScope{}); err != nil {
		h.Fatal(err)
	}
	h.x.RearmPollers()
}

// faultInternal applies action to the calls of op Lambda makes itself, as
// often as trigger says.
func (h *execHarness) faultInternal(op ref.OperationID, action fault.Action, trigger fault.Trigger) {
	h.Helper()
	if _, err := h.Faults.Add(fault.Rule{
		Match:   fault.Match{Operations: []ref.OperationID{op}, Origin: fault.InternalOnly},
		Phase:   fault.Request,
		Action:  action,
		Trigger: trigger,
	}); err != nil {
		h.Fatal(err)
	}
}

// invocations returns the journal's Invocation events, oldest first.
func (h *execHarness) invocations() []journal.Event {
	h.Helper()
	return h.Journal.Query(journal.Filter{Kind: journal.KindInvocation, Limit: 1000}).Events
}

// started returns the specs the fake launcher started containers with.
func (h *execHarness) started() []launcher.Spec {
	started := h.launcher.Started()
	specs := make([]launcher.Spec, len(started))
	for i := range started {
		specs[i] = started[i].Spec
	}
	return specs
}

// fakeImages makes every image present at once, for whatever architecture
// is asked for, by a repository digest derived from its reference, and
// counts the requests. The images in
// built are local builds instead, present by tag and by image ID only: as
// with the launcher (ARCHITECTURE.md 14.3), repository@<image ID> is not
// present, so asking for it pulls, which fails, and is counted.
type fakeImages struct {
	mu    sync.Mutex
	built map[string]string // tag -> image ID
	refs  []string
	pulls []string
	// during, when set, runs inside every request, before it answers.
	during func()
}

func (f *fakeImages) EnsureImage(_ context.Context, image string, arch launcher.Architecture, _ launcher.Acceptance, _ func(docker.Progress)) (launcher.Image, error) {
	f.mu.Lock()
	during := f.during
	f.mu.Unlock()
	if during != nil {
		during()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs = append(f.refs, image)
	for tag, id := range f.built {
		switch image {
		case tag, id:
			return launcher.Image{Ref: image, Digest: id, Kind: launcher.ImageID, Architecture: arch}, nil
		case launcher.Repository(tag) + "@" + id:
			f.pulls = append(f.pulls, image)
			return launcher.Image{}, &launcher.PullError{Ref: image, Platform: arch.Platform(), Err: errors.New("manifest unknown")}
		}
	}
	sum := sha256.Sum256([]byte(image))
	return launcher.Image{Ref: image, Digest: "sha256:" + hex.EncodeToString(sum[:]), Kind: launcher.RepositoryDigest, Architecture: arch}, nil
}

func (f *fakeImages) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.refs)
}

func (f *fakeImages) pulled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pulls)
}

// setDuring makes fn run inside every later request.
func (f *fakeImages) setDuring(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.during = fn
}

// build makes tag a local build with image ID id.
func (f *fakeImages) build(tag, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.built == nil {
		f.built = map[string]string{}
	}
	f.built[tag] = id
}

// fakeOutput is a LogSource whose containers print what Print sends: a
// handler prints, as function code would, to every container followed.
type fakeOutput struct {
	mu    sync.Mutex
	lines map[string]chan launcher.Line
	// unclaimed is what was printed while no container was followed yet:
	// the launcher follows a container's output from its start, so a
	// follower that subscribes late still reads it.
	unclaimed []launcher.Line
	// lagging holds what containers print in held until they end, as a
	// loaded Docker daemon delivers output late.
	lagging bool
	held    map[string][]launcher.Line
}

func newFakeOutput() *fakeOutput { return &fakeOutput{lines: map[string]chan launcher.Line{}} }

func (f *fakeOutput) Follow(ctx context.Context, containerID string) (lambda.Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan launcher.Line, max(64, len(f.unclaimed)))
	for _, line := range f.unclaimed {
		ch <- line
	}
	f.unclaimed = nil
	f.lines[containerID] = ch
	go func() {
		<-ctx.Done()
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.lines[containerID] == ch {
			delete(f.lines, containerID)
			close(ch)
		}
	}()
	return followed(ch), nil
}

// followed is a container's output that ends cleanly.
type followed <-chan launcher.Line

func (o followed) Lines() <-chan launcher.Line { return o }
func (followed) Err() error                    { return nil }

// End stops every followed container's output, as their containers
// stopping does.
func (f *fakeOutput) End() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, ch := range f.lines {
		delete(f.lines, id)
		close(ch)
	}
}

// EndOf stops one container's output, as killing it does: what it printed
// arrives first, however late.
func (f *fakeOutput) EndOf(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ch, ok := f.lines[id]; ok {
		for _, line := range f.held[id] {
			ch <- line
		}
		delete(f.held, id)
		delete(f.lines, id)
		close(ch)
	}
}

// Lag delivers what containers print from now on only once they end.
func (f *fakeOutput) Lag() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lagging, f.held = true, map[string][]launcher.Line{}
}

// Print writes text as a line of output of every followed container.
func (f *fakeOutput) Print(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.lines) == 0 {
		f.unclaimed = append(f.unclaimed, launcher.Line{Stream: docker.Stdout, Text: text})
	}
	for id := range f.lines {
		f.printLocked(id, text)
	}
}

// PrintTo writes text as a line of output of one container.
func (f *fakeOutput) PrintTo(id, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.printLocked(id, text)
}

func (f *fakeOutput) printLocked(id, text string) {
	line := launcher.Line{Stream: docker.Stdout, Text: text}
	switch ch, ok := f.lines[id]; {
	case !ok:
	case f.lagging:
		f.held[id] = append(f.held[id], line)
	default:
		ch <- line
	}
}

// printingLauncher is a FakeLauncher whose containers' output ends when it
// kills or removes them.
type printingLauncher struct {
	*pooltest.FakeLauncher
	output *fakeOutput
}

func (l printingLauncher) Kill(ctx context.Context, id string) error {
	err := l.FakeLauncher.Kill(ctx, id)
	if err == nil {
		l.output.EndOf(id)
	}
	return err
}

func (l printingLauncher) Remove(ctx context.Context, id string) error {
	err := l.FakeLauncher.Remove(ctx, id)
	if err == nil {
		l.output.EndOf(id)
	}
	return err
}

// logSink stubs the CloudWatch Logs operations function logs use and keeps
// what they received, with the principal of each call. Its stubs bind into
// k; a mistake shows in k.BindErr.
type logSink struct {
	mu      sync.Mutex
	groups  []string
	streams []string
	events  []logsapi.InputLogEvent
	callers []string
}

func (s *logSink) stub(k *kernel.Kernel) {
	b := k.Binder(logsapi.Service())
	kernel.Bind(b, logsapi.OpCreateLogGroup, func(_ context.Context, c *kernel.Call, in *logsapi.CreateLogGroupInput) (*logsapi.CreateLogGroupOutput, *awserr.Error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.groups = append(s.groups, in.LogGroupName)
		s.callers = append(s.callers, identity.Render(c.Principal()))
		return &logsapi.CreateLogGroupOutput{}, nil
	}, registry.Full{})
	kernel.Bind(b, logsapi.OpCreateLogStream, func(_ context.Context, c *kernel.Call, in *logsapi.CreateLogStreamInput) (*logsapi.CreateLogStreamOutput, *awserr.Error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.streams = append(s.streams, in.LogGroupName+" "+in.LogStreamName)
		s.callers = append(s.callers, identity.Render(c.Principal()))
		return &logsapi.CreateLogStreamOutput{}, nil
	}, registry.Full{})
	kernel.Bind(b, logsapi.OpPutLogEventsInternal, func(_ context.Context, c *kernel.Call, in *logsapi.PutLogEventsInternalInput) (*logsapi.PutLogEventsInternalOutput, *awserr.Error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.events = append(s.events, in.LogEvents...)
		s.callers = append(s.callers, identity.Render(c.Principal()))
		return &logsapi.PutLogEventsInternalOutput{}, nil
	}, registry.Full{})
}

// messages returns the messages delivered so far, in order.
func (s *logSink) messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.events))
	for i, e := range s.events {
		out[i] = e.Message
	}
	return out
}

// invocationOf is an Invocation event's detail.
func invocationOf(tb testing.TB, e journal.Event) journal.Invocation {
	tb.Helper()
	inv, ok := e.Detail.(journal.Invocation)
	if !ok {
		tb.Fatalf("event %d is %T, want an Invocation", e.ID, e.Detail)
	}
	return inv
}

func isMinted(r identity.Resolution) bool {
	_, ok := r.(identity.Minted)
	return ok
}

// invokeInput is a RequestResponse Invoke of name with payload.
func invokeInput(name, payload string) *lambdaapi.InvokeInput {
	return &lambdaapi.InvokeInput{FunctionName: name, Payload: []byte(payload)}
}

// script is a fake runtime whose behavior the event's action picks: fail,
// timeout, exit, block (until release or the invocation's end), or echo.
// during, when set, runs inside every invocation, as function code would.
type script struct {
	mu      sync.Mutex
	calls   []runtimeapi.Invocation
	release chan struct{}
	during  func(inv runtimeapi.Invocation)
}

func newScript() *script { return &script{} }

// released is the channel blocked invocations wait on. It is made on first
// use, inside the test's bubble, so waiting on it is durably blocking.
func (s *script) released() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.release == nil {
		s.release = make(chan struct{})
	}
	return s.release
}

// unblock releases every blocked invocation, now and later.
func (s *script) unblock() { close(s.released()) }

func (s *script) handle(ctx context.Context, inv runtimeapi.Invocation) (runtimeapi.Outcome, error) {
	s.mu.Lock()
	s.calls = append(s.calls, inv)
	during := s.during
	s.mu.Unlock()
	if during != nil {
		during(inv)
	}
	var event struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(inv.Payload, &event); err != nil {
		return nil, err
	}
	switch event.Action {
	case "fail":
		return runtimeapi.FunctionError{Type: "Runtime.Unknown", Payload: []byte(`{"errorMessage":"boom","errorType":"Error"}`)}, nil
	case "timeout":
		return runtimeapi.Timeout{After: inv.Timeout}, nil
	case "exit":
		return runtimeapi.ExitError{Code: 1}, nil
	case "block":
		select {
		case <-s.released():
		case <-ctx.Done():
		}
	}
	return runtimeapi.Success{Payload: inv.Payload}, nil
}

// setDuring makes fn run inside every later invocation.
func (s *script) setDuring(fn func(inv runtimeapi.Invocation)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.during = fn
}

// invoked returns the invocations the runtime received, in order.
func (s *script) invoked() []runtimeapi.Invocation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func TestInvokeRequestResponseRunsTheFunctionAndReturnsItsPayload(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		out := h.invoke(invokeInput("fn", `{"n":1}`))
		if out.StatusCode != http.StatusOK || string(out.Payload) != `{"n":1}` || out.FunctionError != nil {
			t.Fatalf("Invoke = %d %s (function error %v), want 200 echoing the payload", out.StatusCode, out.Payload, out.FunctionError)
		}
		if out.ExecutedVersion == nil || *out.ExecutedVersion != "$LATEST" {
			t.Errorf("ExecutedVersion = %v, want $LATEST", out.ExecutedVersion)
		}
		specs := h.started()
		if len(specs) != 1 {
			t.Fatalf("containers started = %d, want 1", len(specs))
		}
		spec := specs[0]
		img, _ := launcher.ImageForRuntime("provided.al2023")
		code, ok := spec.Code.(launcher.ZipCode)
		if spec.Image != img.Ref() || !ok || code.Handler != "bootstrap" || spec.MemoryMB != 128 || spec.LogGroup != "/aws/lambda/fn" {
			t.Errorf("spec = %+v, want the pinned provided.al2023 image, the bootstrap handler, 128 MB and /aws/lambda/fn", spec)
		}
		if p, res := h.Identity.Resolve(string(spec.Credentials.AccessKeyID)); identity.Render(p) != "arn:aws:sts::000000000000:assumed-role/lambda-role/fn" {
			t.Errorf("the environment's credentials resolve to %s (%T), want a session of the execution role", identity.Render(p), res)
		}
	})
}

func TestInvokeReusesAWarmEnvironment(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		h.invoke(invokeInput("fn", `{}`))
		if n := len(h.started()); n != 1 {
			t.Fatalf("containers started = %d, want 1 warm environment for both invocations", n)
		}
		events := h.invocations()
		if len(events) != 2 {
			t.Fatalf("journal Invocation events = %d, want 2", len(events))
		}
		first, firstOK := events[0].Detail.(journal.Invocation)
		second, secondOK := events[1].Detail.(journal.Invocation)
		if !firstOK || !secondOK || !first.Cold || second.Cold || first.Env != second.Env || first.Env == "" {
			t.Errorf("invocations = %+v, %+v; want a cold then a warm one in the same environment", first, second)
		}
		if first.Function.String() != "arn:aws:lambda:us-east-1:000000000000:function:fn" || first.Version != "$LATEST" || first.Outcome != (journal.InvocationOK{}) {
			t.Errorf("invocation = %+v, want fn $LATEST OK", first)
		}
	})
}

func TestFunctionErrorIsA200WithXAmzFunctionErrorUnhandled(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		out := h.invoke(invokeInput("fn", `{"action":"fail"}`))
		if out.StatusCode != http.StatusOK || out.FunctionError == nil || *out.FunctionError != "Unhandled" || string(out.Payload) != `{"errorMessage":"boom","errorType":"Error"}` {
			t.Fatalf("Invoke = %d %v %s, want 200 with FunctionError Unhandled and the error payload", out.StatusCode, out.FunctionError, out.Payload)
		}
		h.invoke(invokeInput("fn", `{}`))
		if n := len(h.started()); n != 1 {
			t.Errorf("containers started = %d; a function error keeps the environment warm", n)
		}
	})
}

func TestTimeoutAnswersSandboxTimedoutAndTheNextInvokeIsCold(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		out := h.invoke(invokeInput("fn", `{"action":"timeout"}`))
		calls := s.invoked()
		want := `{"errorType":"Sandbox.Timedout","errorMessage":"RequestId: ` + string(calls[0].RequestID) + ` Error: Task timed out after 3.00 seconds"}`
		if out.FunctionError == nil || string(out.Payload) != want {
			t.Fatalf("Invoke = %v %s, want Unhandled %s", out.FunctionError, out.Payload, want)
		}
		if calls[0].Timeout != 3*time.Second {
			t.Errorf("the runtime got timeout %s, want the function's 3 s", calls[0].Timeout)
		}
		h.invoke(invokeInput("fn", `{}`))
		if n, live := len(h.started()), len(h.launcher.Live()); n != 2 || live != 1 {
			t.Errorf("started %d containers with %d live, want the timed-out one removed and a cold start", n, live)
		}
	})
}

func TestDryRunAnswers204WithoutRunningTheFunction(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		out := h.invoke(&lambdaapi.InvokeInput{FunctionName: "fn", InvocationType: new(lambdaapi.InvocationTypeDryRun)})
		if out.StatusCode != http.StatusNoContent || out.Payload != nil || out.ExecutedVersion != nil {
			t.Errorf("DryRun = %d %q %v, want 204 with no body and no executed version", out.StatusCode, out.Payload, out.ExecutedVersion)
		}
		if n := len(h.started()); n != 0 {
			t.Errorf("DryRun started %d containers", n)
		}
		err := h.invokeFails(&lambdaapi.InvokeInput{FunctionName: "nope", InvocationType: new(lambdaapi.InvocationTypeDryRun)})
		errorIs(t, err, "ResourceNotFoundException", "Function not found: arn:aws:lambda:us-east-1:000000000000:function:nope:$LATEST")
	})
}

func TestInvokeRefusesBadRequestsBeforeRunning(t *testing.T) {
	const noLatestPublished = "The function arn:aws:lambda:us-east-1:000000000000:function:fn has no $LATEST.PUBLISHED version: only Lambda Managed Instances functions publish one, and understudy does not implement them. Invoke $LATEST, a version number or an alias."
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		call(h.harness, lambdaapi.OpPublishVersion, &lambdaapi.PublishVersionInput{FunctionName: "fn"})
		// 6,291,457 bytes: one over the request limit, under the response's.
		big := `"` + strings.Repeat("x", 6_291_455) + `"`
		async := `"` + strings.Repeat("x", 1_048_576) + `"`
		for _, tc := range []struct {
			name    string
			in      *lambdaapi.InvokeInput
			shape   string
			message string
		}{
			// Invoke names the $LATEST ARN (test_invoke_exceptions).
			{"missing function", invokeInput("nope", `{}`), "ResourceNotFoundException", "Function not found: arn:aws:lambda:us-east-1:000000000000:function:nope:$LATEST"},
			{"missing version", &lambdaapi.InvokeInput{FunctionName: "fn", Qualifier: new("7")}, "ResourceNotFoundException", "Function not found: arn:aws:lambda:us-east-1:000000000000:function:fn:7"},
			// Only Lambda Managed Instances functions have $LATEST.PUBLISHED.
			{"$LATEST.PUBLISHED qualifier", &lambdaapi.InvokeInput{FunctionName: "fn", Qualifier: new("$LATEST.PUBLISHED")}, "NoPublishedVersionException", noLatestPublished},
			{"$LATEST.PUBLISHED in the name", invokeInput("fn:$LATEST.PUBLISHED", `{}`), "NoPublishedVersionException", noLatestPublished},
			{"$LATEST.PUBLISHED of a missing function", invokeInput("nope:$LATEST.PUBLISHED", `{}`), "ResourceNotFoundException", "Function not found: arn:aws:lambda:us-east-1:000000000000:function:nope"},
			// The synchronous text is unrecorded (lambda-api.md 8.2).
			{"sync payload over 6 MB", invokeInput("fn", big), "RequestEntityTooLargeException", "Request must be smaller than 6291456 bytes for the InvokeFunction operation"},
			// The Event text names the payload's size
			// (testdata/parity/lambda/R13/04-event-over-1mb.json).
			{"async payload over 1 MB", &lambdaapi.InvokeInput{FunctionName: "fn", InvocationType: new(lambdaapi.InvocationTypeEvent), Payload: []byte(async)}, "RequestEntityTooLargeException", "1048578 byte payload is too large for the Event invocation type (limit 1048576 bytes)"},
			{"payload not JSON", invokeInput("fn", `{nope`), "InvalidRequestContentException", "Could not parse request body into json: Could not parse payload into json: invalid character 'n' looking for beginning of object key string"},
			// Latin-1 text inside a JSON string, which Go's parser alone
			// would accept (test_lambda_invoke_payload_encoding_error).
			{"payload not UTF-8", invokeInput("fn", "{\"name\":\"caf\xe9\"}"), "InvalidRequestContentException", "Could not parse request body into json: Could not parse payload into json: invalid UTF-8 byte 0xe9 at offset 12"},
			{"client context not base64", &lambdaapi.InvokeInput{FunctionName: "fn", ClientContext: new("%%%")}, "InvalidRequestContentException", "X-Amz-Client-Context is not valid base64; send the base64 encoding of a JSON object of at most 3583 bytes."},
		} {
			if err := h.invokeFails(tc.in); err.ID.Shape.Name() != tc.shape || err.Message != tc.message {
				t.Errorf("%s: %s %q, want %s %q", tc.name, err.ID.Shape.Name(), err.Message, tc.shape, tc.message)
			}
		}
		if n := len(h.started()); n != 0 {
			t.Errorf("refused invocations started %d containers", n)
		}
	})
}

func TestEmptyPayloadReachesTheFunctionAsAnEmptyObject(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		if out := h.invoke(&lambdaapi.InvokeInput{FunctionName: "fn"}); string(out.Payload) != "{}" {
			t.Errorf("payload = %q, want {}", out.Payload)
		}
	})
}

func TestReservedConcurrencyThrottlesBeforeAnyContainerWork(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		call(h.harness, lambdaapi.OpPutFunctionConcurrency, &lambdaapi.PutFunctionConcurrencyInput{FunctionName: "fn", ReservedConcurrentExecutions: 0})
		err := h.invokeFails(invokeInput("fn", `{}`))
		errorIs(t, err, "TooManyRequestsException", "Rate Exceeded.")
		if !slices.Contains(err.Fields, awserr.Field{Name: "Reason", Value: "ReservedFunctionConcurrentInvocationLimitExceeded"}) {
			t.Errorf("fields = %v, want Reason ReservedFunctionConcurrentInvocationLimitExceeded", err.Fields)
		}
		if n := len(h.started()); n != 0 {
			t.Errorf("a throttled invocation started %d containers", n)
		}
		if events := h.invocations(); len(events) != 1 || invocationOf(t, events[0]).Outcome != (journal.Throttled{}) {
			t.Errorf("journal = %+v, want one Throttled invocation", events)
		}

		// With one reserved, a second invocation while the first runs is
		// throttled; once the first ends, the next one runs.
		call(h.harness, lambdaapi.OpPutFunctionConcurrency, &lambdaapi.PutFunctionConcurrencyInput{FunctionName: "fn", ReservedConcurrentExecutions: 1})
		done := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
		synctest.Wait()
		errorIs(t, h.invokeFails(invokeInput("fn", `{}`)), "TooManyRequestsException", "Rate Exceeded.")
		s.unblock()
		h.wait(done)
		h.invoke(invokeInput("fn", `{}`))
	})
}

// The account's unreserved concurrency, what the reservations leave of its
// 1,000, throttles before any container work with
// ConcurrentInvocationLimitExceeded; so does the pool's global cap.
func TestAccountConcurrencyThrottlesWithConcurrentInvocationLimitExceeded(t *testing.T) {
	accountLimit := func(t *testing.T, err *awserr.Error) {
		t.Helper()
		errorIs(t, err, "TooManyRequestsException", "Rate Exceeded.")
		if !slices.Contains(err.Fields, awserr.Field{Name: "Reason", Value: "ConcurrentInvocationLimitExceeded"}) {
			t.Errorf("fields = %v, want Reason ConcurrentInvocationLimitExceeded", err.Fields)
		}
	}
	t.Run("unreserved concurrency", func(t *testing.T) {
		s := newScript()
		runExec(t, s.handle, func(h *execHarness) {
			h.createFunction("reserved")
			h.createFunction("fn")
			call(h.harness, lambdaapi.OpPutFunctionConcurrency, &lambdaapi.PutFunctionConcurrencyInput{FunctionName: "reserved", ReservedConcurrentExecutions: 900})
			running := make([]<-chan *awserr.Error, 100)
			for i := range running {
				running[i] = h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
			}
			synctest.Wait()
			before := len(h.started())
			accountLimit(t, h.invokeFails(invokeInput("fn", `{}`)))
			if n := len(h.started()) - before; n != 0 {
				t.Errorf("a throttled invocation started %d containers", n)
			}
			s.unblock()
			for _, done := range running {
				h.wait(done)
			}
			h.invoke(invokeInput("fn", `{}`))
		}, globalCap(200))
	})
	t.Run("pool global cap", func(t *testing.T) {
		s := newScript()
		runExec(t, s.handle, func(h *execHarness) {
			h.createFunction("fn")
			h.createFunction("other")
			done := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
			synctest.Wait()
			accountLimit(t, h.invokeFails(invokeInput("other", `{}`)))
			if n := len(h.started()); n != 1 {
				t.Errorf("containers started = %d, want only the running one", n)
			}
			s.unblock()
			h.wait(done)
			throttled := 0
			for _, e := range h.invocations() {
				if invocationOf(t, e).Outcome == (journal.Throttled{}) {
					throttled++
				}
			}
			if throttled != 1 {
				t.Errorf("journal holds %d Throttled invocations, want the pool cap's one", throttled)
			}
		}, globalCap(1))
	})
}

// A function deleted and created again under its name starts cold with the
// new function's role, though its generations start over and its code is
// the same: nothing of the old function's environment is reused.
func TestARecreatedFunctionStartsColdWithItsNewRole(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		call(h.harness, lambdaapi.OpDeleteFunction, &lambdaapi.DeleteFunctionInput{FunctionName: "fn"})
		in := zipFunction(t, "fn")
		in.Role = "arn:aws:iam::000000000000:role/other-role"
		call(h.harness, lambdaapi.OpCreateFunction, in)
		h.invoke(invokeInput("fn", `{}`))
		specs := h.started()
		if len(specs) != 2 {
			t.Fatalf("containers started = %d, want a second one for the recreated function", len(specs))
		}
		if inv := h.invocations(); len(inv) != 2 || !invocationOf(t, inv[1]).Cold {
			t.Errorf("invocations = %+v, want the recreated function's first one cold", inv)
		}
		if p, res := h.Identity.Resolve(string(specs[1].Credentials.AccessKeyID)); identity.Render(p) != "arn:aws:sts::000000000000:assumed-role/other-role/fn" {
			t.Errorf("the recreated function's credentials resolve to %s (%T), want a session of other-role", identity.Render(p), res)
		}
	})
}

// A synchronous invocation runs to its end after its caller goes away, as
// on AWS: the client's cancellation does not reach the function.
func TestASyncInvocationOutlivesItsCaller(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		ctx, cancel := context.WithCancel(h.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = h.Invoke(ctx, lambdaapi.OpInvoke, invokeInput("fn", `{"action":"block"}`))
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if inv := h.invocations(); len(inv) != 0 {
			t.Errorf("invocations ended when the caller went away: %+v", inv)
		}
		s.unblock()
		<-done
		if inv := h.invocations(); len(inv) != 1 || invocationOf(t, inv[0]).Outcome != (journal.InvocationOK{}) {
			t.Errorf("invocations = %+v, want one that ran to its end", inv)
		}
	})
}

// Drain returns only once the invocations of the scope running when it was
// called have ended, so none writes into the state a reset installs.
func TestDrainWaitsForRunningInvocations(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		running := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
		synctest.Wait()
		drained := make(chan error, 1)
		go func() { drained <- h.x.Drain(h.Context(), kernel.ResetScope{}) }()
		synctest.Wait()
		select {
		case err := <-drained:
			t.Fatalf("Drain returned (%v) while an invocation of its scope ran", err)
		default:
		}
		s.unblock()
		h.wait(running)
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
	})
}

// After Drain returns, and until RearmPollers follows the reset or load,
// no invocation of the drained scope starts, so none can write into the
// state being installed; it is refused, not journaled as a throttle.
func TestDrainHoldsNewInvocationsUntilThePollersAreRearmed(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		if err := h.x.Drain(h.Context(), kernel.ResetScope{}); err != nil {
			t.Fatal(err)
		}
		errorIs(t, h.invokeFails(invokeInput("fn", `{}`)), "ServiceException",
			"Lambda starts no invocation in account 000000000000, region us-east-1 while a reset or snapshot load replaces its state; the function did not run. Retry once the reset or load has answered.")
		if n, inv := len(h.started()), h.invocations(); n != 0 || len(inv) != 0 {
			t.Errorf("a held invocation started %d containers and journaled %d invocations, want none", n, len(inv))
		}
		h.x.RearmPollers()
		h.invoke(invokeInput("fn", `{}`))
		if n := len(h.started()); n != 1 {
			t.Errorf("containers started after the rearm = %d, want 1", n)
		}
	})
}

// A drain of one account holds only that account's invocations.
func TestDrainHoldsOnlyItsScope(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		other, err := aws.ParseAccountID("111111111111")
		if err != nil {
			t.Fatal(err)
		}
		if err := h.x.Drain(h.Context(), kernel.ResetScope{Accounts: []aws.AccountID{other}}); err != nil {
			t.Fatal(err)
		}
		h.invoke(invokeInput("fn", `{}`))
	})
}

// A drain of one account leaves the environments of the others warm.
func TestDrainEndsOnlyTheEnvironmentsOfItsScope(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		other, err := aws.ParseAccountID("111111111111")
		if err != nil {
			t.Fatal(err)
		}
		if err := h.x.Drain(h.Context(), kernel.ResetScope{Accounts: []aws.AccountID{other}}); err != nil {
			t.Fatal(err)
		}
		h.x.RearmPollers()
		h.invoke(invokeInput("fn", `{}`))
		if n, live := len(h.started()), h.launcher.Live(); n != 1 || len(live) != 1 {
			t.Errorf("%d containers started and %d run after another account's drain, want the one environment kept warm", n, len(live))
		}
	})
}

// invokeInBackground runs Invoke as a client request on another goroutine;
// wait reports its error on the test's.
func (h *execHarness) invokeInBackground(in *lambdaapi.InvokeInput) <-chan *awserr.Error {
	done := make(chan *awserr.Error, 1)
	go func() {
		_, err := h.Invoke(h.Context(), lambdaapi.OpInvoke, in)
		done <- err
	}()
	return done
}

func (h *execHarness) wait(done <-chan *awserr.Error) {
	h.Helper()
	if err := <-done; err != nil {
		h.Fatalf("background Invoke: %s %s", err.ID.Shape.Name(), err.Message)
	}
}

// Without Docker, Invoke answers 501 NotImplemented, which no SDK retries,
// since retrying cannot help: a 500 would have every client retry first.
func TestWithoutDockerInvokeAnswersNotImplementedNamingDocker(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		err := h.invokeFails(invokeInput("fn", `{}`))
		if err.ID.Shape.Name() != "NotImplemented" || err.ID.Status != http.StatusNotImplemented ||
			!strings.Contains(err.Message, dockerEndpoint) || !strings.Contains(err.Message, "understudy doctor") {
			t.Fatalf("Invoke without Docker = %s %d %q, want NotImplemented naming %s and understudy doctor", err.ID.Shape.Name(), err.ID.Status, err.Message, dockerEndpoint)
		}
		if out := h.invoke(&lambdaapi.InvokeInput{FunctionName: "fn", InvocationType: new(lambdaapi.InvocationTypeDryRun)}); out.StatusCode != http.StatusNoContent {
			t.Errorf("DryRun without Docker = %d, want 204", out.StatusCode)
		}
		call(h.harness, lambdaapi.OpGetFunction, &lambdaapi.GetFunctionInput{FunctionName: "fn"})
	}, noDocker)
}

// A call made with an environment's minted credentials while it runs an
// invocation is that invocation's child in the journal: the kernel's
// Linker maps the key to the Invoke call, which is also the Invocation
// event's parent. A call between invocations roots its own trace.
func TestCallsWithTheEnvironmentsKeyLinkToTheInvocation(t *testing.T) {
	s := newScript()
	runLinkedExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		// inFunction calls GetFunction as function code would: with the
		// key of the environment the invocation runs in.
		inFunction := func() *awserr.Error {
			p, _ := h.Identity.Resolve(string(h.started()[0].Credentials.AccessKeyID))
			c := h.Kernel.NewCall(kernel.ExternalCall{
				RequestID: h.Kernel.IDs().RequestID(),
				Operation: lambdaapi.OpGetFunction.Descriptor().ID,
				Scope:     h.Scope,
				Principal: p,
				Origin:    ref.External{Protocol: ref.RESTJSON1, Listener: ref.ListenerMain},
				Admitted:  h.Clock.Now(),
				Endpoint:  h.Endpoint,
			})
			_, err := kerneltest.Dispatch[lambdaapi.GetFunctionInput, lambdaapi.GetFunctionOutput](h.Context(), h.K, c, &lambdaapi.GetFunctionInput{FunctionName: "fn"})
			return err
		}
		during := make(chan *awserr.Error, 1)
		s.setDuring(func(runtimeapi.Invocation) { during <- inFunction() })
		h.invoke(invokeInput("fn", `{}`))
		s.setDuring(nil)
		for _, err := range []*awserr.Error{<-during, inFunction()} {
			if err != nil {
				t.Fatalf("GetFunction with the environment's key: %s %s", err.ID.Shape.Name(), err.Message)
			}
		}
		invoke := h.Journal.Query(journal.Filter{Kind: journal.KindAPICall, Operation: lambdaapi.OpInvoke.Descriptor().ID}).Events
		gets := h.Journal.Query(journal.Filter{Kind: journal.KindAPICall, Operation: lambdaapi.OpGetFunction.Descriptor().ID}).Events
		if len(invoke) != 1 || len(gets) != 2 {
			t.Fatalf("journal holds %d Invoke and %d GetFunction calls, want 1 and 2", len(invoke), len(gets))
		}
		if got := gets[0].Cause; got.Parent != invoke[0].ID || got.Trace != invoke[0].Cause.Trace {
			t.Errorf("the call during the invocation has cause %+v, want the Invoke call's event %d in its trace %d", got, invoke[0].ID, invoke[0].Cause.Trace)
		}
		if inv := h.invocations(); len(inv) != 1 || inv[0].Cause.Parent != invoke[0].ID {
			t.Errorf("Invocation event = %+v, want it caused by the Invoke call", inv)
		}
		if got := gets[1].Cause; got.Parent != 0 {
			t.Errorf("the call between invocations has cause %+v, want none: it roots its own trace", got)
		}
		if got := h.x.Link(identity.Root{Account: h.Scope.Account}, netip.AddrPort{}); got != (kernel.Unlinked{}) {
			t.Errorf("Link of a principal that is no environment's = %#v, want Unlinked", got)
		}
	})
}

// A call from an execution environment's container that carries
// credentials no environment minted, as when a function's configuration
// sets AWS_ACCESS_KEY_ID=test, journals one unminted-credentials Advisory
// naming the function, during an invocation and between invocations, and
// otherwise proceeds unlinked, rooting its own trace (ARCHITECTURE.md 10).
// Minted credentials from the same address link to the invocation with no
// advisory, and unminted ones from an address no environment holds journal
// nothing.
func TestCallsFromAFunctionContainerWithUnmintedCredentialsJournalAnAdvisory(t *testing.T) {
	s := newScript()
	runLinkedExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		get := func(key string, from netip.Addr) *awserr.Error {
			p, _ := h.Identity.Resolve(key)
			c := h.Kernel.NewCall(kernel.ExternalCall{
				RequestID: h.Kernel.IDs().RequestID(),
				Operation: lambdaapi.OpGetFunction.Descriptor().ID,
				Scope:     h.Scope,
				Principal: p,
				Origin:    ref.External{Protocol: ref.RESTJSON1, Listener: ref.ListenerContainer, RemoteAddr: netip.AddrPortFrom(from, 41000)},
				Admitted:  h.Clock.Now(),
				Endpoint:  h.Endpoint,
			})
			_, err := kerneltest.Dispatch[lambdaapi.GetFunctionInput, lambdaapi.GetFunctionOutput](h.Context(), h.K, c, &lambdaapi.GetFunctionInput{FunctionName: "fn"})
			return err
		}
		var container netip.Addr
		during := make(chan []*awserr.Error, 1)
		s.setDuring(func(runtimeapi.Invocation) {
			started := h.launcher.Started()[0]
			container = started.Container.Addr
			minted := get(string(started.Spec.Credentials.AccessKeyID), container)
			during <- []*awserr.Error{minted, get("test", container)}
		})
		h.invoke(invokeInput("fn", `{}`))
		s.setDuring(nil)
		errs := <-during
		if !container.IsValid() {
			t.Fatal("the fake launcher gave the environment's container no address")
		}
		errs = append(errs, get("test", container), get("test", netip.MustParseAddr("172.17.99.99")))
		for i, err := range errs {
			if err != nil {
				t.Fatalf("GetFunction %d: %s %s; an advisory must not change the call", i, err.ID.Shape.Name(), err.Message)
			}
		}
		invoke := h.Journal.Query(journal.Filter{Kind: journal.KindAPICall, Operation: lambdaapi.OpInvoke.Descriptor().ID}).Events
		gets := h.Journal.Query(journal.Filter{Kind: journal.KindAPICall, Operation: lambdaapi.OpGetFunction.Descriptor().ID}).Events
		if len(invoke) != 1 || len(gets) != 4 {
			t.Fatalf("journal holds %d Invoke and %d GetFunction calls, want 1 and 4", len(invoke), len(gets))
		}
		if got := gets[0].Cause.Parent; got != invoke[0].ID {
			t.Errorf("the minted call's parent = %d, want the Invoke call's event %d", got, invoke[0].ID)
		}
		for _, g := range gets[1:] {
			if g.Cause.Parent != 0 {
				t.Errorf("an unminted call has cause %+v, want none: it roots its own trace", g.Cause)
			}
		}
		advisories := h.Journal.Query(journal.Filter{Kind: journal.KindAdvisory, Limit: 100}).Events
		if len(advisories) != 2 {
			t.Fatalf("journal holds %d advisories, want 2, one for each unminted call from the container: %+v", len(advisories), advisories)
		}
		function := "arn:aws:lambda:" + h.Scope.Region.String() + ":" + h.Scope.Account.String() + ":function:fn"
		for i, adv := range advisories {
			a, ok := adv.Detail.(journal.Advisory)
			if !ok || a.Kind != journal.AdvisoryUnmintedCredentials || a.Resource.String() != function || !strings.Contains(a.Text, "AWS_ACCESS_KEY_ID") {
				t.Errorf("advisory %d = %+v, want unminted-credentials naming %s and AWS_ACCESS_KEY_ID", i, adv.Detail, function)
			}
			if want := gets[i+1].ID; adv.Cause.Parent != want {
				t.Errorf("advisory %d is caused by event %d, want the unminted call's event %d", i, adv.Cause.Parent, want)
			}
			if adv.Scope != h.Scope {
				t.Errorf("advisory %d scope = %+v, want the function's %+v", i, adv.Scope, h.Scope)
			}
		}
		// A removed container's address goes back to the daemon, which may
		// hand it to a container that is no function's.
		h.drainAll()
		if err := get("test", container); err != nil {
			t.Fatalf("GetFunction after the drain: %s %s", err.ID.Shape.Name(), err.Message)
		}
		if n := len(h.Journal.Query(journal.Filter{Kind: journal.KindAdvisory, Limit: 100}).Events); n != 2 {
			t.Errorf("journal holds %d advisories after a call from a removed container's address, want still 2", n)
		}
	})
}

func TestDrainRemovesTheEnvironmentsOfTheResetScope(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		key := string(h.started()[0].Credentials.AccessKeyID)
		if err := h.x.Drain(h.Context(), kernel.ResetScope{}); err != nil {
			t.Fatal(err)
		}
		if live := h.launcher.Live(); len(live) != 0 {
			t.Errorf("containers live after Drain = %v, want none", live)
		}
		if _, res := h.Identity.Resolve(key); isMinted(res) {
			t.Errorf("the drained environment's key resolves as %T, want it revoked", res)
		}
		h.x.RearmPollers()
		h.invoke(invokeInput("fn", `{}`))
		if n := len(h.started()); n != 2 {
			t.Errorf("containers started = %d, want a cold start after the drain", n)
		}
	})
}

func TestPullImagesPullsThePinnedRuntimeImages(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		img, _ := launcher.ImageForRuntime("python3.13")
		got, err := h.x.PullImages(h.Context(), []string{"python3.13"})
		if err != nil || !slices.Equal(got, []string{img.Ref()}) || !slices.Equal(h.images.requested(), got) {
			t.Fatalf("PullImages = %v, %v (requested %v), want %s", got, err, h.images.requested(), img.Ref())
		}
		if _, err := h.x.PullImages(h.Context(), []string{"cobol1"}); err == nil || !strings.Contains(err.Error(), "python3.13") {
			t.Errorf("PullImages of an unpinned runtime = %v, want an error listing the pinned ones", err)
		}
		all, err := h.x.PullImages(h.Context(), nil)
		if err != nil || len(all) != len(launcher.RuntimeImages()) {
			t.Errorf("PullImages() = %v, %v, want every pinned runtime", all, err)
		}
	})
}

// A reset after a code update keeps warm reuse: the execution generation
// keeps rising, so the pool, which remembers the highest it saw, does not
// drain the new environments as an older generation's.
func TestWarmReuseSurvivesADrainAfterACodeUpdate(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		call(h.harness, lambdaapi.OpUpdateFunctionCode, &lambdaapi.UpdateFunctionCodeInput{FunctionName: "fn", ZipFile: zipOf(t, "#!/bin/sh\necho v2\n")})
		h.invoke(invokeInput("fn", `{}`))
		h.drainAll()
		before := len(h.started())
		for range 3 {
			h.invoke(invokeInput("fn", `{}`))
		}
		if n := len(h.started()) - before; n != 1 {
			t.Errorf("three invocations after the drain started %d containers, want 1 kept warm", n)
		}
		if inv := h.invocations(); invocationOf(t, inv[len(inv)-1]).Cold {
			t.Error("the last invocation after the drain was cold")
		}
	})
}

// An image function runs the image its deployment recorded, pinned by
// digest, and a warm invocation asks Docker for nothing.
func TestImageFunctionsRunTheDeployedDigest(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		call(h.harness, lambdaapi.OpCreateFunction, imageFunction("img", "local/fn:latest"))
		h.settle()
		h.invoke(invokeInput("img", `{}`))
		h.invoke(invokeInput("img", `{}`))
		sum := sha256.Sum256([]byte("local/fn:latest"))
		pinned := "local/fn@sha256:" + hex.EncodeToString(sum[:])
		specs := h.started()
		if len(specs) != 1 || specs[0].Image != pinned {
			t.Fatalf("started %+v, want one environment of %s", specs, pinned)
		}
		if n := countOf(h.images.requested(), pinned); n != 1 {
			t.Errorf("%s was asked of Docker %d times over two invocations, want once", pinned, n)
		}
	})
}

// localBuildID is the image ID of an image built locally, which has no
// repository digest.
const localBuildID = "sha256:4c1b2f0e8d7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c"

// An image function whose image is a local build was recorded by its image
// ID, and invoke runs that ID: it never asks Docker for
// repository@<image ID>, which a local build lacks and which would send a
// pull to the registry (ARCHITECTURE.md 14.3).
func TestImageFunctionsBuiltLocallyRunTheirImageID(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.images.build("local/fn:latest", localBuildID)
		call(h.harness, lambdaapi.OpCreateFunction, imageFunction("img", "local/fn:latest"))
		h.settle()
		h.invoke(invokeInput("img", `{}`))
		if specs := h.started(); len(specs) != 1 || specs[0].Image != localBuildID {
			t.Fatalf("started %+v, want one environment of %s", specs, localBuildID)
		}
		if n := countOf(h.images.requested(), "local/fn@"+localBuildID); n != 0 {
			t.Errorf("local/fn@%s was asked of Docker %d times, want never", localBuildID, n)
		}
		if pulls := h.images.pulled(); len(pulls) != 0 {
			t.Errorf("pulled %v, want no pull", pulls)
		}
	})
}

// An image code loaded from a version 6 snapshot, which recorded no digest
// kind, still invokes: repository@digest first, then the digest as an
// image ID, which a local build answers.
func TestImageFunctionsFromAVersion6SnapshotTryBothReferences(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.images.build("local/fn:latest", localBuildID)
		call(h.harness, lambdaapi.OpCreateFunction, imageFunction("img", "local/fn:latest"))
		h.settle()
		sections, err := h.svc.Export()
		if err != nil {
			t.Fatal(err)
		}
		for i := range sections {
			sections[i].Version = 6
			sections[i].Data = []byte(strings.ReplaceAll(string(sections[i].Data), `,"digestKind":"image-id"`, ""))
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(sections); err != nil {
			t.Fatal(err)
		}
		h.invoke(invokeInput("img", `{}`))
		if specs := h.started(); len(specs) != 1 || specs[0].Image != localBuildID {
			t.Fatalf("started %+v, want one environment of %s", specs, localBuildID)
		}
		byDigest := "local/fn@" + localBuildID
		if got := h.images.requested(); countOf(got, byDigest) != 1 || countOf(got, localBuildID) != 1 {
			t.Errorf("asked Docker for %v, want %s once, then %s once", got, byDigest, localBuildID)
		}
	})
}

// A version 7 section, saved with digest kinds but before a stream mapping
// recorded that it disabled itself, loads with its kinds, so a local
// build still runs by its image ID alone.
func TestImageFunctionsFromAVersion7SnapshotKeepTheirDigestKind(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.images.build("local/fn:latest", localBuildID)
		call(h.harness, lambdaapi.OpCreateFunction, imageFunction("img", "local/fn:latest"))
		h.settle()
		sections, err := h.svc.Export()
		if err != nil {
			t.Fatal(err)
		}
		for i := range sections {
			sections[i].Version = 7
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(sections); err != nil {
			t.Fatalf("Import(a version 7 section) = %v, want it loaded", err)
		}
		h.invoke(invokeInput("img", `{}`))
		if specs := h.started(); len(specs) != 1 || specs[0].Image != localBuildID {
			t.Fatalf("started %+v, want one environment of %s", specs, localBuildID)
		}
		if n := countOf(h.images.requested(), "local/fn@"+localBuildID); n != 0 {
			t.Errorf("local/fn@%s was asked of Docker %d times, want never", localBuildID, n)
		}
	})
}

func countOf(refs []string, want string) int {
	n := 0
	for _, r := range refs {
		if r == want {
			n++
		}
	}
	return n
}

// LoggingConfig reaches the runtime interface client as environment
// variables, under the function's own.
func TestLoggingConfigReachesTheFunctionsEnvironment(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		in := zipFunction(t, "fn")
		in.LoggingConfig = &lambdaapi.LoggingConfig{LogFormat: new(lambdaapi.LogFormatJson), ApplicationLogLevel: new(lambdaapi.ApplicationLogLevelDebug)}
		in.Environment = &lambdaapi.Environment{Variables: map[string]string{"STAGE": "test"}}
		call(h.harness, lambdaapi.OpCreateFunction, in)
		h.invoke(invokeInput("fn", `{}`))
		env := h.started()[0].Environment
		if env["AWS_LAMBDA_LOG_FORMAT"] != "JSON" || env["AWS_LAMBDA_LOG_LEVEL"] != "DEBUG" || env["STAGE"] != "test" {
			t.Errorf("environment = %v, want AWS_LAMBDA_LOG_FORMAT JSON, AWS_LAMBDA_LOG_LEVEL DEBUG and STAGE", env)
		}
	})
}

// Code updates give the packages no environment runs any more back to the
// code store: two updates leave one extracted tree.
func TestCodeUpdatesReleaseTheExtractedTreesNoLongerRun(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		shas := make([]string, 0, 3)
		shas = append(shas, *h.createFunction("fn").CodeSha256)
		h.invoke(invokeInput("fn", `{}`))
		for _, body := range []string{"v2", "v3"} {
			out := call(h.harness, lambdaapi.OpUpdateFunctionCode, &lambdaapi.UpdateFunctionCodeInput{FunctionName: "fn", ZipFile: zipOf(t, "#!/bin/sh\necho "+body+"\n")})
			shas = append(shas, *out.CodeSha256)
			h.invoke(invokeInput("fn", `{}`))
		}
		synctest.Wait()
		for i, sha := range shas {
			raw, err := base64.StdEncoding.DecodeString(sha)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.code.Dir(codestore.Digest(raw))
			if extracted, want := err == nil, i == len(shas)-1; extracted != want {
				t.Errorf("package %d (%s) extracted = %v, want %v", i, sha, extracted, want)
			}
		}
	})
}

// Close ends the invocations still running, synchronous and asynchronous,
// and returns only once their containers are removed, so none outlives
// shutdown. The asynchronous one stays queued: it never reached its end,
// so it is no failure of the function.
func TestCloseEndsRunningInvocationsAndRemovesTheirContainers(t *testing.T) {
	// Every invocation runs until its context ends, which the runtime API
	// then reports as an error, as a real environment's does.
	untilEnded := func(ctx context.Context, _ runtimeapi.Invocation) (runtimeapi.Outcome, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	runExec(t, untilEnded, func(h *execHarness) {
		h.createFunction("fn")
		syncDone := h.invokeInBackground(invokeInput("fn", `{}`))
		h.invoke(fnEvent(`{}`))
		synctest.Wait()
		if n := len(h.launcher.Live()); n != 2 {
			t.Fatalf("%d containers run, want 2: one per blocked invocation", n)
		}
		if err := h.x.Close(h.Context()); err != nil {
			t.Fatal(err)
		}
		if live := h.launcher.Live(); len(live) != 0 {
			t.Errorf("containers %v outlive Close", live)
		}
		if err := <-syncDone; err == nil || err.ID.Shape.Name() != "ServiceException" {
			t.Errorf("the synchronous Invoke = %v, want ServiceException: Close ended it", err)
		}
		h.settle()
		if res := h.x.AsyncQueue().Resources(h.Scope); len(res) != 1 {
			t.Errorf("queued after Close = %+v, want the asynchronous event still queued", res)
		}
		errorIs(t, h.invokeFails(invokeInput("fn", `{}`)), "ServiceException",
			"Lambda is shutting down and starts no execution environments; retry once understudy is running again.")
	})
}

// Under TransitionsClock an update stays InProgress until the clock passes
// the settle delay, and invocations meanwhile run the previous
// configuration and code in the warm environment, as AWS keeps serving
// them until an update completes (functions-states).
func TestInvocationsRunThePreviousVersionWhileAnUpdateIsInProgress(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		in := zipFunction(t, "fn")
		in.Environment = &lambdaapi.Environment{Variables: map[string]string{"MODE": "v1"}}
		call(h.harness, lambdaapi.OpCreateFunction, in)
		h.advance(10 * time.Millisecond)
		h.invoke(invokeInput("fn", `{}`))

		updated := call(h.harness, lambdaapi.OpUpdateFunctionConfiguration, &lambdaapi.UpdateFunctionConfigurationInput{
			FunctionName: "fn", Environment: &lambdaapi.Environment{Variables: map[string]string{"MODE": "v2"}},
		})
		if *updated.LastUpdateStatus != lambdaapi.LastUpdateStatusInProgress || updated.Environment.Variables["MODE"] != "v2" {
			t.Fatalf("update = %s with MODE %s, want InProgress reporting v2", *updated.LastUpdateStatus, updated.Environment.Variables["MODE"])
		}
		h.invoke(invokeInput("fn", `{}`))
		if started := h.started(); len(started) != 1 {
			t.Fatalf("%d containers started while the update is in progress, want the warm v1 one reused", len(started))
		}
		h.advance(10 * time.Millisecond)
		h.invoke(invokeInput("fn", `{}`))
		started := h.started()
		if len(started) != 2 || started[1].Environment["MODE"] != "v2" {
			t.Fatalf("after the update completed: %d containers, want a second one with MODE v2", len(started))
		}

		call(h.harness, lambdaapi.OpUpdateFunctionCode, &lambdaapi.UpdateFunctionCodeInput{FunctionName: "fn", ZipFile: zipOf(t, "#!/bin/sh\necho v3\n")})
		h.invoke(invokeInput("fn", `{}`))
		if n := len(h.started()); n != 2 {
			t.Fatalf("%d containers started while the code update is in progress, want the warm one reused", n)
		}
		h.advance(10 * time.Millisecond)
		h.invoke(invokeInput("fn", `{}`))
		if n := len(h.started()); n != 3 {
			t.Errorf("%d containers after the code update completed, want a third running the new code", n)
		}
	}, clockTransitions)
}
