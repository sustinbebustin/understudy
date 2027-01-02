package kms_test

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/access"
	"github.com/sustinbebustin/understudy/internal/api/kmsapi"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

// question is one pair the kernel asked about, with the key policy an
// evaluator reads for it at that moment.
type question struct {
	pair   string
	key    aws.ARN
	policy authz.StoredPolicy
}

// keyGate is an Authorizer that answers verdict and keeps each question.
type keyGate struct {
	policies authz.StoredPolicyReader
	verdict  kernel.Verdict
	asked    []question
}

func (g *keyGate) Authorize(_ context.Context, _ *kernel.Call, q kernel.AuthzQuery) kernel.Verdict {
	for _, p := range q.Pairs {
		asked := question{pair: p.Action.String() + " *"}
		if on, ok := p.Resource.(kernel.ResourceARN); ok {
			asked.pair, asked.key = p.Action.String()+" "+on.ARN.String(), on.ARN
			asked.policy, _ = g.policies.StoredPolicy(on.ARN)
		}
		g.asked = append(g.asked, asked)
	}
	return g.verdict
}

func runKeyGated(t *testing.T, fn func(h *harness, g *keyGate)) {
	t.Helper()
	g := &keyGate{verdict: kernel.Allowed{}}
	run(t, func(h *harness) {
		g.policies = h.svc
		fn(h, g)
	}, kerneltest.Authorizer(g))
}

// firstUses are the calls that create the AWS managed key alias/aws/s3
// names, by the action each is authorized as, returning the call's error.
func firstUses(h *harness) map[string]func() bool {
	const alias = "alias/aws/s3"
	return map[string]func() bool{
		"kms:DescribeKey": func() bool {
			_, err := call(h, kmsapi.OpDescribeKey, &kmsapi.DescribeKeyInput{KeyId: alias})
			return err == nil
		},
		"kms:Encrypt": func() bool {
			_, err := call(h, kmsapi.OpEncrypt, &kmsapi.EncryptInput{KeyId: alias, Plaintext: []byte("x")})
			return err == nil
		},
		"kms:GenerateDataKey": func() bool {
			_, err := call(h, kmsapi.OpGenerateDataKey, &kmsapi.GenerateDataKeyInput{KeyId: alias, KeySpec: new(kmsapi.DataKeySpecAes256)})
			return err == nil
		},
		"kms:GenerateDataKeyWithoutPlaintext": func() bool {
			_, err := call(h, kmsapi.OpGenerateDataKeyWithoutPlaintext, &kmsapi.GenerateDataKeyWithoutPlaintextInput{KeyId: alias, KeySpec: new(kmsapi.DataKeySpecAes256)})
			return err == nil
		},
	}
}

// The first use of an alias/aws/<service> alias is authorized before the
// key exists, on the key it is about to create and against the policy that
// key gets, since "Every KMS key must have exactly one key policy"
// (iam-evaluation.md 4.1). A denied call creates no key (inferred,
// iam-sts-kms.md 5.4), and the next one names the same key, creates it and
// is access-recorded on it.
func TestFirstUseIsAuthorizedOnTheKeyItCreates(t *testing.T) {
	for _, action := range []string{"kms:DescribeKey", "kms:Encrypt", "kms:GenerateDataKey", "kms:GenerateDataKeyWithoutPlaintext"} {
		t.Run(action, func(t *testing.T) {
			runKeyGated(t, func(h *harness, g *keyGate) {
				use := firstUses(h)[action]
				g.verdict = kernel.Denied{Message: "denied"}
				if use() {
					h.Fatal("a denied first use succeeded")
				}
				if keys := h.svc.Resources(h.Scope); len(keys) != 0 {
					h.Errorf("a denied first use created %v", keys)
				}
				g.verdict = kernel.Allowed{}
				if !use() {
					h.Fatal("an allowed first use failed")
				}
				asked := slices.Clone(g.asked)

				created := h.describe("alias/aws/s3")
				want := action + " " + deref(created.Arn)
				if len(asked) != 2 || asked[0].pair != want || asked[1].pair != want {
					h.Fatalf("asked %+v; want %q for the denied and for the allowed first use", asked, want)
				}
				policy := deref(must(h, kmsapi.OpGetKeyPolicy, &kmsapi.GetKeyPolicyInput{KeyId: created.KeyId}).Policy)
				wantPolicy := authz.StoredPolicy{Owner: h.Scope.Account, Policy: authz.ReadStored(policy)}
				for _, q := range asked {
					if !reflect.DeepEqual(q.policy, wantPolicy) {
						h.Errorf("the policy read for the first use = %+v, want the created key's %+v", q.policy, wantPolicy)
					}
				}
				for _, u := range h.Access.Usage(access.Filter{Service: "kms"}) {
					if on, ok := u.Resource.(access.OnResource); !ok || on.ARN.String() != deref(created.Arn) {
						h.Errorf("%s is recorded on %+v, want %s", u.Action, u.Resource, deref(created.Arn))
					}
				}
			})
		})
	}
}

