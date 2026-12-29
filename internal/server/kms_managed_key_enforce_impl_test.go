package server_test

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// Under iam.enforce=enforce an AWS managed key serves every principal of
// its account that calls through its service, with no kms permission of its
// own. The outcome is recorded for alias/aws/ssm with a role allowed only
// ssm:PutParameter and ssm:GetParameter (testdata/parity/ssm/SSM-22/
// 08a-default-key-put.json, 08b-default-key-get.json, 2026-11-03);
// documented for Secrets Manager ("Allow users in the account to use the
// KMS key for cryptographic operations only when the request comes from
// Secrets Manager on their behalf") and SQS ("permissions for all
// principals in the account (that are authorized to use Amazon SQS)"), and
// inferred for S3, whose managed key AWS documents no policy for
// (iam-evaluation.md 4.3, iam-sts-kms.md 5.4).

// allowOnly is an identity policy allowing action on every resource, with
// extra statements appended.
func allowOnly(action, extra string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"` + action + `","Resource":"*"}` + extra + `]}`
}

// createDB is a CreateSecret body for the secret db under the managed key.
const createDB = `{"Name":"db","SecretString":"s3cr3t","ClientRequestToken":"00000000-0000-0000-0000-000000000001"}`

func secretsCall(t *testing.T, s signer, endpoint, op, body string) wire {
	t.Helper()
	return jsonCall(t, s, endpoint, "secretsmanager", "1.1", "secretsmanager."+op, body)
}

func putKMSObject(t *testing.T, s signer, endpoint, key string) wire {
	t.Helper()
	return s3Put(t, s, endpoint+"/managed-b/"+key, "hello", map[string]string{"X-Amz-Server-Side-Encryption": "aws:kms"})
}

func TestEnforceManagedKeyServesCallersOfItsService(t *testing.T) {
	type step struct {
		name string
		call func(t *testing.T, u signer, endpoint string) wire
	}
	send := func(t *testing.T, u signer, endpoint string) wire {
		t.Helper()
		return jsonCall(t, u, endpoint, "sqs", "1.0", "AmazonSQS.SendMessage", `{"QueueUrl":"`+endpoint+`/000000000000/managed-q","MessageBody":"x"}`)
	}
	for _, tc := range []struct {
		name, allow string
		setup       func(t *testing.T, endpoint string)
		steps       []step
	}{
		{"Secrets Manager", "secretsmanager:*", func(*testing.T, string) {}, []step{
			{"CreateSecret, the key's first use", func(t *testing.T, u signer, endpoint string) wire {
				t.Helper()
				return secretsCall(t, u, endpoint, "CreateSecret", createDB)
			}},
			{"GetSecretValue", func(t *testing.T, u signer, endpoint string) wire {
				t.Helper()
				return secretsCall(t, u, endpoint, "GetSecretValue", `{"SecretId":"db"}`)
			}},
		}},
		{"S3", "s3:*", func(t *testing.T, endpoint string) {
			t.Helper()
			if got := s3Call(t, dummy, http.MethodPut, endpoint+"/managed-b", ""); got.status != http.StatusOK {
				t.Fatalf("CreateBucket = %d %s", got.status, got.body)
			}
		}, []step{
			{"PutObject, the key's first use", func(t *testing.T, u signer, endpoint string) wire {
				t.Helper()
				return putKMSObject(t, u, endpoint, "a")
			}},
			{"PutObject", func(t *testing.T, u signer, endpoint string) wire {
				t.Helper()
				return putKMSObject(t, u, endpoint, "b")
			}},
			{"GetObject", func(t *testing.T, u signer, endpoint string) wire {
				t.Helper()
				return restGet(t, u, "s3", endpoint+"/managed-b/a")
			}},
		}},
		{"SQS", "sqs:*", func(t *testing.T, endpoint string) {
			t.Helper()
			mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"managed-q","Attributes":{"KmsMasterKeyId":"alias/aws/sqs"}}`)
		}, []step{{"SendMessage, the key's first use", send}, {"SendMessage", send}}},
		{"Parameter Store", "ssm:*", func(*testing.T, string) {}, []step{
			{"PutParameter, the key's first use", func(t *testing.T, u signer, endpoint string) wire {
				t.Helper()
				return ssmCall(t, u, endpoint, "PutParameter", `{"Name":"/managed/p","Type":"SecureString","Value":"s3cr3t"}`)
			}},
			{"GetParameter", func(t *testing.T, u signer, endpoint string) wire {
				t.Helper()
				return ssmCall(t, u, endpoint, "GetParameter", `{"Name":"/managed/p","WithDecryption":true}`)
			}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, endpoint, u := enforced(t, server.IAMEnforceEnforce)
			tc.setup(t, endpoint)
			putUserPolicy(t, endpoint, allowOnly(tc.allow, ""))
			for _, s := range tc.steps {
				if w := s.call(t, u, endpoint); w.status != http.StatusOK {
					t.Errorf("%s = %d %s; want 200", s.name, w.status, w.body)
				}
			}
			if denied := enforcementAdvisories(t, c, "access-denied"); len(denied) != 0 {
				t.Errorf("access-denied advisories = %q, want none", denied)
			}
			// Each kms use is on the key, the first one too.
			uses, err := c.IAMUsage(t.Context(), admin.UsageQuery{Principal: "arn:aws:iam::000000000000:user/u", Service: "kms"})
			if err != nil {
				t.Fatal(err)
			}
			if len(uses) == 0 {
				t.Error("no kms use recorded, want the key's uses")
			}
			for _, use := range uses {
				if !strings.HasPrefix(use.Resource, "arn:aws:kms:us-east-1:000000000000:key/") {
					t.Errorf("%s is recorded on %s, want the managed key", use.Action, use.Resource)
				}
			}
			// The managed key's policy grants them, so the caller's needs none.
			policy, err := c.IAMPolicy(t.Context(), "arn:aws:iam::000000000000:user/u")
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range policyPairs(t, policy.Document) {
				if strings.HasPrefix(p, "kms:") {
					t.Errorf("the policy grants %s, which the caller does not need", p)
				}
			}
		})
	}
}

