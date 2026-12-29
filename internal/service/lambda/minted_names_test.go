package lambda_test

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/service/lambda"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool/pooltest"
)

// fakeNames is another service's minted names: an API Gateway service as
// the Execution sees it.
type fakeNames struct {
	mu    sync.Mutex
	names map[aws.Scope][]string
}

func (f *fakeNames) MintedNames(scope aws.Scope) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.names[scope])
}

func (f *fakeNames) set(scope aws.Scope, names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.names == nil {
		f.names = map[aws.Scope][]string{}
	}
	f.names[scope] = names
}

// mintedBy hands the Execution the names of sources.
func mintedBy(sources ...lambda.MintedNames) execOptions {
	return func(c *execConfig) { c.exec.Names = sources }
}

// functionURL creates name's function URL and returns its host, without
// the port.
func (h *execHarness) functionURL(name string) string {
	h.Helper()
	out := call(h.harness, lambdaapi.OpCreateFunctionUrlConfig, &lambdaapi.CreateFunctionUrlConfigInput{FunctionName: name, AuthType: lambdaapi.FunctionUrlAuthTypeNone})
	host, port := strings.TrimPrefix(out.FunctionUrl, "http://"), ":4566/"
	if !strings.HasSuffix(host, port) {
		h.Fatalf("FunctionUrl = %q, want http://<host>%s", out.FunctionUrl, port)
	}
	return strings.TrimSuffix(host, port)
}

// hostNames invokes fn and returns the host names of the environment
// started last, and how many were started so far.
func (h *execHarness) hostNames(fn string) (names []string, started int) {
	h.Helper()
	h.invoke(invokeInput(fn, `{}`))
	specs := h.started()
	return specs[len(specs)-1].HostNames, len(specs)
}

// A function's environment knows the host of every function URL and every
// other service's endpoint in the function's account and region, and none
// of another account's or region's (ADR 0011, amendment 2026-12-29).
func TestAnEnvironmentKnowsTheMintedNamesOfItsAccountAndRegion(t *testing.T) {
	http, rest := &fakeNames{}, &fakeNames{}
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("caller")
		h.createFunction("called")
		url := h.functionURL("called")
		http.set(h.Scope, "bbb222.execute-api.us-east-1.localhost")
		rest.set(h.Scope, "aaa111.execute-api.us-east-1.localhost")

		h.asAccount("111111111111", func() {
			h.createFunction("theirs")
			h.functionURL("theirs")
			http.set(h.Scope, "ccc333.execute-api.us-east-1.localhost")
		})
		saved := h.Scope
		region, err := aws.KnownRegions().Parse("eu-west-1")
		if err != nil {
			t.Fatal(err)
		}
		h.Scope.Region = region
		h.createFunction("elsewhere")
		h.functionURL("elsewhere")
		rest.set(h.Scope, "ddd444.execute-api.eu-west-1.localhost")
		h.Scope = saved

		want := []string{"aaa111.execute-api.us-east-1.localhost", "bbb222.execute-api.us-east-1.localhost", url}
		slices.Sort(want)
		if got, _ := h.hostNames("caller"); !slices.Equal(got, want) {
			t.Errorf("host names = %v, want %v", got, want)
		}
	}, mintedBy(http, rest))
}

// After a function URL or another service's endpoint is created or deleted
// the next invocation starts an environment that knows the current names,
// and the one started before the change is removed; while nothing changes,
// invocations share the warm environment.
func TestAChangeOfMintedNamesStartsAFreshEnvironment(t *testing.T) {
	apis := &fakeNames{}
	runExec(t, pooltest.Echo, func(h *execHarness) {
		h.createFunction("caller")
		h.createFunction("called")
		api := "aaa111.execute-api.us-east-1.localhost"
		expect := func(when string, started int, want ...string) {
			t.Helper()
			slices.Sort(want)
			for _, nth := range []string{"first", "second"} {
				if got, n := h.hostNames("caller"); n != started || !slices.Equal(got, want) {
					t.Errorf("%s, %s invocation: environments started = %d with host names %v, want %d with %v", when, nth, n, got, started, want)
				}
			}
			if live := h.launcher.Live(); len(live) != 1 {
				t.Errorf("%s: live containers = %v, want only the fresh environment's", when, live)
			}
		}
		expect("before any endpoint", 1)
		url := h.functionURL("called")
		expect("after CreateFunctionUrlConfig", 2, url)
		apis.set(h.Scope, api)
		expect("after an API was created", 3, url, api)
		call(h.harness, lambdaapi.OpDeleteFunctionUrlConfig, &lambdaapi.DeleteFunctionUrlConfigInput{FunctionName: "called"})
		expect("after DeleteFunctionUrlConfig", 4, api)
		apis.set(h.Scope)
		expect("after the API was deleted", 5)
	}, mintedBy(apis))
}
