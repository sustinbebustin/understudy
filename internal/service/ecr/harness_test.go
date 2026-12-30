package ecr_test

import (
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/ecr"
)

// The harness runs as account 000000000000 in us-east-1, so these are the
// ARN and URI prefixes of its repositories (ecr.md 2.2).
const (
	arnPrefix = "arn:aws:ecr:us-east-1:000000000000:repository/"
	uriPrefix = "000000000000.dkr.ecr.us-east-1.amazonaws.com/"
)

// harness is a kernel with ECR and nothing else.
type harness struct {
	*kerneltest.K
	svc *ecr.Service
}

func run(t *testing.T, fn func(h *harness), opts ...kerneltest.Option) {
	t.Helper()
	kerneltest.Run(t, func(k *kerneltest.K) {
		fn(&harness{K: k, svc: ecr.New(k.Deps(ecrapi.Service()), ecr.Options{})})
	}, append([]kerneltest.Option{kerneltest.Services(ecrapi.Service())}, opts...)...)
}

func call[In, Out any](h *harness, op kernel.Op[In, Out], in *In) (*Out, *awserr.Error) {
	return h.Invoke(h.Context(), op, in)
}

func must[In, Out any](h *harness, op kernel.Op[In, Out], in *In) *Out {
	h.Helper()
	out, err := call(h, op, in)
	if err != nil {
		h.Fatalf("%s = %s (%d): %q", op.Descriptor().ID.Name, err.ID.Shape, err.ID.Status, err.Message)
	}
	return out
}

func errOf[Out any](_ *Out, err *awserr.Error) *awserr.Error { return err }

// wantError fails unless err has identity id and, when message is not
// empty, exactly that message.
func wantError(h *harness, what string, err *awserr.Error, id awserr.Identity, message string) {
	h.Helper()
	switch {
	case err == nil:
		h.Errorf("%s succeeded, want %s", what, id.Shape)
	case err.ID != id:
		h.Errorf("%s = %s (%d) %q, want %s (%d)", what, err.ID.Shape, err.ID.Status, err.Message, id.Shape, id.Status)
	case message != "" && err.Message != message:
		h.Errorf("%s said %q, want %q", what, err.Message, message)
	}
}

func val[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// create makes a repository with nothing but a name.
func (h *harness) create(name string) ecrapi.Repository {
	h.Helper()
	return val(must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: name}).Repository)
}

// describe reads one repository by name.
func (h *harness) describe(name string) ecrapi.Repository {
	h.Helper()
	out := must(h, ecrapi.OpDescribeRepositories, &ecrapi.DescribeRepositoriesInput{RepositoryNames: []string{name}})
	if len(out.Repositories) != 1 {
		h.Fatalf("DescribeRepositories %s = %d repositories, want 1", name, len(out.Repositories))
	}
	return out.Repositories[0]
}

// names lists every repository of the registry by name.
func (h *harness) names() []string {
	h.Helper()
	return namesOf(must(h, ecrapi.OpDescribeRepositories, &ecrapi.DescribeRepositoriesInput{}).Repositories)
}

func namesOf(repos []ecrapi.Repository) []string {
	out := make([]string, 0, len(repos))
	for _, r := range repos {
		out = append(out, val(r.RepositoryName))
	}
	return out
}