// A Deny in the caller's identity policy still refuses the managed key,
// on its first use too: "unless another policy statement explicitly denies
// it" (iam-evaluation.md 4.3). Each service relays the refusal its own way;
// S3's is recorded as 403 AccessDenied carrying KMS's text
// (testdata/parity/s3/IAM-ENF/28-put.json, a customer managed key).
func TestEnforceManagedKeyKeepsAnExplicitDeny(t *testing.T) {
	for _, tc := range []struct {
		name, allow, action, code string
		status                    int
		call                      func(t *testing.T, u signer, endpoint string) wire
	}{
		{"Secrets Manager", "secretsmanager:*", "kms:GenerateDataKey", "EncryptionFailure", http.StatusBadRequest, func(t *testing.T, u signer, endpoint string) wire {
			t.Helper()
			return secretsCall(t, u, endpoint, "CreateSecret", createDB)
		}},
		{"Parameter Store", "ssm:*", "kms:Encrypt", "AccessDeniedException", http.StatusBadRequest, func(t *testing.T, u signer, endpoint string) wire {
			t.Helper()
			return ssmCall(t, u, endpoint, "PutParameter", `{"Name":"/managed/p","Type":"SecureString","Value":"s3cr3t"}`)
		}},
		{"S3", "s3:*", "kms:GenerateDataKey", "AccessDenied", http.StatusForbidden, func(t *testing.T, u signer, endpoint string) wire {
			t.Helper()
			if got := s3Call(t, dummy, http.MethodPut, endpoint+"/managed-b", ""); got.status != http.StatusOK {
				t.Fatalf("CreateBucket = %d %s", got.status, got.body)
			}
			return putKMSObject(t, u, endpoint, "a")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
			putUserPolicy(t, endpoint, allowOnly(tc.allow, `,{"Effect":"Deny","Action":"`+tc.action+`","Resource":"arn:aws:kms:us-east-1:000000000000:key/*"}`))
			w := tc.call(t, u, endpoint)
			code := jsonType(w)
			var doc xmlError
			if code == "" && xml.Unmarshal([]byte(w.body), &doc) == nil {
				code = doc.S3Code
			}
			if w.status != tc.status || code != tc.code || !strings.Contains(w.body, "with an explicit deny in an identity-based policy") {
				t.Errorf("a call with %s denied = %d %s; want %d %s naming the explicit deny", tc.action, w.status, w.body, tc.status, tc.code)
			}
		})
	}
}

