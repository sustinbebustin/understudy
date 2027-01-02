package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/blob"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/snapshot"
)

// reset drops the state a ResetRequest selects. The drain runs first,
// outside the gate; late data, which lives outside the cells, is dropped
// next; once the effects of committed writes have run, the cells reset
// together under the gate's exclusive side, and the blob references the
// dropped cells held are released once it is free; then the scheduler is
// cleared, the drain is lifted and every service rearms from the state it
// kept, so no timer of the dropped state survives it. The whole reset holds
// the state lock, so no snapshot save or load interleaves with it.
func (h *Handler) reset(w http.ResponseWriter, r *http.Request, _ []string) {
	var in admin.ResetRequest
	if err := readJSON(w, r, &in, true); err != nil {
		h.fail(w, r, err)
		return
	}
	fields := resetFields()
	selected, err := h.selectServices(in.Services, fields)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	scope, err := h.parseScope(in.Accounts, in.Regions, fields)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.checkLateScope(selected, scope); err != nil {
		h.fail(w, r, err)
		return
	}
	res, record, aerr := h.resetState(r.Context(), in, selected, scope)
	if record {
		// res.Clock names a mode only when the clock was restored.
		h.journalAction(r.Context(), journal.Reset{
			Services: res.Services, Accounts: in.Accounts, Regions: in.Regions, Clock: res.Clock != "", Faults: res.Faults,
		})
	}
	if aerr != nil {
		h.fail(w, r, aerr)
		return
	}
	h.ok(w, r, res)
}

// resetState runs the reset in from the drain to the late steps, returning
// the services it reset, the clock mode it returned to and the number of
// fault rules it removed. record reports whether the caller journals the
// reset: always when it succeeded, and when a step failed after state was
// dropped, since the state changed although the call answers aerr; res then
// holds what was reset. A delivery whose write committed before the cells
// reset is dropped with them, even one not yet handed to the outbox when
// the reset arrived: resetCells waits for it, up to snapshot.EffectsWait.
// The drain is lifted before the services rearm, as in loadState, and in
// any case before resetState returns, so the answer never reaches a caller
// whose next invocation the drain would still refuse.
func (h *Handler) resetState(ctx context.Context, in admin.ResetRequest, selected []ref.ServiceID, scope kernel.ResetScope) (res admin.ResetResult, record bool, aerr *admin.Error) {
	h.stateOps.Lock()
	defer h.stateOps.Unlock()
	undrain, aerr := h.drain(ctx, selected, scope)
	if aerr != nil {
		return admin.ResetResult{}, false, aerr
	}
	defer undrain()
	late, lateErr := h.resetLate(ctx, selected, scope)
	if lateErr != nil {
		return admin.ResetResult{Services: late}, len(late) > 0, lateErr
	}
	names, dropped, cellErr := h.resetCells(ctx, selected, scope)
	releaseErr := h.releaseBlobs(dropped)
	// The one closing sequence of every reset past its late data, whether or
	// not the cells or the clock failed. The timers of the dropped state go
	// first; the clock is the new state's before the pollers and the
	// services read it; and the drain's hold ends before the services rearm,
	// since a Rearm starts invocations at once (PollerRearmer).
	h.o.Kernel.Timers().Scheduler().Clear()
	var clockMode admin.ClockMode
	var clockErr *admin.Error
	if cellErr == nil && in.Clock {
		clockMode, clockErr = h.restoreClock(ctx)
	}
	undrain()
	h.rearm()
	if cellErr != nil {
		if releaseErr != nil {
			cellErr.Message += "; also, " + releaseErr.Message
		}
		reset := withMissing(names, late)
		return admin.ResetResult{Services: reset}, len(reset) > 0, cellErr
	}
	res = admin.ResetResult{Services: names, Clock: clockMode}
	// The fault rules, the access record and the Hosts seen do not depend
	// on the clock, so they are reset as asked even when restoring the
	// clock failed.
	if in.Faults {
		res.Faults = h.o.Faults.Clear()
	}
	if len(in.Services) == 0 && whole(scope) {
		h.o.Access.Reset()
		h.o.ForgetHosts()
	}
	return res, true, afterReset(names, clockErr, releaseErr)
}

