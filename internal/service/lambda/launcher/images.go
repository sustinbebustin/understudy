package launcher

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/docker"
)

// RuntimeImage is the AWS base image a managed runtime runs in, pinned by
// digest so every understudy release runs the images it was tested with
// (ARCHITECTURE.md 14.3). The digest is the multi-architecture index, so
// one pin serves x86_64 and arm64.
type RuntimeImage struct {
	Runtime    string
	Repository string
	Tag        string
	Digest     string
}

// Ref is the pinned reference pulled and run: repository@digest.
func (r RuntimeImage) Ref() string { return r.Repository + "@" + r.Digest }

// RuntimeImages is the pinned table of the runtimes understudy supports
// (lambda-api.md 4.2): each tag's multi-architecture index digest as
// public.ecr.aws served it on 2026-12-24. scripts/repin-runtime-images
// rewrites the digests and that date when a release is prepared.
func RuntimeImages() []RuntimeImage {
	const repo = "public.ecr.aws/lambda/"
	return []RuntimeImage{
		{Runtime: "provided.al2023", Repository: repo + "provided", Tag: "al2023", Digest: "sha256:a1413faebf7e769ee4f70e8dbb1ba45a2902add1362b230086bb3b1a6d2821fb"},
		{Runtime: "python3.13", Repository: repo + "python", Tag: "3.13", Digest: "sha256:52dd585ea7dcaf2f13d7fc3c8413472c9afac1747dd56177e37bdaa94852c23a"},
		{Runtime: "python3.12", Repository: repo + "python", Tag: "3.12", Digest: "sha256:ac81fb445707cc12a7779355c6665683dbe1b52df528b67d87965cce11726fc1"},
		{Runtime: "nodejs22.x", Repository: repo + "nodejs", Tag: "22", Digest: "sha256:18cfc8420afe1eab075764dbca56f9694fcd7ddbe717161db3ef581f65227fec"},
		{Runtime: "nodejs20.x", Repository: repo + "nodejs", Tag: "20", Digest: "sha256:a4440274d6f0fb4e6cb92cd5f2a97254efe6612f631d9974b197ecbd4a61fcab"},
		{Runtime: "java21", Repository: repo + "java", Tag: "21", Digest: "sha256:11fbda777b26755274f32528b4a76e7c964bca43c08a0131621e70ca058c8b7b"},
		{Runtime: "dotnet8", Repository: repo + "dotnet", Tag: "8", Digest: "sha256:e3d227d43c61349381826f0ca57f9f76fa16252542439e99dd476366ad6e7310"},
		{Runtime: "ruby3.3", Repository: repo + "ruby", Tag: "3.3", Digest: "sha256:e7f7fe8b57c4bdc7926640398f03af5e866ab2b9eeb8ad9292dca4cd47111f75"},
	}
}

// ImageForRuntime returns the pinned image of a Lambda Runtime value.
func ImageForRuntime(runtime string) (RuntimeImage, bool) {
	for _, img := range RuntimeImages() {
		if img.Runtime == runtime {
			return img, true
		}
	}
	return RuntimeImage{}, false
}

// Image is an image present locally for an architecture.
type Image struct {
	Ref string
	// Digest is the repository digest the daemon recorded for Ref, or the
	// image ID for an image built locally that has none, as Kind says.
	Digest string
	Kind   DigestKind
	// Architecture is the image's own, which EnsureImageOrHost may answer
	// with where another was asked for.
	Architecture Architecture
}

// DigestKind is what an Image's Digest is, which decides the reference
// that names the image again: repository@digest or the digest alone.
type DigestKind uint8

const (
	// RepositoryDigest is a digest the daemon recorded for the image's
	// repository, named as repository@digest.
	RepositoryDigest DigestKind = iota + 1
	// ImageID is the ID of an image with no repository digest for its
	// repository, as a local build has; the daemon resolves it as is.
	ImageID
)

// String names the kind: "repository digest" or "image ID".
func (k DigestKind) String() string {
	switch k {
	case RepositoryDigest:
		return "repository digest"
	case ImageID:
		return "image ID"
	default:
		return "DigestKind(" + strconv.Itoa(int(k)) + ")"
	}
}

// imageKey is an image request; equal ones share one flight.
type imageKey struct {
	ref    string
	arch   Architecture
	accept acceptance
}

// acceptance is which local images answer a request.
type acceptance uint8

const (
	// declaredOnly takes an image of the requested architecture.
	declaredOnly acceptance = iota
	// hostToo also takes one of the Docker daemon's architecture.
	hostToo
)