// A dry run verifies "that you have the necessary permissions to use AWS KMS
// keys" (iam-sts-kms.md 5.7), so it is authorized as the call without DryRun
// is, on a customer key and on the first use of an alias/aws/<service>
// alias; allowed or not, it creates no key.
func TestDryRunIsAuthorized(t *testing.T) {
	runKeyGated(t, func(h *harness, g *keyGate) {
		id := h.key()
		blob := must(h, kmsapi.OpEncrypt, &kmsapi.EncryptInput{KeyId: id, Plaintext: []byte("x")}).CiphertextBlob
		before := len(h.svc.Resources(h.Scope))
		dry := new(true)
		seals := func(keyID string) map[string]func() *awserr.Error {
			return map[string]func() *awserr.Error{
				"Encrypt": func() *awserr.Error {
					_, err := call(h, kmsapi.OpEncrypt, &kmsapi.EncryptInput{KeyId: keyID, Plaintext: []byte("x"), DryRun: dry})
					return err
				},
				"GenerateDataKey": func() *awserr.Error {
					_, err := call(h, kmsapi.OpGenerateDataKey, &kmsapi.GenerateDataKeyInput{KeyId: keyID, KeySpec: new(kmsapi.DataKeySpecAes256), DryRun: dry})
					return err
				},
				"GenerateDataKeyWithoutPlaintext": func() *awserr.Error {
					_, err := call(h, kmsapi.OpGenerateDataKeyWithoutPlaintext, &kmsapi.GenerateDataKeyWithoutPlaintextInput{KeyId: keyID, KeySpec: new(kmsapi.DataKeySpecAes256), DryRun: dry})
					return err
				},
				"ReEncrypt": func() *awserr.Error {
					_, err := call(h, kmsapi.OpReEncrypt, &kmsapi.ReEncryptInput{CiphertextBlob: blob, DestinationKeyId: keyID, DryRun: dry})
					return err
				},
			}
		}
		for on, calls := range map[string]map[string]func() *awserr.Error{
			"a customer key":        seals(id),
			"the managed key alias": seals("alias/aws/s3"),
			"the sealing key": {"Decrypt": func() *awserr.Error {
				_, err := call(h, kmsapi.OpDecrypt, &kmsapi.DecryptInput{CiphertextBlob: blob, DryRun: dry})
				return err
			}},
		} {
			for op, dryRun := range calls {
				g.verdict = kernel.Denied{Message: "denied"}
				if err := dryRun(); err == nil || err.ID != kmsapi.DenialError() || err.Message != "denied" {
					h.Errorf("a denied %s dry run on %s = %v, want the denial", op, on, err)
				}
				g.verdict = kernel.Allowed{}
				if err := dryRun(); err == nil || err.ID.JSONType != "DryRunOperationException" {
					h.Errorf("an allowed %s dry run on %s = %v, want DryRunOperationException", op, on, err)
				}
			}
		}
		if after := len(h.svc.Resources(h.Scope)); after != before {
			h.Errorf("the dry runs created %d keys, want none", after-before)
		}
	})
}

