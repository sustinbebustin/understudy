package lambda_test

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/docker/dockertest"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/service/lambda"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
	"github.com/sustinbebustin/understudy/internal/service/lambda/pool/pooltest"
	"github.com/sustinbebustin/understudy/internal/topology"
)

const (
	ecrImage      = "000000000000.dkr.ecr.us-east-1.amazonaws.com/hello:latest"
	builtImage    = "hello:dev"
	registryImage = "registry.example/hello:1"
)

// daemonImages is a launcher over a fake x86_64 Docker daemon. It drops its
// idle connections after every answer: a goroutine reading one would keep a
// synctest bubble's clock from advancing.
type daemonImages struct {
	*launcher.Launcher
	daemon *dockertest.Daemon
	client *docker.Client
}

func newDaemonImages(t *testing.T) daemonImages {
	t.Helper()
	d := dockertest.New(t, dockertest.Options{Info: docker.Info{Architecture: "x86_64"}})
	client := d.Client(t)
	l, err := launcher.New(client, launcher.Options{
		Ownership:    docker.Ownership{Instance: "lambda-test", Owner: "lambda-test"},
		Test:         true,
		Topology:     topology.LinuxBridge{Gateway: netip.MustParseAddr("172.17.0.1")},
		EndpointPort: 4566,
	})
	if err != nil {
		t.Fatal(err)
	}
	return daemonImages{Launcher: l, daemon: d, client: client}
}

func (i daemonImages) EnsureImage(ctx context.Context, ref string, arch launcher.Architecture, progress func(docker.Progress)) (launcher.Image, error) {
	defer i.client.Close()
	return i.Launcher.EnsureImage(ctx, ref, arch, progress)
}

func (i daemonImages) EnsureImageOrHost(ctx context.Context, ref string, declared launcher.Architecture, progress func(docker.Progress)) (launcher.Image, error) {
	defer i.client.Close()
	return i.Launcher.EnsureImageOrHost(ctx, ref, declared, progress)
}

// pulls are the "<image> <platform>" pulls the daemon served.
func (i daemonImages) pulls() []string {
	var out []string
	for _, r := range i.daemon.Requests() {
		if strings.HasSuffix(r.Path, "/images/create") {
			out = append(out, r.Query.Get("fromImage")+" "+r.Query.Get("platform"))
		}
	}
	return out
}

// under runs functions' images from i under lambda.architecture mode.
func (i daemonImages) under(mode lambda.ArchitectureMode) execOptions {
	return func(c *execConfig) { c.svc.Architecture, c.svc.Images, c.exec.Images = mode, i, i }
}

// arm64Function makes in declare arm64.
func arm64Function(in *lambdaapi.CreateFunctionInput) *lambdaapi.CreateFunctionInput {
	in.Architectures = []lambdaapi.Architecture{lambdaapi.ArchitectureArm64}
	return in
}

// substitutions are the texts of the architecture-substituted advisories
// journaled on the function name so far, oldest first.
func (h *execHarness) substitutions(name string) []string {
	h.Helper()
	var out []string
	events := h.Journal.Query(journal.Filter{Kind: journal.KindAdvisory, Limit: 1000}).Events
	for i := range events {
		if a, ok := events[i].Detail.(journal.Advisory); ok && a.Kind == journal.AdvisoryArchitectureSubstituted && a.Resource.Resource == "function:"+name {
			out = append(out, a.Text)
		}
	}
	return out
}

