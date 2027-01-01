package kms

import (
	"context"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/kmsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// resolvedFirst is the coverage note of the operations that accept an
// alias: the key behind it is known only once KMS resolved it, so the call
// is authorized then, and an alias or key that does not exist answers
// NotFoundException before authorization, as IAM-ENF-14 recorded for
// DescribeKey on a missing key id; the other operations and an alias
// follow it by inference (iam-enforcement-surfaces.md 5.3).
const resolvedFirst = "under iam.enforce, an alias or key that does not exist answers NotFoundException before authorization (resolve-first); " +
	"recorded for DescribeKey on a key id, inferred for the other operations and for an alias (kms.enforce.missing-resource.by-name)"

// keyIDResolvedFirst is the coverage note of the operations that take a
// key id or key ARN only (keyNamed): the key is known from the reference,
// so a key that exists is authorized on its ARN at step 8, and one that
// does not answers NotFoundException before authorization, following
// DescribeKey's recording by inference (IAM-ENF-14,
// iam-enforcement-surfaces.md 5.3).
const keyIDResolvedFirst = "under iam.enforce, a key that does not exist answers NotFoundException before authorization (resolve-first); " +
	"recorded for DescribeKey, inferred for this operation (kms.enforce.missing-resource.by-name)"

// keyIDPartial is the coverage of a key-id-only operation that is
// otherwise fully implemented.
func keyIDPartial() registry.Partial { return registry.Partial{Note: keyIDResolvedFirst} }

// declareAuthorization states what each KMS operation is authorized on
// (iam-evaluation.md 2.1, 4): an operation that takes a key id or key ARN
// only is asked about that key at step 8, once a key that does not exist
// answered NotFoundException (kernel.ResolveFirst); one that also takes an
// alias is asked about the key the alias names once KMS resolved it
// (kernel.AuthorizedAfterResolve), Decrypt and ReEncrypt also about the key
// the ciphertext names; an alias operation about the alias and its keys. An
// operation whose use creates an AWS managed key is asked about that key
// from the first use on (usedKeysOf). It runs after the bind sites, whose
// bindings it extends.
func (s *Service) declareAuthorization(b *kernel.Binder) {
	kernel.Declare(b, kmsapi.OpDescribeKey, keyResolved(s, s.usedKeysOf, func(in *kmsapi.DescribeKeyInput) *string { return &in.KeyId })...)
	kernel.Declare(b, kmsapi.OpEncrypt, keyResolved(s, s.usedKeysOf, func(in *kmsapi.EncryptInput) *string { return &in.KeyId })...)
	kernel.Declare(b, kmsapi.OpDecrypt, keyResolved(s, s.keysOf, func(in *kmsapi.DecryptInput) *string { return in.KeyId })...)
	kernel.Declare(b, kmsapi.OpReEncrypt, keyResolved(s, s.usedKeysOf, func(in *kmsapi.ReEncryptInput) *string { return &in.DestinationKeyId })...)
	// ReEncrypt needs kms:ReEncryptFrom on the key that sealed the
	// ciphertext and kms:ReEncryptTo on the destination key, each on its
	// own key, never crossed (iam-enforcement-surfaces.md 10.2, 12.6; the
	// ReEncrypt API reference, Required permissions).
	kernel.Declare(b, kmsapi.OpReEncrypt,
		kernel.WithActions(func(*kernel.Call, *kmsapi.ReEncryptInput) []registry.IAMAction {
			return []registry.IAMAction{{Prefix: "kms", Name: "ReEncryptTo"}}
		}),
		kernel.WithResourcesFor([]registry.IAMAction{{Prefix: "kms", Name: "ReEncryptFrom"}}, func(c *kernel.Call, in *kmsapi.ReEncryptInput) []aws.ARN {
			return s.sealedBy(c, in.CiphertextBlob)
		}),
		kernel.WithResourcesFor([]registry.IAMAction{{Prefix: "kms", Name: "ReEncryptTo"}}, func(c *kernel.Call, in *kmsapi.ReEncryptInput) []aws.ARN {
			return s.usedKeysOf(c, in.DestinationKeyId)
		}))
	kernel.Declare(b, kmsapi.OpGenerateDataKey, keyResolved(s, s.usedKeysOf, func(in *kmsapi.GenerateDataKeyInput) *string { return &in.KeyId })...)
	kernel.Declare(b, kmsapi.OpGenerateDataKeyWithoutPlaintext, keyResolved(s, s.usedKeysOf, func(in *kmsapi.GenerateDataKeyWithoutPlaintextInput) *string { return &in.KeyId })...)

	kernel.Declare(b, kmsapi.OpUpdateKeyDescription, keyNamed(s, func(in *kmsapi.UpdateKeyDescriptionInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpEnableKey, keyNamed(s, func(in *kmsapi.EnableKeyInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpDisableKey, keyNamed(s, func(in *kmsapi.DisableKeyInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpScheduleKeyDeletion, keyNamed(s, func(in *kmsapi.ScheduleKeyDeletionInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpCancelKeyDeletion, keyNamed(s, func(in *kmsapi.CancelKeyDeletionInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpEnableKeyRotation, keyNamed(s, func(in *kmsapi.EnableKeyRotationInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpDisableKeyRotation, keyNamed(s, func(in *kmsapi.DisableKeyRotationInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpGetKeyRotationStatus, keyNamed(s, func(in *kmsapi.GetKeyRotationStatusInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpGetKeyPolicy, keyNamed(s, func(in *kmsapi.GetKeyPolicyInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpPutKeyPolicy, keyNamed(s, func(in *kmsapi.PutKeyPolicyInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpListKeyPolicies, keyNamed(s, func(in *kmsapi.ListKeyPoliciesInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpTagResource, keyNamed(s, func(in *kmsapi.TagResourceInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpUntagResource, keyNamed(s, func(in *kmsapi.UntagResourceInput) string { return in.KeyId }))
	kernel.Declare(b, kmsapi.OpListResourceTags, keyNamed(s, func(in *kmsapi.ListResourceTagsInput) string { return in.KeyId }))

	// An alias operation needs its action on the alias and on each key it
	// names: the target, and for UpdateAlias and DeleteAlias the key the
	// alias names now (the KMS API reference, Cross-account use and
	// Required permissions of each).
	kernel.Declare(b, kmsapi.OpCreateAlias, kernel.WithResources(func(c *kernel.Call, in *kmsapi.CreateAliasInput) []aws.ARN {
		return append([]aws.ARN{aliasARN(c.Scope(), in.AliasName)}, s.keysOf(c, in.TargetKeyId)...)
	}))
	kernel.Declare(b, kmsapi.OpUpdateAlias, kernel.WithResources(func(c *kernel.Call, in *kmsapi.UpdateAliasInput) []aws.ARN {
		out := []aws.ARN{aliasARN(c.Scope(), in.AliasName)}
		out = append(out, s.keysOf(c, in.AliasName)...)
		return append(out, s.keysOf(c, in.TargetKeyId)...)
	}))
	kernel.Declare(b, kmsapi.OpDeleteAlias, kernel.WithResources(func(c *kernel.Call, in *kmsapi.DeleteAliasInput) []aws.ARN {
		return append([]aws.ARN{aliasARN(c.Scope(), in.AliasName)}, s.keysOf(c, in.AliasName)...)
	}))
}

// keyNamed asks at step 8 about the key a key id or key ARN names, known
// from the reference itself; a reference that is neither names nothing,
// and the handler answers it. A key that does not exist answers
// NotFoundException before authorization (keyIDResolvedFirst).
func keyNamed[In any](s *Service, id func(*In) string) kernel.BindOption {
	// named is the key the reference names; the options share no state, so
	// each parses it.
	named := func(c *kernel.Call, in *In) (keyByID, bool) {
		r, err := parseKeyID(c, id(in))
		return r, err == nil
	}
	return kernel.BindOptions(
		kernel.WithResources(func(c *kernel.Call, in *In) []aws.ARN {
			if r, ok := named(c, in); ok {
				return []aws.ARN{keyARN(r.in, r.id)}
			}
			return nil
		}),
		kernel.ResolveFirst(func(_ context.Context, c *kernel.Call, in *In) *awserr.Error {
			if r, ok := named(c, in); ok {
				_, err := lookup(s, r)
				return err
			}
			return nil
		}))
}

// keyResolved authorizes an operation on the key a key id, key ARN, alias
// name or alias ARN names once KMS resolved it, as resolve (keysOf or
// usedKeysOf) reads it; the key an alias names is read before the handler,
// and a reference to nothing names no key, so the handler answers it before
// anything is asked. These are the operations a service calls for its
// caller, whose use of the service's AWS managed key that key's policy
// grants (managedKeyGrants).
func keyResolved[In any](s *Service, resolve func(*kernel.Call, string) []aws.ARN, id func(*In) *string) []kernel.BindOption {
	return []kernel.BindOption{
		kernel.WithResources(func(c *kernel.Call, in *In) []aws.ARN {
			if ref := id(in); ref != nil {
				return resolve(c, *ref)
			}
			return nil
		}),
		kernel.AuthorizedAfterResolve(),
		kernel.GrantedByResource(s.managedKeyGrants),
	}
}

// managedKeyGrants reports a call that a service forwards for its caller on
// that service's own AWS managed key, whose policy grants the account's
// principals through the service alone (managedKey.policy), so an identity
// policy need not (iam-evaluation.md 4.3). The DescribeKey CloudWatch Logs
// forwards on aws/s3 is not one: the key's policy leaves it to the caller's
// identity policies. Nor is a call for another account's principal, which
// the policy's kms:CallerAccount leaves out, or the call SQS forwards for a
// delivery: the policy grants no service principal
// (iam-enforcement-surfaces.md 7.1).
func (s *Service) managedKeyGrants(c *kernel.Call, key aws.ARN) bool {
	if _, delivery := c.ForwardedDelivery(); delivery {
		return false
	}
	forwarder, forwarded := c.ForwardedBy()
	id, isKey := strings.CutPrefix(key.Resource, "key/")
	scope, serr := aws.ScopeOf(key)
	if !forwarded || !isKey || serr != nil {
		return false
	}
	if account, ok := identity.AccountOf(c.Principal()); !ok || account != scope.Account {
		return false
	}
	m, managed := s.managedKeyOf(scope, id)
	return managed && m.service() == forwarder.SigningName
}

// managedKeyOf returns which AWS managed key the key id of scope is: one an
// alias/aws/ alias names, or one a first use named and has not created, as
// when it was refused.
func (s *Service) managedKeyOf(scope aws.Scope, id string) (managedKey, bool) {
	m, ok := store.View2(s.cells, scope, func(st *State) (managedKey, bool) {
		for _, m := range managedKeys() {
			if a, ok := st.Aliases[m.alias]; ok && a.KeyID == id {
				return m, true
			}
		}
		return managedKey{}, false
	})
	if ok {
		return m, true
	}
	return s.managed.key(scope, id)
}

// sealedBy is the key a ciphertext blob names as its sealer; none for
// bytes that are not a blob understudy wrote, which the handler refuses.
func (s *Service) sealedBy(c *kernel.Call, blob []byte) []aws.ARN {
	env, ok := parseBlob(blob)
	if !ok {
		return nil
	}
	return s.keysOf(c, env.keyARN)
}

// keysOf is the key a key id, key ARN, alias name or alias ARN names: the
// key's ARN, read from the state for an alias; none for an alias that names
// no key or a reference KMS refuses.
func (s *Service) keysOf(c *kernel.Call, ref string) []aws.ARN {
	r, err := parseKeyRef(c, ref, keyOrAlias)
	if err != nil {
		return nil
	}
	switch r := r.(type) {
	case keyByID:
		return []aws.ARN{keyARN(r.in, r.id)}
	case keyByAlias:
		k, err := lookup(s, r)
		if err != nil {
			return nil
		}
		return []aws.ARN{keyARN(r.in, k.ID)}
	}
	return nil
}
