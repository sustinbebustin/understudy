package lambda_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool/pooltest"
)

// roleID is the unique id the harness's IAM gives role.
const roleID = "AROAV35GFBG7AT2QBVERC"

// iamRoles stands in for IAM: it answers ResolveRole, the internal
// operation Lambda reads an execution role through, for the roles in held,
// or with err when set.
type iamRoles struct {
	mu   sync.Mutex
	held map[string]string // role ARN -> unique id
	err  *awserr.Error
	// reads are the reads of a role, in order.
	reads []roleRead
	// during, when set, runs inside every read, before it answers.
	during func()
}

// roleRead is who read a role, and through which mechanism.
type roleRead struct {
	by     string
	origin ref.Origin
}

func newIAMRoles() *iamRoles { return &iamRoles{held: map[string]string{role: roleID}} }

func (r *iamRoles) stub(k *kernel.Kernel) {
	kernel.Bind(k.Binder(iamapi.Service()), iamapi.OpResolveRole, func(_ context.Context, c *kernel.Call, in *iamapi.ResolveRoleInput) (*iamapi.ResolveRoleOutput, *awserr.Error) {
		r.mu.Lock()
		id, held := r.held[in.RoleArn]
		err, during := r.err, r.during
		r.reads = append(r.reads, roleRead{by: identity.Render(c.Principal()), origin: c.Origin()})
		r.mu.Unlock()
		if during != nil {
			during()
		}
		switch {
		case err != nil:
			return nil, err
		case !held:
			return nil, iamapi.ErrNoSuchEntityException("The role " + in.RoleArn + " cannot be found.")
		}
		name := in.RoleArn[strings.LastIndexByte(in.RoleArn, '/')+1:]
		return &iamapi.ResolveRoleOutput{Role: iamapi.Role{Path: "/", RoleName: name, RoleId: id, Arn: in.RoleArn, CreateDate: c.Admitted().Wire()}}, nil
	}, registry.Full{})
}

// set makes change to r's answers.
func (r *iamRoles) set(change func(r *iamRoles)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r)
}

// readBy are the reads of a role so far, in order.
func (r *iamRoles) readBy() []roleRead {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reads)
}

// session is the principal the credentials of the nth container started
// resolve to, as a call the function makes would.
func (h *execHarness) session(n int) identity.AssumedRole {
	h.Helper()
	started := h.started()
	if n >= len(started) {
		h.Fatalf("containers started = %d, want at least %d", len(started), n+1)
	}
	p, res := h.Identity.Resolve(string(started[n].Credentials.AccessKeyID))
	session, ok := p.(identity.AssumedRole)
	if !ok || !isMinted(res) {
		h.Fatalf("container %d's credentials resolve to %#v (%T), want a minted role session", n, p, res)
	}
	return session
}

// A function's own calls are a session of its execution role that carries
// the role's unique id, which AWS shows as <role id>:<session name> in
// GetCallerIdentity's UserId (iam-sts-kms.md 4.1; recorded for a role
// session, testdata/parity/sts/R15/06-get-caller-identity-assumed.json),
// SQS's SenderId, S3's principalId and aws:userid. Lambda reads the role
// itself, so no policy of the function or its caller has to allow it.
func TestEnvironmentCredentialsCarryTheRolesUniqueID(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		if got, want := h.session(0).Role, (identity.RoleRef{Name: "lambda-role", Path: "/", ID: roleID}); got != want {
			t.Errorf("the environment's role = %+v, want %+v", got, want)
		}
		want := []roleRead{{by: "lambda.amazonaws.com", origin: ref.Internal{Via: ref.LambdaRole}}}
		if got := h.roles.readBy(); !slices.Equal(got, want) {
			t.Errorf("the role was read by %v, want %v", got, want)
		}
	})
}

// The role is read for each new environment, not for each invocation: a
// warm environment runs on the credentials it was started with.
func TestEnvironmentCredentialsReadTheRoleOncePerEnvironment(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		for range 3 {
			h.invoke(invokeInput("fn", `{}`))
		}
		if started, read := len(h.started()), len(h.roles.readBy()); started != 1 || read != 1 {
			t.Fatalf("three invocations in turn started %d containers and read the role %d times, want 1 and 1", started, read)
		}
		done := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
		synctest.Wait()
		h.invoke(invokeInput("fn", `{}`))
		s.unblock()
		h.wait(done)
		if started, read := len(h.started()), len(h.roles.readBy()); started != 2 || read != 2 {
			t.Errorf("with a second one at once, %d containers and %d role reads, want 2 and 2", started, read)
		}
	})
}