// Under lambda.architecture: host a function declaring arm64 whose image is
// local only for the amd64 daemon is Active and runs on that image, in one
// warm environment, while every answer keeps the declared Architectures.
func TestHostArchitectureRunsTheLocalImage(t *testing.T) {
	for _, uri := range []string{ecrImage, builtImage} {
		t.Run(uri, func(t *testing.T) {
			images := newDaemonImages(t)
			images.daemon.AddImage(uri, docker.Image{Architecture: "amd64"})
			runExec(t, pooltest.Echo, func(h *execHarness) {
				call(h.harness, lambdaapi.OpCreateFunction, arm64Function(imageFunction("img", uri)))
				h.settle()

				declared := []lambdaapi.Architecture{lambdaapi.ArchitectureArm64}
				config := call(h.harness, lambdaapi.OpGetFunctionConfiguration, &lambdaapi.GetFunctionConfigurationInput{FunctionName: "img"})
				if *config.State != lambdaapi.StateActive || !slices.Equal(config.Architectures, declared) {
					t.Fatalf("configuration = %s %v, want Active and the declared arm64", *config.State, config.Architectures)
				}
				got := call(h.harness, lambdaapi.OpGetFunction, &lambdaapi.GetFunctionInput{FunctionName: "img"})
				if !slices.Equal(got.Configuration.Architectures, declared) {
					t.Errorf("GetFunction Architectures = %v, want the declared arm64", got.Configuration.Architectures)
				}

				for range 3 {
					h.invoke(invokeInput("img", `{}`))
				}
				if specs := h.started(); len(specs) != 1 || specs[0].Architecture != launcher.X86 {
					t.Fatalf("started %+v, want one x86_64 environment reused by every invocation", specs)
				}
				if pulls := images.pulls(); len(pulls) != 0 {
					t.Errorf("pulled %v, want the local image used as it is", pulls)
				}
			}, images.under(lambda.ArchitectureHost))
		})
	}
}

// Each deployment that resolves to an image of another architecture
// journals one advisory naming both, whether or not it also publishes a
// version; an invocation and a deployment of a matching image journal none.
func TestHostArchitectureIsJournaledOncePerDeployment(t *testing.T) {
	images := newDaemonImages(t)
	images.daemon.AddImage(ecrImage, docker.Image{Architecture: "amd64"})
	images.daemon.AddImage(builtImage, docker.Image{Architecture: "arm64"})
	runExec(t, pooltest.Echo, func(h *execHarness) {
		deployed := func(step string, want int) {
			h.Helper()
			h.settle()
			if got := h.substitutions("img"); len(got) != want {
				t.Fatalf("after %s: advisories %q, want %d", step, got, want)
			}
		}
		create := arm64Function(imageFunction("img", ecrImage))
		create.Publish = true
		call(h.harness, lambdaapi.OpCreateFunction, create)
		deployed("the creation, which publishes", 1)
		if text := h.substitutions("img")[0]; !strings.Contains(text, "arm64") || !strings.Contains(text, "x86_64") || !strings.Contains(text, ecrImage) {
			t.Errorf("advisory %q, want it to name arm64, x86_64 and the image", text)
		}

		h.invoke(invokeInput("img", `{}`))
		version := invokeInput("img", `{}`)
		version.Qualifier = new("1")
		h.invoke(version)
		deployed("two invocations", 1)

		call(h.harness, lambdaapi.OpUpdateFunctionCode, &lambdaapi.UpdateFunctionCodeInput{FunctionName: "img", ImageUri: new(builtImage)})
		deployed("an update to an arm64 image", 1)

		call(h.harness, lambdaapi.OpUpdateFunctionCode, &lambdaapi.UpdateFunctionCodeInput{FunctionName: "img", ImageUri: new(ecrImage), Publish: true})
		deployed("an update back to the amd64 image, which publishes", 2)

		call(h.harness, lambdaapi.OpUpdateFunctionCode, &lambdaapi.UpdateFunctionCodeInput{
			FunctionName: "img", ImageUri: new(ecrImage), Architectures: []lambdaapi.Architecture{lambdaapi.ArchitectureX8664},
		})
		deployed("an update that declares x86_64", 2)
	}, images.under(lambda.ArchitectureHost))
}

// With no local image, host pulls and runs the declared platform.
func TestHostArchitecturePullsTheDeclaredPlatform(t *testing.T) {
	images := newDaemonImages(t)
	images.daemon.AddRemoteImage(registryImage, dockertest.Remote{Image: docker.Image{Architecture: "arm64"}})
	runExec(t, pooltest.Echo, func(h *execHarness) {
		call(h.harness, lambdaapi.OpCreateFunction, arm64Function(imageFunction("img", registryImage)))
		h.settle()
		if pulls, want := images.pulls(), []string{"registry.example/hello linux/arm64"}; !slices.Equal(pulls, want) {
			t.Errorf("pulled %v, want %v", pulls, want)
		}
		if got := h.substitutions("img"); len(got) != 0 {
			t.Errorf("advisories %q, want none", got)
		}
		h.invoke(invokeInput("img", `{}`))
		if specs := h.started(); len(specs) != 1 || specs[0].Architecture != launcher.ARM64 {
			t.Errorf("started %+v, want one arm64 environment", specs)
		}
	}, images.under(lambda.ArchitectureHost))
}