// EnsureImage makes ref present for arch: a local image of that
// architecture is used as is (local tags first, so `docker build -t
// <ImageUri>` works), anything else is pulled for the architecture's
// platform. Concurrent calls for one image share a single pull, which
// reports progress to the caller that started it until that caller
// returns; each caller stops waiting when its own ctx ends, and the pull
// is cancelled once no caller waits for it. progress is never called
// after EnsureImage returns. Nothing is ever pulled from Amazon ECR: an
// ECR reference not present for arch fails with *ECRImageError. An image
// built locally (no repository digest) that is present only for another
// architecture fails with *ImageArchitectureError rather than being
// replaced by a pull. A failed pull is a *PullError.
func (l *Launcher) EnsureImage(ctx context.Context, ref string, arch Architecture, progress func(docker.Progress)) (Image, error) {
	return l.shareImage(ctx, imageKey{ref: ref, arch: arch, accept: declaredOnly}, progress)
}

// EnsureImageOrHost is EnsureImage for lambda.architecture: host: a local
// image for the Docker daemon's own architecture is used as is where
// EnsureImage would refuse it or pull declared's platform over it, so the
// returned Image's Architecture, not declared, is what a container of it
// runs. With no local image declared's platform is pulled, and a local
// image for neither architecture is answered as EnsureImage answers it.
func (l *Launcher) EnsureImageOrHost(ctx context.Context, ref string, declared Architecture, progress func(docker.Progress)) (Image, error) {
	return l.shareImage(ctx, imageKey{ref: ref, arch: declared, accept: hostToo}, progress)
}

func (l *Launcher) shareImage(ctx context.Context, key imageKey, progress func(docker.Progress)) (Image, error) {
	return doReporting(ctx, &l.pulls, key, progress, func(ctx context.Context, report func(docker.Progress)) (Image, error) {
		return l.ensureImage(ctx, key, report)
	})
}

func (l *Launcher) ensureImage(ctx context.Context, key imageKey, progress func(docker.Progress)) (Image, error) {
	ref, arch := key.ref, key.arch
	img, err := l.client.ImageInspect(ctx, ref)
	switch {
	case err != nil && !docker.IsNotFound(err):
		return Image{}, err
	case err != nil && isECR(ref):
		return Image{}, &ECRImageError{Ref: ref}
	case err == nil:
		usable, err := l.accepts(ctx, key, img)
		if err != nil {
			return Image{}, err
		}
		if usable {
			return present(ref, arch, img), nil
		}
		if isECR(ref) {
			return Image{}, &ECRImageError{Ref: ref, LocalArchitecture: img.Architecture}
		}
		if len(img.RepoDigests) == 0 {
			return Image{}, &ImageArchitectureError{Ref: ref, Declared: arch, Present: img.Architecture}
		}
	}
	if err := l.client.ImagePull(ctx, ref, arch.Platform(), progress); err != nil {
		return Image{}, &PullError{Ref: ref, Platform: arch.Platform(), Err: err}
	}
	img, err = l.client.ImageInspect(ctx, ref)
	if err != nil {
		return Image{}, &PullError{Ref: ref, Platform: arch.Platform(), Err: err}
	}
	return present(ref, arch, img), nil
}

// accepts reports whether the local image img answers key.
func (l *Launcher) accepts(ctx context.Context, key imageKey, img docker.Image) (bool, error) {
	got, known := machineArchitecture(img.Architecture)
	switch {
	case !known:
		return false, nil
	case got == key.arch:
		return true, nil
	case key.accept == declaredOnly:
		return false, nil
	}
	info, err := l.client.Info(ctx)
	if err != nil {
		return false, fmt.Errorf("image %s is present locally only for %s, and reading the Docker daemon's architecture to decide whether it can run there failed: %w", key.ref, img.Architecture, err)
	}
	host, known := machineArchitecture(info.Architecture)
	return known && got == host, nil
}

// present describes img, present under ref: for its own architecture, or
// for asked where the daemon reports none Lambda has.
func present(ref string, asked Architecture, img docker.Image) Image {
	arch, known := machineArchitecture(img.Architecture)
	if !known {
		arch = asked
	}
	repo := Repository(ref)
	for _, rd := range img.RepoDigests {
		if r, d, ok := strings.Cut(rd, "@"); ok && r == repo {
			return Image{Ref: ref, Digest: d, Kind: RepositoryDigest, Architecture: arch}
		}
	}
	return Image{Ref: ref, Digest: img.ID, Kind: ImageID, Architecture: arch}
}

// Repository strips the tag and digest from an image reference, the part
// a repository digest is paired with (repo@sha256:...). A registry port is
// not a tag.
func Repository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	nameStart := strings.LastIndex(ref, "/") + 1
	if i := strings.LastIndex(ref[nameStart:], ":"); i >= 0 {
		return ref[:nameStart+i]
	}
	return ref
}

// isECR reports whether ref names a private Amazon ECR registry:
// <account>.dkr.ecr.<region>.amazonaws.com[.cn]/...
func isECR(ref string) bool {
	host, _, ok := strings.Cut(ref, "/")
	if !ok {
		return false
	}
	return strings.Contains(host, ".dkr.ecr.") && (strings.HasSuffix(host, ".amazonaws.com") || strings.HasSuffix(host, ".amazonaws.com.cn"))
}
