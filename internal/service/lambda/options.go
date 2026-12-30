package lambda

import (
	"context"
	"strconv"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/service/lambda/esm"
	"github.com/sustinbebustin/understudy/internal/service/lambda/launcher"
)

// Options are the Lambda settings the server fills from the configuration. The
// zero value is AWS's behavior with every provisioning state settled before
// the call that starts it returns, and no Docker daemon to pull images from.
type Options struct {
	// StateTransitions is the lambda.stateTransitions switch.
	StateTransitions StateTransitions
	// Architecture is the lambda.architecture switch.
	Architecture ArchitectureMode
	// Images makes container images present for image functions; a
	// *launcher.Launcher. nil means no Docker daemon is reachable, so an
	// image function becomes Failed with a message naming its image.
	Images ImageSource
	// Streams are the stream poller's switches (lambda.esm-stream.*): the
	// LATEST anchor, the retry delay and the partial-resend budget.
	Streams esm.StreamFidelity
	// HotReloadRoots are the directories code in the hot-reload bucket
	// must resolve under (lambda.hotReloadRoots); empty confines nothing.
	HotReloadRoots []string
	// Subnets names the VPC a function's VpcConfig reports; nil names none.
	Subnets Subnets
}

// Subnets is what EC2 knows of the subnets a VpcConfig names.
type Subnets interface {
	// SubnetVPC returns the id of the VPC that holds the subnet id in
	// scope, and false for a subnet EC2 does not know. It is called under a
	// state cell's lock, so it must take none of its own.
	SubnetVPC(scope aws.Scope, id string) (string, bool)
}

// StateTransitions says when the provisioning states of functions and event
// source mappings settle (ARCHITECTURE.md 9, the provisioning settle class).
type StateTransitions uint8

// StateTransitions values. The zero value is TransitionsFinal.
const (
	// TransitionsFinal settles a state before the mutating call returns, in
	// every clock mode: a new function is Active, an update Successful, a
	// new mapping Enabled.
	TransitionsFinal StateTransitions = iota
	// TransitionsClock keeps the intermediate states (Pending, InProgress,
	// Creating, Enabling, Disabling, Updating, Deleting) for settleDelay of
	// emulator time, with AWS's ResourceConflictException for the calls
	// that land inside the window, for tests of SDK waiters.
	TransitionsClock
)

// String returns the switch value as configured: "final" or "clock".
func (t StateTransitions) String() string {
	switch t {
	case TransitionsFinal:
		return "final"
	case TransitionsClock:
		return "clock"
	default:
		return "StateTransitions(" + strconv.Itoa(int(t)) + ")"
	}
}

// ArchitectureMode is the lambda.architecture switch: which local images an
// image function may run on (ADR 0010, amendment 2026-12-29). A zip
// function always runs on its declared architecture's base image.
type ArchitectureMode uint8

// ArchitectureMode values. The zero value is ArchitectureStrict.
const (
	// ArchitectureStrict runs an image function only on an image of the
	// architecture it declares, as AWS does.
	ArchitectureStrict ArchitectureMode = iota
	// ArchitectureHost also runs it on a local image built for the Docker
	// daemon's architecture, and journals an architecture-substituted
	// Advisory once per deployment.
	ArchitectureHost
)

// String returns the switch value as configured: "strict" or "host".
func (m ArchitectureMode) String() string {
	switch m {
	case ArchitectureStrict:
		return "strict"
	case ArchitectureHost:
		return "host"
	default:
		return "ArchitectureMode(" + strconv.Itoa(int(m)) + ")"
	}
}

// ImageSource makes a container image present for an architecture and
// reports its digest and its own architecture. *launcher.Launcher
// implements it.
type ImageSource interface {
	// EnsureImage makes ref present for arch, taking a local image accept
	// takes as it is, or fails.
	EnsureImage(ctx context.Context, ref string, arch launcher.Architecture, accept launcher.Acceptance, progress func(docker.Progress)) (launcher.Image, error)
}

// ensureImage makes ref present through images under the switch, and
// returns it with the architecture a function runs it as: the declared
// one, unless ArchitectureHost took an image of another.
func (m ArchitectureMode) ensureImage(ctx context.Context, images ImageSource, ref string, declared launcher.Architecture) (launcher.Image, error) {
	if m == ArchitectureHost {
		return images.EnsureImage(ctx, ref, declared, launcher.HostToo, nil)
	}
	img, err := images.EnsureImage(ctx, ref, declared, launcher.DeclaredOnly, nil)
	img.Architecture = declared
	return img, err
}
