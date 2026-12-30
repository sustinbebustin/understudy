package ecr_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
)

// tagsOf lists the tags of the repository name as "key=value".
func (h *harness) tagsOf(name string) []string {
	h.Helper()
	out := must(h, ecrapi.OpListTagsForResource, &ecrapi.ListTagsForResourceInput{ResourceArn: arnPrefix + name})
	tags := make([]string, 0, len(out.Tags))
	for _, t := range out.Tags {
		tags = append(tags, t.Key+"="+t.Value)
	}
	return tags
}

func wire(kv ...string) []ecrapi.Tag {
	out := make([]ecrapi.Tag, 0, len(kv))
	for _, s := range kv {
		k, v, _ := strings.Cut(s, "=")
		out = append(out, ecrapi.Tag{Key: k, Value: v})
	}
	return out
}

// TagResource adds tags and leaves the others alone, and UntagResource
// removes keys (ecr.md 4). Two answers here are inferred, not AWS's word
// (ECR-05): a key sent again takes the last value, and UntagResource ignores
// a key the repository does not carry.
func TestTags(t *testing.T) {
	run(t, func(h *harness) {
		must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: "team/app", Tags: wire("env=dev", "owner=a")})
		h.wantTags("team/app", "env=dev", "owner=a")

		must(h, ecrapi.OpTagResource, &ecrapi.TagResourceInput{ResourceArn: arnPrefix + "team/app", Tags: wire("env=prod", "tier=", "tier=1")})
		h.wantTags("team/app", "env=prod", "owner=a", "tier=1")

		must(h, ecrapi.OpUntagResource, &ecrapi.UntagResourceInput{ResourceArn: arnPrefix + "team/app", TagKeys: []string{"env", "none"}})
		h.wantTags("team/app", "owner=a", "tier=1")

		h.create("bare")
		h.wantTags("bare")
	})
}

func (h *harness) wantTags(name string, want ...string) {
	h.Helper()
	if got := h.tagsOf(name); !slices.Equal(got, want) {
		h.Errorf("tags of %s = %v, want %v", name, got, want)
	}
}

// A repository carries at most 50 tags, a key 128 characters and a value
// 256 (ecr.md 4); a refused call changes nothing. AWS states no lower limit:
// that an empty key is refused is inferred (ecr.md 4, ECR-05).
func TestTagLimits(t *testing.T) {
	run(t, func(h *harness) {
		fifty := make([]string, 50)
		for i := range fifty {
			fifty[i] = fmt.Sprintf("k%02d=v", i)
		}
		must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: "full", Tags: wire(fifty...)})
		tag := func(kv string) *ecrapi.TagResourceInput {
			return &ecrapi.TagResourceInput{ResourceArn: arnPrefix + "full", Tags: wire(kv)}
		}
		wantError(h, "a 51st tag", errOf(call(h, ecrapi.OpTagResource, tag("extra=v"))), ecrapi.IdentityTooManyTagsException(), "")
		must(h, ecrapi.OpTagResource, tag("k00=changed"))
		h.wantTags("full", append([]string{"k00=changed"}, fifty[1:]...)...)

		h.create("app")
		long := func(key, value int) []ecrapi.Tag {
			return []ecrapi.Tag{{Key: strings.Repeat("k", key), Value: strings.Repeat("é", value)}}
		}
		app := arnPrefix + "app"
		must(h, ecrapi.OpTagResource, &ecrapi.TagResourceInput{ResourceArn: app, Tags: long(128, 256)})
		invalid := ecrapi.IdentityInvalidTagParameterException()
		for what, tags := range map[string][]ecrapi.Tag{
			"a 129-character key": long(129, 1), "a 257-character value": long(1, 257), "an empty key": long(0, 1),
		} {
			wantError(h, "TagResource with "+what, errOf(call(h, ecrapi.OpTagResource, &ecrapi.TagResourceInput{ResourceArn: app, Tags: tags})), invalid, "")
			wantError(h, "CreateRepository with "+what, errOf(call(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: "new", Tags: tags})), invalid, "")
		}
		wantError(h, "CreateRepository with 51 tags",
			errOf(call(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RepositoryName: "new", Tags: append(wire(fifty...), wire("extra=v")...)})),
			ecrapi.IdentityTooManyTagsException(), "")
		if got := h.names(); !slices.Equal(got, []string{"app", "full"}) {
			h.Errorf("refused creates left %v", got)
		}
	})
}

// The tag operations take a repository's ARN, of the caller's account or
// another: a missing repository is not found. That an ARN of anything else
// is an invalid parameter, and that the account in the ARN picks the
// registry, are inferred (ecr.md 4, ECR-05).
func TestTagTarget(t *testing.T) {
	run(t, func(h *harness) {
		list := func(arn string) *ecrapi.ListTagsForResourceInput {
			return &ecrapi.ListTagsForResourceInput{ResourceArn: arn}
		}
		wantError(h, "ListTagsForResource of a missing repository", errOf(call(h, ecrapi.OpListTagsForResource, list(arnPrefix+"gone"))),
			ecrapi.IdentityRepositoryNotFoundException(), "The repository with name 'gone' does not exist in the registry with id '000000000000'")
		wantError(h, "TagResource of a missing repository",
			errOf(call(h, ecrapi.OpTagResource, &ecrapi.TagResourceInput{ResourceArn: arnPrefix + "gone", Tags: wire("a=b")})),
			ecrapi.IdentityRepositoryNotFoundException(), "")
		wantError(h, "UntagResource of a missing repository",
			errOf(call(h, ecrapi.OpUntagResource, &ecrapi.UntagResourceInput{ResourceArn: arnPrefix + "gone", TagKeys: []string{"a"}})),
			ecrapi.IdentityRepositoryNotFoundException(), "")
		h.create("app")

		// Another account's ARN names the repository in that account's
		// registry, not the caller's of the same name.
		const other = "arn:aws:ecr:us-east-1:123456789012:repository/app"
		wantError(h, "ListTagsForResource of a repository another account does not have", errOf(call(h, ecrapi.OpListTagsForResource, list(other))),
			ecrapi.IdentityRepositoryNotFoundException(), "The repository with name 'app' does not exist in the registry with id '123456789012'")
		must(h, ecrapi.OpCreateRepository, &ecrapi.CreateRepositoryInput{RegistryId: new("123456789012"), RepositoryName: "app"})
		must(h, ecrapi.OpTagResource, &ecrapi.TagResourceInput{ResourceArn: other, Tags: wire("env=prod", "tier=1")})
		must(h, ecrapi.OpUntagResource, &ecrapi.UntagResourceInput{ResourceArn: other, TagKeys: []string{"tier"}})
		if got := must(h, ecrapi.OpListTagsForResource, list(other)).Tags; !slices.Equal(got, wire("env=prod")) {
			h.Errorf("tags of the other account's repository = %+v, want env=prod", got)
		}
		h.wantTags("app")

		for _, arn := range []string{
			"app", "arn:aws:sqs:us-east-1:000000000000:app", "arn:aws:ecr:us-east-1:000000000000:app", arnPrefix,
			"arn:aws:ecr:eu-west-1:000000000000:repository/app",
		} {
			wantError(h, "ListTagsForResource "+arn, errOf(call(h, ecrapi.OpListTagsForResource, list(arn))), ecrapi.IdentityInvalidParameterException(), "")
		}
	})
}
