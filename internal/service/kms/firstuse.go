package kms

import (
	"maps"
	"sync"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// createdOnFirstUse is the coverage note of the operations whose first use
// of an alias/aws/<service> alias creates the AWS managed key it names
// (keyFor).
const createdOnFirstUse = "the first use of an alias/aws/<service> alias, which creates that AWS managed key, is authorized and recorded on the key it creates; " +
	"a refused first use creates no key, and whether AWS creates one before it authorizes the call is unknown (iam-sts-kms.md 5.4)"

// managedIDs holds the key id of each AWS managed key a first use has
// named, before the key exists: the call is authorized on the key's ARN,
// against the policy the key will have, and only an allowed call creates
// it. An id stays after its key is created, so a call that looked the alias
// up just before a concurrent first use created the key still names that
// key.
//
// The ids are not saved: a snapshot holds the keys that exist, and the next
// first use after a load draws a new id.
type managedIDs struct {
	source *ids.Source

	// mu is taken inside a cell's lock (mint); nothing is locked under it
	// but the id source.
	mu    sync.Mutex
	drawn map[managedAlias]string
}

// managedAlias is a predefined alias/aws/ alias of one account and region.
type managedAlias struct {
	in   aws.Scope
	name string
}

func newManagedIDs(source *ids.Source) *managedIDs {
	return &managedIDs{source: source, drawn: map[managedAlias]string{}}
}

// of returns the id of the key m names, drawing it the first time.
func (d *managedIDs) of(m mintRef) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	at := managedAlias{in: m.alias.in, name: m.alias.name}
	id, ok := d.drawn[at]
	if !ok {
		id = string(d.source.KMSKeyID())
		d.drawn[at] = id
	}
	return id
}

// policy returns the policy the key id of scope will have, if id is one
// drawn for an AWS managed key.
func (d *managedIDs) policy(scope aws.Scope, id string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, m := range managedKeys() {
		if drawn, ok := d.drawn[managedAlias{in: scope, name: m.alias}]; ok && drawn == id {
			return m.policy(scope), true
		}
	}
	return "", false
}

// forget drops the ids of the scopes covers accepts. A load may move the
// seeded id stream back over an id drawn before it (ADR 0018), and CreateKey
// would then draw that id again for another key.
func (d *managedIDs) forget(covers func(aws.Scope) bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	maps.DeleteFunc(d.drawn, func(at managedAlias, _ string) bool { return covers(at.in) })
}

// usedKeysOf is keysOf for an operation whose use of an alias/aws/<service>
// alias creates the key: before the first use it names the key that use
// will create.
func (s *Service) usedKeysOf(c *kernel.Call, ref string) []aws.ARN {
	if keys := s.keysOf(c, ref); len(keys) > 0 {
		return keys
	}
	r, err := parseKeyRef(c, ref, keyOrAlias)
	if err != nil {
		return nil
	}
	m, ok := mintable(r, c.Scope())
	if !ok {
		return nil
	}
	return []aws.ARN{keyARN(m.alias.in, s.managed.of(m))}
}