// ReEncrypt to an alias/aws/<service> alias on its first use asks
// kms:ReEncryptTo about the key it creates and kms:ReEncryptFrom about the
// key that sealed the ciphertext (iam-enforcement-surfaces.md 10.2).
func TestFirstUseByReEncryptAsksEachKey(t *testing.T) {
	runKeyGated(t, func(h *harness, g *keyGate) {
		source := h.key()
		blob := must(h, kmsapi.OpEncrypt, &kmsapi.EncryptInput{KeyId: source, Plaintext: []byte("x")}).CiphertextBlob
		g.asked = nil
		out := must(h, kmsapi.OpReEncrypt, &kmsapi.ReEncryptInput{CiphertextBlob: blob, DestinationKeyId: "alias/aws/s3"})
		got := make([]string, 0, len(g.asked))
		for _, q := range g.asked {
			got = append(got, q.pair)
		}
		slices.Sort(got)
		if want := []string{"kms:ReEncryptFrom " + keyARN(source), "kms:ReEncryptTo " + deref(out.KeyId)}; !slices.Equal(got, want) {
			h.Errorf("ReEncrypt asked %v, want %v", got, want)
		}
	})
}

// An operation that only looks an alias/aws/<service> alias up never
// creates its key, so before the first use it is asked about no key.
func TestLookupsNameNoKeyBeforeTheFirstUse(t *testing.T) {
	runKeyGated(t, func(h *harness, g *keyGate) {
		source := h.key()
		blob := must(h, kmsapi.OpEncrypt, &kmsapi.EncryptInput{KeyId: source, Plaintext: []byte("x")}).CiphertextBlob
		g.asked = nil
		for name, look := range map[string]func() bool{
			"Decrypt": func() bool {
				_, err := call(h, kmsapi.OpDecrypt, &kmsapi.DecryptInput{CiphertextBlob: blob, KeyId: new("alias/aws/s3")})
				return err == nil
			},
			"UpdateAlias": func() bool {
				_, err := call(h, kmsapi.OpUpdateAlias, &kmsapi.UpdateAliasInput{AliasName: "alias/aws/s3", TargetKeyId: source})
				return err == nil
			},
			"DeleteAlias": func() bool {
				_, err := call(h, kmsapi.OpDeleteAlias, &kmsapi.DeleteAliasInput{AliasName: "alias/aws/s3"})
				return err == nil
			},
		} {
			if look() {
				h.Errorf("%s of an alias without a key succeeded", name)
			}
		}
		for _, q := range g.asked {
			if q.policy.Policy != nil && q.key.String() != keyARN(source) {
				h.Errorf("asked %s, want no question on a key alias/aws/s3 does not name yet", q.pair)
			}
		}
	})
}

// A reset or a snapshot load forgets the key a refused first use named:
// the load may move the seeded id stream back over that id (ADR 0018), so
// keeping it could give two keys one id.
func TestResetAndImportForgetTheKeyOfARefusedFirstUse(t *testing.T) {
	for name, forget := range map[string]func(h *harness){
		"reset": func(h *harness) { h.svc.Reset(kernel.ResetScope{}) },
		"import": func(h *harness) {
			if err := h.svc.Import(nil); err != nil {
				h.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			runKeyGated(t, func(h *harness, g *keyGate) {
				g.verdict = kernel.Denied{Message: "denied"}
				firstUses(h)["kms:Encrypt"]()
				if len(g.asked) != 1 || g.asked[0].policy.Policy == nil {
					h.Fatalf("asked %+v, want one question on a key with a policy", g.asked)
				}
				forget(h)
				if got, ok := h.svc.StoredPolicy(g.asked[0].key); ok {
					h.Errorf("StoredPolicy(%s) after the %s = %+v, want none", g.asked[0].key, name, got)
				}
			})
		})
	}
}