// Strict, the default, fails the function whose image is local only for
// another architecture, and journals no advisory.
func TestStrictArchitectureFailsTheFunction(t *testing.T) {
	images := newDaemonImages(t)
	images.daemon.AddImage(ecrImage, docker.Image{Architecture: "amd64"})
	images.daemon.AddImage(builtImage, docker.Image{Architecture: "amd64"})
	runExec(t, pooltest.Echo, func(h *execHarness) {
		for uri, code := range map[string]lambdaapi.StateReasonCode{ecrImage: lambdaapi.StateReasonCodeImageAccessDenied, builtImage: lambdaapi.StateReasonCodeInvalidImage} {
			call(h.harness, lambdaapi.OpCreateFunction, arm64Function(imageFunction("img", uri)))
			h.settle()
			config := call(h.harness, lambdaapi.OpGetFunctionConfiguration, &lambdaapi.GetFunctionConfigurationInput{FunctionName: "img"})
			if *config.State != lambdaapi.StateFailed || *config.StateReasonCode != code {
				t.Errorf("%s: %s %v, want Failed %s", uri, *config.State, config.StateReasonCode, code)
			}
			call(h.harness, lambdaapi.OpDeleteFunction, &lambdaapi.DeleteFunctionInput{FunctionName: "img"})
		}
		if got := h.substitutions("img"); len(got) != 0 {
			t.Errorf("advisories %q, want none", got)
		}
	}, images.under(lambda.ArchitectureStrict))
}

// The coverage report shows the value lambda.architecture runs with.
func TestArchitectureIsAFidelitySwitch(t *testing.T) {
	for mode, want := range map[lambda.ArchitectureMode]string{lambda.ArchitectureStrict: "strict", lambda.ArchitectureHost: "host"} {
		run(t, lambda.Options{Architecture: mode}, func(h *harness) {
			var got []string
			for _, e := range h.svc.Switches() {
				if e.Name == "lambda.architecture" {
					got = append(got, e.Value)
				}
			}
			if !slices.Equal(got, []string{want}) {
				t.Errorf("lambda.architecture entries = %q, want one of value %s", got, want)
			}
		})
	}
}

// A zip function runs the base image of its declared architecture under
// both values: a base image local only for the daemon's is pulled over.
func TestArchitectureModesTreatZipFunctionsAlike(t *testing.T) {
	base, ok := launcher.ImageForRuntime(string(*zipFunction(t, "zipped").Runtime))
	if !ok {
		t.Fatal("zipFunction's runtime has no pinned base image")
	}
	for _, mode := range []lambda.ArchitectureMode{lambda.ArchitectureStrict, lambda.ArchitectureHost} {
		t.Run(mode.String(), func(t *testing.T) {
			images := newDaemonImages(t)
			digests := []string{base.Ref()}
			images.daemon.AddImage(base.Ref(), docker.Image{Architecture: "amd64", RepoDigests: digests})
			images.daemon.AddRemoteImage(base.Ref(), dockertest.Remote{Image: docker.Image{Architecture: "arm64", RepoDigests: digests}})
			runExec(t, pooltest.Echo, func(h *execHarness) {
				call(h.harness, lambdaapi.OpCreateFunction, arm64Function(zipFunction(t, "zipped")))
				h.settle()
				h.invoke(invokeInput("zipped", `{}`))
				if specs := h.started(); len(specs) != 1 || specs[0].Architecture != launcher.ARM64 || specs[0].Image != base.Ref() {
					t.Errorf("started %+v, want one arm64 environment of %s", specs, base.Ref())
				}
				if pulls, want := images.pulls(), []string{base.Ref() + " linux/arm64"}; !slices.Equal(pulls, want) {
					t.Errorf("pulled %v, want %v", pulls, want)
				}
				if got := h.substitutions("zipped"); len(got) != 0 {
					t.Errorf("advisories %q, want none", got)
				}
			}, images.under(mode))
		})
	}
}
