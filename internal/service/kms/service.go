package kms

import (
	"github.com/sustinbebustin/understudy/internal/api/kmsapi"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/store"
)

// TimerKeyDeletion fires when a key's waiting period ends; the key and its
// aliases are then deleted. Its timer key ID is the key ARN.
const TimerKeyDeletion kernel.TimerKind = "kms.key-deletion"

// Service is AWS KMS: one state cell per account and region.
type Service struct {
	k     *kernel.Kernel
	ids   *ids.Source
	cells *store.Partitioned[aws.Scope, State]
	// managed holds the ids of the AWS managed keys first uses named.
	managed *managedIDs
	// deletion is TimerKeyDeletion as registered with the kernel.
	deletion kernel.HandledKind
}

// New binds the KMS operations understudy implements and registers the
// deletion timer. Every other KMS operation stays unbound and answers 501.
func New(d kernel.ServiceDeps, _ Options) *Service {
	s := &Service{
		k:       d.Kernel,
		ids:     d.IDs,
		cells:   store.NewPartitioned(d.Kernel.Gate(), stateCodec(), newState),
		managed: newManagedIDs(d.IDs),
	}
	s.deletion = d.Kernel.Timers().Handle(TimerKeyDeletion, s.onDeletion)
	b := kmsapi.NewBinder(d.Binder)
	s.bindKeys(b)
	s.bindPolicies(b)
	s.bindRotation(b)
	s.bindAliases(b)
	s.bindTags(b)
	s.bindCrypto(b)
	s.declareAuthorization(d.Binder)
	return s
}

// Switches lists the service's fidelity switches: its own, its denial
// status (iam-enforcement-surfaces.md 12.8) and what limits a key policy's
// grant to a role and to "*" (iam-evaluation.md 4.3), which govern the
// operations that store a key policy, and the operations that answer a
// missing key or alias before authorization (resolvedFirst,
// keyIDResolvedFirst).
func (s *Service) Switches() []fidelity.Entry {
	return append([]fidelity.Entry{
		pendingCryptoError().Entry(), crossAccountManagementError().Entry(),
		authz.RecordedSwitch("kms.denial.status", "400", "3.2", "IAM-ENF-05", authz.SessionUnreplayed, s.k.Bindings().AuthorizedOps(kmsapi.Service())),
		authz.AccountIDPrincipalSwitch("kms", "IAM-EVAL-27", []string{"kms.CreateKey", "kms.PutKeyPolicy"}),
		// Every operation that names a key resolves first: the
		// key-id-only operations (keyNamed) through a ResolveFirst check
		// before step 8, the others once the handler resolved the key.
		authz.RecordedResolveFirstSwitch("kms.enforce.missing-resource.by-name",
			"DescribeKey on a missing key id answered NotFoundException",
			"the other operations it governs, and every one of them addressed by alias",
			s.k.Bindings().ResolvedFirstOps(kmsapi.Service())),
	}, authz.SwitchesOf("kms", []string{"kms.CreateKey", "kms.PutKeyPolicy"})...)
}

// crossAccountManagementError is the error a key management operation
// (one AWS documents with "Cross-account use: No") gets for another
// account's key ARN. AWS's answer is unrecorded; understudy answers the
// NotFoundException of a key the caller's account does not have. Each key
// management operation's API reference page carries the "Cross-account
// use: No" line; Ref names one of them. Ops are the operations whose key
// reference is ownAccount (keyref.go).
func crossAccountManagementError() fidelity.Switch[string] {
	return fidelity.Switch[string]{
		Name:  "kms.cross-account.management-error",
		Value: "NotFoundException",
		Label: evidence.Inferred,
		Ref:   "https://docs.aws.amazon.com/kms/latest/APIReference/API_GetKeyPolicy.html",
		Ops: []string{
			"kms.CancelKeyDeletion", "kms.DisableKey", "kms.DisableKeyRotation", "kms.EnableKey", "kms.EnableKeyRotation",
			"kms.GetKeyPolicy", "kms.ListAliases", "kms.ListKeyPolicies", "kms.ListResourceTags", "kms.PutKeyPolicy",
			"kms.ScheduleKeyDeletion", "kms.TagResource", "kms.UntagResource", "kms.UpdateKeyDescription",
		},
		Settles: fidelity.NoScenario{Reason: "unrecorded: no recording names another account's key"},
	}
}

// pendingCryptoError is the error a cryptographic operation gets from a key
// pending deletion: AWS's key-state page documents both
// KMSInvalidStateException and DisabledException with the pending text;
// kms/R15#02-pending-encrypt recorded the first.
func pendingCryptoError() fidelity.Switch[string] {
	return fidelity.Switch[string]{
		Name:    "kms.pending-deletion.crypto-error",
		Value:   "KMSInvalidStateException",
		Label:   evidence.AWSRecorded,
		Ref:     "docs/research/iam-sts-kms.md#56-key-states-deletion-and-the-state-matrix",
		Ops:     []string{"kms.Encrypt", "kms.Decrypt", "kms.ReEncrypt", "kms.GenerateDataKey", "kms.GenerateDataKeyWithoutPlaintext"},
		Settles: fidelity.SettledBy{Step: fidelity.StepRef{Scenario: "kms/R15", Step: "02-pending-encrypt"}},
	}
}