// Outside its service an AWS managed key refuses even an administrator, in
// the text SSM-22 recorded for a direct kms:Decrypt on alias/aws/ssm
// (testdata/parity/kms/SSM-22/03-kms-decrypt.json), and it does so before
// the key's first use as after it. The refused call creates no key
// (inferred, iam-sts-kms.md 5.4).
func TestEnforceManagedKeyRefusesADirectUse(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	if got := s3Call(t, dummy, http.MethodPut, endpoint+"/managed-b", ""); got.status != http.StatusOK {
		t.Fatalf("CreateBucket = %d %s", got.status, got.body)
	}
	putUserPolicy(t, endpoint, allowOnly("*", ""))
	encrypt := func() wire {
		t.Helper()
		return jsonCall(t, u, endpoint, "kms", "1.1", "TrentService.Encrypt", `{"KeyId":"alias/aws/s3","Plaintext":"aGk="}`)
	}
	text := regexp.MustCompile(`^User: arn:aws:iam::000000000000:user/u is not authorized to perform: kms:Encrypt on resource: ` +
		`(arn:aws:kms:us-east-1:000000000000:key/[0-9a-f-]{36}) because no resource-based policy allows the kms:Encrypt action$`)
	named := func(when string, w wire) string {
		t.Helper()
		m := text.FindStringSubmatch(bodyMembers(t, w)["Message"])
		if w.status != http.StatusBadRequest || jsonType(w) != "AccessDeniedException" || m == nil {
			t.Fatalf("Encrypt under alias/aws/s3 %s = %d %s; want the recorded 400 AccessDeniedException naming the key", when, w.status, w.body)
		}
		return m[1]
	}
	before := named("before its first use", encrypt())

	var listed struct {
		Aliases []struct {
			AliasName   string
			TargetKeyID string `json:"TargetKeyId"`
		}
	}
	list := jsonCall(t, dummy, endpoint, "kms", "1.1", "TrentService.ListAliases", "{}")
	if err := json.Unmarshal([]byte(list.body), &listed); err != nil || list.status != http.StatusOK {
		t.Fatalf("ListAliases = %d %s (%v)", list.status, list.body, err)
	}
	for _, a := range listed.Aliases {
		if a.AliasName == "alias/aws/s3" && a.TargetKeyID != "" {
			t.Errorf("the refused Encrypt created the key %s", a.TargetKeyID)
		}
	}

	if w := putKMSObject(t, u, endpoint, "a"); w.status != http.StatusOK {
		t.Fatalf("PutObject = %d %s", w.status, w.body)
	}
	if after := named("after its first use", encrypt()); after != before {
		t.Errorf("the denials name %s before the first use and %s after it, want one key", before, after)
	}
}