// withMissing is names followed by each of more that names lacks.
func withMissing(names, more []string) []string {
	out := slices.Clone(names)
	for _, m := range more {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// afterReset reports the steps that failed once the selected state was
// reset: restoring the clock, releasing the dropped state's blobs, or
// both. nil when neither failed.
func afterReset(names []string, clockErr, releaseErr *admin.Error) *admin.Error {
	if clockErr == nil {
		return releaseErr
	}
	msg := fmt.Sprintf("the state of %v was reset, but %s; the clock was not restored and every service's timers were rebuilt", names, clockErr.Message)
	if releaseErr != nil {
		msg += "; also, " + releaseErr.Message
	}
	return &admin.Error{Code: admin.Internal, Message: msg, Hint: "set the clock with 'understudy clock set TIME' (POST " + admin.Prefix + "/clock)"}
}

// resetCells resets the cells of the selected services under the gate's
// exclusive side, which it takes once the effects of committed writes have
// run (snapshot.Quiesce): a delivery not yet handed to the outbox would
// otherwise land in the new state. The late data is gone by then, so a
// client that disconnects does not end the wait. It returns the services
// reset and the blob references the dropped state held: each service's
// references before its reset less those it still holds after, as a
// multiset, since a scoped reset keeps the references of the scopes it
// leaves. On failure it returns what it reset and collected so far, for the
// caller to release.
func (h *Handler) resetCells(ctx context.Context, selected []ref.ServiceID, scope kernel.ResetScope) (names, dropped []string, aerr *admin.Error) {
	release, pending := snapshot.Quiesce(context.WithoutCancel(ctx), h.o.Kernel.Gate(), h.o.Kernel)
	if pending > 0 {
		// Deferred before release, so it runs with the gate free.
		defer h.warnEffectsLeft(ctx, "reset", pending)
	}
	defer release()
	names = []string{}
	for _, s := range h.o.Services {
		if !slices.Contains(selected, s.Name()) {
			continue
		}
		before, err := blobRefs(s)
		if err != nil {
			return names, dropped, internal(fmt.Sprintf("exporting %s to find the blobs its state holds; %s was not reset, the services reset before it were %v", s.Name(), s.Name(), names), err)
		}
		s.Reset(scope)
		names = append(names, string(s.Name()))
		after, err := blobRefs(s)
		if err != nil {
			return names, dropped, internal(fmt.Sprintf("exporting %s after its reset to find the blobs its dropped state held; the services reset were %v, and the blobs only %s's dropped state used stay stored until the server stops", s.Name(), names, s.Name()), err)
		}
		dropped = append(dropped, lost(before, after)...)
	}
	return names, dropped, nil
}

// warnEffectsLeft logs that a reset or snapshot load, named by action, went
// on at snapshot.EffectsWait with pending effects of committed writes.
func (h *Handler) warnEffectsLeft(ctx context.Context, action string, pending int) {
	h.log.LogAttrs(ctx, slog.LevelWarn, "the state was replaced before the effects of earlier writes, such as deliveries, had run; they can reach the new state",
		slog.String("action", action), slog.Int("pending_effects", pending), slog.Duration("waited", snapshot.EffectsWait))
}

// blobRefs lists the blob references s's state holds, one entry per
// reference.
func blobRefs(s kernel.Stateful) ([]string, error) {
	sections, err := s.Export()
	if err != nil {
		return nil, err
	}
	var refs []string
	for _, sec := range sections {
		refs = append(refs, sec.Blobs...)
	}
	return refs, nil
}

// lost is the multiset difference before - after.
func lost(before, after []string) []string {
	held := map[string]int{}
	for _, h := range after {
		held[h]++
	}
	var out []string
	for _, h := range before {
		if held[h] > 0 {
			held[h]--
			continue
		}
		out = append(out, h)
	}
	return out
}

// releaseBlobs drops one reference per entry of refs, outside the gate,
// since the last release deletes the blob's file.
func (h *Handler) releaseBlobs(refs []string) *admin.Error {
	var errs []error
	for _, s := range refs {
		r, err := blob.ParseRef(s)
		if err == nil {
			err = h.o.Blobs.Release(r)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("blob %s: %w", s, err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return &admin.Error{
		Code:    admin.Internal,
		Message: fmt.Sprintf("the state was reset, but releasing %d of the %d blob references it held failed, so those blob bodies stay stored until the server stops: %v", len(errs), len(refs), errors.Join(errs...)),
		Hint:    "the emulator state is as the reset left it; the server log has the cause",
	}
}

// scopeFields are the names an endpoint reads its service, account and
// region selection under, which its errors name: reset's body members or
// resources' query parameters. none says what selecting no service does
// at that endpoint, for the hint of an unknown service.
type scopeFields struct{ services, accounts, regions, none string }

// resetFields are POST /reset's body members.
func resetFields() scopeFields {
	return scopeFields{services: "services", accounts: "accounts", regions: "regions", none: "selecting no service resets every known one"}
}

// resourcesFields are GET /resources' query parameters.
func resourcesFields() scopeFields {
	return scopeFields{services: "service", accounts: "account", regions: "region", none: "selecting no service lists what every known one holds"}
}

// selectServices resolves service names to the Stateful and Late names they
// select; none selects every one. fields name the selection in errors.
func (h *Handler) selectServices(names []string, fields scopeFields) ([]ref.ServiceID, *admin.Error) {
	known := h.stateful()
	if len(names) == 0 {
		return known, nil
	}
	selected := make([]ref.ServiceID, 0, len(names))
	for _, n := range names {
		if !slices.Contains(known, ref.ServiceID(n)) {
			return nil, h.unknownService(n, fields, known)
		}
		selected = append(selected, ref.ServiceID(n))
	}
	return selected, nil
}

// stateful names every Stateful and Late service, each once.
func (h *Handler) stateful() []ref.ServiceID {
	var known []ref.ServiceID
	for _, s := range h.o.Services {
		known = append(known, s.Name())
	}
	for _, l := range h.o.Late {
		if !slices.Contains(known, l.Name()) {
			known = append(known, l.Name())
		}
	}
	return known
}

// unknownService refuses a service name that holds no state, listing those
// that do. Names the registry does not serve, such as the outbox, hold
// understudy's own state rather than an AWS service's; the hint says so,
// since the list would otherwise show them as services, and says what
// selecting none does at the endpoint fields belong to.
func (h *Handler) unknownService(name string, fields scopeFields, known []ref.ServiceID) *admin.Error {
	served := h.serviceNames()
	list := make([]string, len(known))
	var own []string
	for i, k := range known {
		list[i] = string(k)
		if !slices.Contains(served, string(k)) {
			own = append(own, string(k))
		}
	}
	e := &admin.Error{
		Code:    admin.InvalidRequest,
		Field:   fields.services,
		Message: fmt.Sprintf("%s names %q, which is not a service this build holds state in; it takes the names listed as known", fields.services, name),
		Known:   list,
		Hint:    fields.none,
	}
	switch len(own) {
	case 0:
	case 1:
		e.Hint = own[0] + " holds understudy's own state, such as deliveries and invocations still pending, rather than an AWS service's; " + fields.none
	default:
		e.Hint = strings.Join(own, ", ") + " hold understudy's own state, such as deliveries and invocations still pending, rather than an AWS service's; " + fields.none
	}
	return e
}

// parseScope parses the accounts and regions a reset or resource listing
// selects; fields names them in errors.
func (h *Handler) parseScope(accounts, regions []string, fields scopeFields) (kernel.ResetScope, *admin.Error) {
	var rs kernel.ResetScope
	for _, a := range accounts {
		id, err := aws.ParseAccountID(a)
		if err != nil {
			return rs, &admin.Error{Code: admin.InvalidRequest, Field: fields.accounts, Message: err.Error()}
		}
		rs.Accounts = append(rs.Accounts, id)
	}
	for _, name := range regions {
		reg, err := h.o.Regions.Parse(name)
		if err != nil {
			return rs, &admin.Error{Code: admin.InvalidRequest, Field: fields.regions, Message: err.Error()}
		}
		rs.Regions = append(rs.Regions, reg)
	}
	return rs, nil
}

// drain opens the bracket a reset or snapshot load replaces state in: it
// stops the drainer's environments in scope and holds its invocations when
// its service is selected, and returns undrain, which reconciles the
// pollers with the state left behind and so lifts the drain's hold on
// invocations. Only the first call of undrain does anything: the caller
// calls it once the state is replaced and before it rearms the services
// (PollerRearmer), and defers it for the paths that end before that. The
// pollers follow the state whether or not the drain ran. A drain that fails
// runs undrain itself, since it may have stopped part of scope.
func (h *Handler) drain(ctx context.Context, selected []ref.ServiceID, scope kernel.ResetScope) (undrain func(), aerr *admin.Error) {
	undrain = sync.OnceFunc(func() {
		if h.o.Pollers != nil {
			h.o.Pollers.RearmPollers()
		}
	})
	if h.o.Drainer == nil || !slices.Contains(selected, h.o.Drainer.Name()) {
		return undrain, nil
	}
	if err := h.o.Drainer.Drain(ctx, scope); err != nil {
		undrain()
		return nil, internal("draining "+string(h.o.Drainer.Name()), err)
	}
	return undrain, nil
}

// whole reports whether scope selects every account and region.
func whole(scope kernel.ResetScope) bool {
	return len(scope.Accounts) == 0 && len(scope.Regions) == 0
}

// checkLateScope refuses a reset by account or region that selects a Late
// service unable to drop part of its data, before anything is dropped:
// ImportLate replaces a service's late data whole, so without a
// LateResetter the reset would keep that data and still answer success.
func (h *Handler) checkLateScope(selected []ref.ServiceID, scope kernel.ResetScope) *admin.Error {
	if whole(scope) {
		return nil
	}
	var wholeOnly []string
	for _, l := range h.o.Late {
		if _, ok := l.(LateResetter); !ok && slices.Contains(selected, l.Name()) {
			wholeOnly = append(wholeOnly, string(l.Name()))
		}
	}
	if len(wholeOnly) == 0 {
		return nil
	}
	names := strings.Join(wholeOnly, ", ")
	return &admin.Error{
		Code: admin.Unavailable, Field: resetFields().services,
		Message: fmt.Sprintf("this build cannot reset the data of %s by account or region: it lives outside the emulator's cells and is dropped only whole; nothing was reset", names),
		Hint:    "reset without accounts and regions, or name the services to reset in \"services\" and leave " + names + " out",
	}
}

// resetLate drops the late data scope covers in the selected Late services:
// through LateResetter when the service implements it, otherwise, for a
// reset of every account and region, by replacing its data with nothing.
// checkLateScope has refused every other case. It returns the services
// whose late data it dropped, on failure those before the one that failed.
func (h *Handler) resetLate(ctx context.Context, selected []ref.ServiceID, scope kernel.ResetScope) (reset []string, aerr *admin.Error) {
	for _, l := range h.o.Late {
		if !slices.Contains(selected, l.Name()) {
			continue
		}
		var err error
		switch lr, ok := l.(LateResetter); {
		case ok:
			err = lr.ResetLate(ctx, scope)
		case whole(scope):
			err = l.ImportLate(ctx, nil)
		default:
			continue
		}
		if err != nil {
			return reset, internal("resetting the data of "+string(l.Name()), err)
		}
		reset = append(reset, string(l.Name()))
	}
	return reset, nil
}

// restoreClock returns the clock to how serve started it, journals the
// change and returns the mode the clock now runs in. It leaves the timers
// alone: resetState clears them before it and rearms them after.
func (h *Handler) restoreClock(ctx context.Context) (admin.ClockMode, *admin.Error) {
	at, mode := h.o.ClockStart()
	change, err := h.o.Kernel.Clock().Restore(at, mode)
	if err != nil {
		return "", internal("restoring the clock", err)
	}
	h.journalClock(ctx, journal.ClockRestore, change.From, change.To)
	return modeName(change.To), nil
}

// rearm rebuilds every service's timers from its state.
func (h *Handler) rearm() {
	now := h.o.Kernel.Clock().Now()
	for _, s := range h.o.Services {
		s.Rearm(now)
	}
}
