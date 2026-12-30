//go:build docker

package lambda_test

import (
	"slices"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/config/configtest"
	"github.com/sustinbebustin/understudy/internal/service/lambda"
)

// Under lambda.architecture: host an image built only for the daemon's
// architecture runs a function that declares the other one, warm from the
// second invocation on, whether an ECR URI or a plain local tag names it.
func TestDockerHostArchitectureRunsAnImageBuiltForTheDaemon(t *testing.T) {
	host, other := configtest.DaemonArchitecture(t)
	name := "understudy-test-" + randomID(t)
	uris := []string{"000000000000.dkr.ecr.us-east-1.amazonaws.com/" + name + ":latest", name + ":dev"}
	configtest.BuildFunctionImage(t, host, shellFiles(1)["bootstrap"], uris...)

	s := newDockerStackWith(t, lambda.Options{Architecture: lambda.ArchitectureHost})
	for i, uri := range uris {
		fn := []string{"ecr", "local"}[i]
		in := imageFunction(fn, uri)
		declared := []lambdaapi.Architecture{lambdaapi.Architecture(other)}
		in.Architectures, in.MemorySize, in.Timeout = declared, new(int32(128)), new(int32(10))
		mustDispatch(t, s, lambdaapi.OpCreateFunction, in)
		if _, err := s.k.Settle(t.Context(), time.Minute); err != nil {
			t.Fatal(err)
		}
		config := mustDispatch(t, s, lambdaapi.OpGetFunctionConfiguration, &lambdaapi.GetFunctionConfigurationInput{FunctionName: fn})
		if *config.State != lambdaapi.StateActive || !slices.Equal(config.Architectures, declared) {
			reason := ""
			if config.StateReason != nil {
				reason = *config.StateReason
			}
			t.Fatalf("%s = %s %v (%s), want Active and the declared %s", uri, *config.State, config.Architectures, reason, other)
		}
		for want := 1.0; want <= 2; want++ {
			if got := result(t, s.invoke(t, fn, `{}`)); got["count"] != want {
				t.Errorf("%s payload = %v, want count %v from one warm environment", uri, got, want)
			}
		}
	}
}