// An AWS managed key's policy grants the account's principals only through
// the key's own service; read directly or through another service, its
// metadata is delegated to the account's identity policies (the statement
// "Allow direct access to key metadata to the account", iam-sts-kms.md 5.4).
// CloudWatch Logs describes the kmsKeyId of a new log group as the caller,
// so under aws/s3 the caller needs kms:DescribeKey of its own, and the
// rendered policy grants it. The S3 calls that need no kms permission are
// TestEnforceManagedKeyServesCallersOfItsService.
func TestPolicyGrantsAnotherServicesDescribeKey(t *testing.T) {
	c, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	var described struct{ KeyMetadata struct{ Arn string } }
	if w := jsonCall(t, dummy, endpoint, "kms", "1.1", "TrentService.DescribeKey", `{"KeyId":"alias/aws/s3"}`); w.status != http.StatusOK || json.Unmarshal([]byte(w.body), &described) != nil {
		t.Fatalf("DescribeKey = %d %s", w.status, w.body)
	}
	create := func() wire {
		t.Helper()
		return jsonCall(t, u, endpoint, "logs", "1.1", "Logs_20140328.CreateLogGroup", `{"logGroupName":"/managed","kmsKeyId":"`+described.KeyMetadata.Arn+`"}`)
	}
	putUserPolicy(t, endpoint, allowOnly("logs:*", ""))
	if w := create(); w.status == http.StatusOK || !strings.Contains(w.body, "kms:DescribeKey") {
		t.Fatalf("CreateLogGroup without kms:DescribeKey = %d %s; want it refused naming the action", w.status, w.body)
	}
	putUserPolicy(t, endpoint, allowOnly("logs:*", `,{"Effect":"Allow","Action":"kms:DescribeKey","Resource":"*"}`))
	if w := create(); w.status != http.StatusOK {
		t.Fatalf("CreateLogGroup with kms:DescribeKey = %d %s; want 200", w.status, w.body)
	}
	policy, err := c.IAMPolicy(t.Context(), "arn:aws:iam::000000000000:user/u")
	if err != nil {
		t.Fatal(err)
	}
	if got := policyPairs(t, policy.Document); !slices.Contains(got, "kms:DescribeKey arn:aws:kms:us-east-1:000000000000:key/*") {
		t.Errorf("the policy grants %q, want kms:DescribeKey on the account's keys among them", got)
	}
}

// A customer managed key whose policy carries the managed keys' statement
// serves the account the same way (iam-evaluation.md 4.3), and only
// through the service the statement names.
func TestEnforceCustomerKeyStarStatement(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	policy := `{"Version":"2012-10-17","Statement":[` +
		`{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:role/key-admin"},"Action":"kms:*","Resource":"*"},` +
		`{"Effect":"Allow","Principal":{"AWS":"*"},"Action":["kms:GenerateDataKey*","kms:Decrypt"],"Resource":"*",` +
		`"Condition":{"StringEquals":{"kms:CallerAccount":"000000000000","kms:ViaService":"sqs.us-east-1.amazonaws.com"}}}]}`
	body, err := json.Marshal(map[string]any{"Policy": policy, "BypassPolicyLockoutSafetyCheck": true})
	if err != nil {
		t.Fatal(err)
	}
	var created struct{ KeyMetadata struct{ Arn string } }
	if w := jsonCall(t, dummy, endpoint, "kms", "1.1", "TrentService.CreateKey", string(body)); w.status != http.StatusOK || json.Unmarshal([]byte(w.body), &created) != nil {
		t.Fatalf("CreateKey = %d %s", w.status, w.body)
	}
	key := created.KeyMetadata.Arn
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"star-q","Attributes":{"KmsMasterKeyId":"`+key+`"}}`)

	putUserPolicy(t, endpoint, allowOnly("sqs:*", ""))
	if w := jsonCall(t, u, endpoint, "sqs", "1.0", "AmazonSQS.SendMessage", `{"QueueUrl":"`+endpoint+`/000000000000/star-q","MessageBody":"x"}`); w.status != http.StatusOK {
		t.Errorf("SendMessage = %d %s; want 200", w.status, w.body)
	}
	if w := jsonCall(t, u, endpoint, "kms", "1.1", "TrentService.GenerateDataKey", `{"KeyId":"`+key+`","KeySpec":"AES_256"}`); w.status != http.StatusBadRequest || jsonType(w) != "AccessDeniedException" {
		t.Errorf("a direct GenerateDataKey = %d %s; want 400 AccessDeniedException", w.status, w.body)
	}
}
