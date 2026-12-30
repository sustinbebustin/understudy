package ecr

import (
	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/protocol/jsonx"
	"github.com/sustinbebustin/understudy/internal/store"
)

// stateVersion is the schema version of State in snapshot sections.
const stateVersion = 1

// State is the registry of one account and region. Records are values: a
// handler copies a Repository out, changes the copy and stores it back, and
// replaces the slices it changes, so nothing read out of a cell aliases it.
type State struct {
	// Repositories are by name, which is unique in a registry (ecr.md 3.1).
	Repositories map[string]Repository `json:"repositories"`
}

func newState(aws.Scope) State { return State{Repositories: map[string]Repository{}} }

// IsZero reports a registry without repositories, which snapshots skip.
func (s *State) IsZero() bool { return len(s.Repositories) == 0 }

// Partitioned finds IsZero by a type assertion; this keeps a rename from
// silently dropping the skip.
var _ store.Zeroer = (*State)(nil)

// Repository is one repository. Its ARN and URI are derived, never stored.
type Repository struct {
	Name          string        `json:"name"`
	Created       clock.Instant `json:"created"`
	TagMutability tagMutability `json:"tagMutability"`
	ScanOnPush    bool          `json:"scanOnPush"`
	Encryption    encryption    `json:"encryption"`
	// Tags are in the order they were first set.
	Tags []Tag `json:"tags,omitempty"`
	// Policy and LifecyclePolicy are the documents as they were sent, nil
	// when the repository has none.
	Policy          *string `json:"policy,omitempty"`
	LifecyclePolicy *string `json:"lifecyclePolicy,omitempty"`
}

// tagMutability is whether an image tag can be overwritten, and the
// wildcard filters excluded from that (ecr.md 5).
type tagMutability struct {
	Setting    ecrapi.ImageTagMutability `json:"setting"`
	Exclusions []string                  `json:"exclusions,omitempty"`
}

// encryption is the encryption a repository was created with. No key is
// looked up and nothing is encrypted (ecr.md 11.1).
type encryption struct {
	Type   ecrapi.EncryptionType `json:"type"`
	KMSKey *string               `json:"kmsKey,omitempty"`
}

// Tag is one repository tag.
type Tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// repositoryARN is the ARN of the repository name in the registry of scope
// (ecr.md 2.2).
func repositoryARN(scope aws.Scope, name string) aws.ARN {
	return scope.ARN("ecr", repositoryResource+name)
}

// repositoryResource starts the resource part of a repository's ARN.
const repositoryResource = "repository/"

// repositoryURI is the name an image of the repository is pushed to and run
// by (ecr.md 2.2). Lambda resolves it in the local Docker image store.
func repositoryURI(scope aws.Scope, name string) string {
	return scope.Account.String() + ".dkr.ecr." + scope.Region.String() + ".amazonaws.com/" + name
}

// stateCodec is the snapshot codec of State.
func stateCodec() store.Codec {
	c := jsonx.NewCodec()
	return store.Codec{Marshal: c.Marshal, Unmarshal: c.Unmarshal}
}