// IAM never gives a role created again under the same name its old unique
// id (IAM User Guide, "IAM identifiers"). A running environment's session
// keeps the id it was issued with, as any session does; an environment
// started afterwards has the new one. That Lambda on AWS keeps such an
// environment running is unrecorded.
func TestEnvironmentCredentialsKeepTheirIDWhenTheRoleIsCreatedAgain(t *testing.T) {
	const recreated = "AROA3TXGELV7K3CH7MPNM"
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{}`))
		h.roles.set(func(r *iamRoles) { r.held[role] = recreated })
		done := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
		synctest.Wait()
		h.invoke(invokeInput("fn", `{}`))
		s.unblock()
		h.wait(done)
		if warm, fresh := h.session(0).Role.ID, h.session(1).Role.ID; warm != roleID || fresh != recreated {
			t.Errorf("ids = %q for the running environment and %q for the new one, want %q and %q", warm, fresh, roleID, recreated)
		}
	})
}

// An environment that replaces a removed one is a new session of the role:
// it has credentials of its own and the id the role has by then, and the
// removed environment's credentials are revoked.
func TestEnvironmentCredentialsAreMintedAgainForAReplacedEnvironment(t *testing.T) {
	const recreated = "AROA3TXGELV7K3CH7MPNM"
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		h.invoke(invokeInput("fn", `{"action":"timeout"}`))
		h.roles.set(func(r *iamRoles) { r.held[role] = recreated })
		h.invoke(invokeInput("fn", `{}`))
		if got := h.session(1).Role.ID; got != recreated {
			t.Errorf("the replacing environment's role id = %q, want %q", got, recreated)
		}
		removed := h.started()[0].Credentials.AccessKeyID
		if p, res := h.Identity.Resolve(string(removed)); isMinted(res) {
			t.Errorf("the removed environment's credentials still resolve to %#v", p)
		}
	})
}

// A role IAM does not hold has no id: the function still runs, as a
// session of the role its configuration names (ADR 0015, amendment
// 2026-10-31, for Scheduler's sessions). That is no failure and logs
// nothing. A role IAM fails to answer for is logged, and the function runs
// too.
func TestEnvironmentCredentialsOfARoleIAMDoesNotAnswerFor(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(r *iamRoles)
		logged bool
	}{
		{"not held", func(r *iamRoles) { clear(r.held) }, false},
		{"unreadable", func(r *iamRoles) { r.err = awserr.Internalf(errors.New("the test breaks IAM")) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			kerneltest.Run(t, func(k *kerneltest.K) {
				withExec(k, pooltest.Echo, nil, func(h *execHarness) {
					h.roles.set(c.change)
					h.createFunction("fn")
					if out := h.invoke(invokeInput("fn", `{"n":1}`)); out.FunctionError != nil || string(out.Payload) != `{"n":1}` {
						t.Errorf("Invoke = %s, want the function to run", out.Payload)
					}
					if got, want := h.session(0).Role, (identity.RoleRef{Name: "lambda-role", Path: "/"}); got != want {
						t.Errorf("the environment's role = %+v, want %+v", got, want)
					}
					if n := len(h.roles.readBy()); n != 1 {
						t.Errorf("the role was read %d times, want once", n)
					}
				})
			}, kerneltest.Services(lambdaapi.Service(), iamapi.Service(), logsapi.Service()),
				kerneltest.Log(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))))
			if got := strings.Contains(logs.String(), role); got != c.logged {
				t.Errorf("an error naming the role was logged: %v, want %v; log:\n%s", got, c.logged, logs.String())
			}
		})
	}
}

// The read of the role is a child of what caused the invocation, as the
// function's own calls are, so the invocation's tree shows it: for an
// asynchronous invocation the Invoke that queued it, not the timer that
// ran the attempt.
func TestTheRoleReadIsInTheInvocationsTree(t *testing.T) {
	for _, c := range []struct {
		name string
		in   *lambdaapi.InvokeInput
	}{
		{"synchronous", invokeInput("fn", `{}`)},
		{"asynchronous", fnEvent(`{}`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			runExec(t, pooltest.Echo, func(h *execHarness) {
				h.createFunction("fn")
				h.invoke(c.in)
				h.settle()
				invoke := h.Journal.Query(journal.Filter{Kind: journal.KindAPICall, Operation: lambdaapi.OpInvoke.Descriptor().ID}).Events
				reads := h.Journal.Query(journal.Filter{Kind: journal.KindAPICall, Operation: iamapi.OpResolveRole.Descriptor().ID}).Events
				if len(invoke) != 1 || len(reads) != 1 {
					t.Fatalf("the journal has %d Invoke calls and %d reads of the role, want 1 and 1", len(invoke), len(reads))
				}
				if want := (ref.Cause{Parent: invoke[0].ID, Trace: invoke[0].Cause.Trace}); reads[0].Cause != want {
					t.Errorf("the read of the role has cause %+v, want %+v, the Invoke call", reads[0].Cause, want)
				}
			})
		})
	}
}

// An environment can go away while an invocation prepares to run in it:
// here its container crashes while the function's image is resolved again,
// which another function's failed start had made necessary. No container
// started afterwards may run on its credentials.
func TestEnvironmentCredentialsAreNeverReusedByAnotherContainer(t *testing.T) {
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		h.createFunction("other")
		h.invoke(invokeInput("fn", `{}`))
		h.launcher.FailNextStart(errors.New("the test fails a start"))
		h.invokeFails(invokeInput("other", `{}`))
		h.images.setDuring(func() {
			h.launcher.Crash(h.launcher.Started()[0].Container.ID, launcher.Exited{Code: 137})
			synctest.Wait()
		})
		h.invoke(invokeInput("fn", `{}`))
		seen := map[ids.AccessKeyID]bool{}
		for _, spec := range h.started() {
			if key := spec.Credentials.AccessKeyID; seen[key] {
				t.Errorf("two containers run on the credentials %s, want a session of the role for each", key)
			} else {
				seen[key] = true
			}
		}
	})
}

// A start that fails used no credentials, so the next one takes those
// minted for it: how often a start failed does not show in the seeded
// identifiers. They are minted again only when the role has a new id.
func TestEnvironmentCredentialsOfAFailedStartServeTheNext(t *testing.T) {
	const recreated = "AROA3TXGELV7K3CH7MPNM"
	run := func(failures int, id string) (key ids.AccessKeyID) {
		runExec(t, pooltest.Echo, func(h *execHarness) {
			h.createFunction("fn")
			for range failures {
				h.launcher.FailNextStart(errors.New("the test fails a start"))
				h.invokeFails(invokeInput("fn", `{}`))
			}
			h.roles.set(func(r *iamRoles) { r.held[role] = id })
			h.invoke(invokeInput("fn", `{}`))
			if got := h.session(0).Role.ID; got != id {
				t.Errorf("after %d failed starts the environment's role id = %q, want %q", failures, got, id)
			}
			key = h.started()[0].Credentials.AccessKeyID
		})
		return key
	}
	first := run(0, roleID)
	if got := run(3, roleID); got != first {
		t.Errorf("after three failed starts the access key is %s, want %s, the one of a first start that succeeds", got, first)
	}
	if got := run(3, recreated); got == first {
		t.Errorf("the role was created again after the failed starts, but the environment runs on %s, minted before", got)
	}
}

// Lambda reads the role holding no lock, so an environment may come free
// meanwhile; the invocation takes it rather than starting another.
func TestAnEnvironmentFreedWhileTheRoleIsReadIsTaken(t *testing.T) {
	s := newScript()
	runExec(t, s.handle, func(h *execHarness) {
		h.createFunction("fn")
		first := h.invokeInBackground(invokeInput("fn", `{"action":"block"}`))
		synctest.Wait()
		h.roles.set(func(r *iamRoles) {
			r.during = func() {
				s.unblock()
				h.wait(first)
			}
		})
		h.invoke(invokeInput("fn", `{}`))
		if n := len(h.started()); n != 1 {
			t.Errorf("containers started = %d, want the freed one reused", n)
		}
	})
}

// A change of the minted names of the function's account and region
// replaces its environments (ADR 0011, amendment 2026-12-29), and the
// environment started for the new names is a new session of the role, as
// one that replaces a removed environment is: the role is read again, and
// the replaced environment's credentials are revoked. While the names
// stay, invocations share the warm environment and its one read.
func TestEnvironmentCredentialsAreMintedAgainWhenTheMintedNamesChange(t *testing.T) {
	const recreated = "AROA3TXGELV7K3CH7MPNM"
	apis := &fakeNames{}
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("fn")
		for range 2 {
			h.invoke(invokeInput("fn", `{}`))
		}
		if started, read := len(h.started()), len(h.roles.readBy()); started != 1 || read != 1 {
			t.Fatalf("two invocations under the same names started %d containers and read the role %d times, want 1 and 1", started, read)
		}
		h.roles.set(func(r *iamRoles) { r.held[role] = recreated })
		apis.set(h.Scope, "aaa111.execute-api.us-east-1.localhost")
		for range 2 {
			h.invoke(invokeInput("fn", `{}`))
		}
		if started, read := len(h.started()), len(h.roles.readBy()); started != 2 || read != 2 {
			t.Fatalf("two more after an API was created: %d containers and %d role reads, want 2 and 2", started, read)
		}
		if got := h.session(1).Role.ID; got != recreated {
			t.Errorf("the role id of the environment started for the new names = %q, want %q", got, recreated)
		}
		replaced := h.started()[0].Credentials.AccessKeyID
		if p, res := h.Identity.Resolve(string(replaced)); isMinted(res) {
			t.Errorf("the replaced environment's credentials still resolve to %#v", p)
		}
	}, mintedBy(apis))
}
