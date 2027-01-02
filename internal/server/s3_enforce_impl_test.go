package server_test

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/server"
)

// s3Put sends a header-signed PUT of body to target with headers: a
// PutObject, or a CopyObject with x-amz-copy-source.
func s3Put(t *testing.T, s signer, target, body string, headers map[string]string) wire {
	t.Helper()
	req := newRequest(t, http.MethodPut, target, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return signedCall(t, s, "s3", req, body)
}

// s3Upload sends a header-signed CreateMultipartUpload to target with
// headers.
func s3Upload(t *testing.T, s signer, target string, headers map[string]string) wire {
	t.Helper()
	req := newRequest(t, http.MethodPost, target, "")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return signedCall(t, s, "s3", req, "")
}

// putBucketDefaultKMS gives bucket the default encryption SSE-KMS under
// key, as root.
func putBucketDefaultKMS(t *testing.T, endpoint, bucket, key string) {
	t.Helper()
	config := `<ServerSideEncryptionConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Rule><ApplyServerSideEncryptionByDefault>` +
		`<SSEAlgorithm>aws:kms</SSEAlgorithm><KMSMasterKeyID>` + key + `</KMSMasterKeyID></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`
	if got := s3Call(t, dummy, http.MethodPut, endpoint+"/"+bucket+"?encryption", config); got.status != http.StatusOK {
		t.Fatalf("PutBucketEncryption = %d %s", got.status, got.body)
	}
}

// putBucketNullDeny sets bucket's policy to the documented "require
// SSE-KMS" deny of s3:PutObject when key is absent (S3 bucket policy
// examples; iam-enforcement-surfaces.md 13.32), as root.
func putBucketNullDeny(t *testing.T, endpoint, bucket, key string) {
	t.Helper()
	policy := `{"Version":"2012-10-17","Statement":[{"Sid":"DenyAbsent","Effect":"Deny","Principal":"*","Action":"s3:PutObject",` +
		`"Resource":"arn:aws:s3:::` + bucket + `/*","Condition":{"Null":{"` + key + `":"true"}}}]}`
	if got := s3Call(t, dummy, http.MethodPut, endpoint+"/"+bucket+"?policy", policy); got.status/100 != 2 {
		t.Fatalf("PutBucketPolicy = %d %s", got.status, got.body)
	}
}

// The coverage report lists switch s3.condition.sse-from-default as
// aws-recorded for PutObject, which IAM-ENF-30 recorded, and inferred for
// CopyObject and CreateMultipartUpload.
func TestSSEFromDefaultSwitchIsReported(t *testing.T) {
	want := map[evidence.Label][]string{
		evidence.AWSRecorded: {"s3.PutObject"},
		evidence.Inferred:    {"s3.CopyObject", "s3.CreateMultipartUpload"},
	}
	got := map[evidence.Label][]string{}
	for _, sw := range wiredReport(t).Switches {
		if sw.Name == "s3.condition.sse-from-default" {
			got[sw.Label] = append(got[sw.Label], sw.Ops...)
		}
	}
	if !maps.EqualFunc(got, want, func(g, w []string) bool { return slices.Equal(slices.Sorted(slices.Values(g)), w) }) {
		t.Errorf("s3.condition.sse-from-default ops by label = %v, want %v", got, want)
	}
}

// Under enforce PutObject supplies the s3:x-amz-server-side-encryption*
// condition keys as IAM-ENF-30 recorded (recorded 2026-11-03,
// testdata/parity/s3/IAM-ENF/30-*.json; iam-enforcement-surfaces.md 9.2):
// from the request headers, and the key-id key from an SSE-KMS bucket
// default when the request names no encryption, which the algorithm key
// never is (switch s3.condition.sse-from-default).
func TestEnforcePutObjectSuppliesTheSSEConditionKeys(t *testing.T) {
	const (
		algorithm = "s3:x-amz-server-side-encryption"
		keyID     = "s3:x-amz-server-side-encryption-aws-kms-key-id"
	)
	c, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`)
	key := createKey(t, endpoint)
	for _, b := range []string{"enf-b2", "plain"} {
		if w := s3Call(t, dummy, http.MethodPut, endpoint+"/"+b, ""); w.status != http.StatusOK {
			t.Fatalf("CreateBucket %s = %d %s", b, w.status, w.body)
		}
	}
	putBucketDefaultKMS(t, endpoint, "enf-b2", key)
	kms := map[string]string{"x-amz-server-side-encryption": "aws:kms", "x-amz-server-side-encryption-aws-kms-key-id": key}
	denied := func(object string) string {
		return `User: arn:aws:iam::000000000000:user/u is not authorized to perform: s3:PutObject on resource: "arn:aws:s3:::` + object +
			`" with an explicit deny in a resource-based policy`
	}

	// 30-no-header: the bucket default supplies the key id.
	putBucketNullDeny(t, endpoint, "enf-b2", keyID)
	if w := s3Put(t, u, endpoint+"/enf-b2/a", "x", nil); w.status != http.StatusOK {
		t.Errorf("30-no-header: header-less PutObject under a key-id Null deny = %d %s, want 200", w.status, w.body)
	}
	// 30-with-header: the headers supply both keys.
	if w := s3Put(t, u, endpoint+"/enf-b2/b", "x", kms); w.status != http.StatusOK {
		t.Errorf("30-with-header: PutObject with both headers = %d %s, want 200", w.status, w.body)
	}
	// 30-no-header-sse: the default never supplies the algorithm key.
	putBucketNullDeny(t, endpoint, "enf-b2", algorithm)
	w := s3Put(t, u, endpoint+"/enf-b2/c", "x", nil)
	if e := parseXMLError(t, w); w.status != http.StatusForbidden || e.S3Code != "AccessDenied" || e.S3Message != denied("enf-b2/c") {
		t.Errorf("30-no-header-sse: header-less PutObject under an algorithm Null deny = %d %s, want 403 AccessDenied %q", w.status, w.body, denied("enf-b2/c"))
	}

	// Without a bucket default nothing supplies the key id.
	putBucketNullDeny(t, endpoint, "plain", keyID)
	w = s3Put(t, u, endpoint+"/plain/a", "x", nil)
	if e := parseXMLError(t, w); w.status != http.StatusForbidden || e.S3Message != denied("plain/a") {
		t.Errorf("header-less PutObject without a bucket default under a key-id Null deny = %d %s, want 403 %q", w.status, w.body, denied("plain/a"))
	}

	// CopyObject and CreateMultipartUpload authorize as s3:PutObject with
	// the same keys (inferred: IAM-ENF-30 recorded PutObject only).
	if w := s3Put(t, u, endpoint+"/plain/copied", "", map[string]string{"x-amz-copy-source": "enf-b2/a"}); w.status != http.StatusForbidden {
		t.Errorf("header-less CopyObject under a key-id Null deny = %d %s, want 403", w.status, w.body)
	}
	if w := s3Put(t, u, endpoint+"/plain/copied", "", map[string]string{"x-amz-copy-source": "enf-b2/a", "x-amz-server-side-encryption": "aws:kms", "x-amz-server-side-encryption-aws-kms-key-id": key}); w.status != http.StatusOK {
		t.Errorf("CopyObject with both headers under a key-id Null deny = %d %s, want 200", w.status, w.body)
	}
	if w := s3Upload(t, u, endpoint+"/plain/parts?uploads", nil); w.status != http.StatusForbidden {
		t.Errorf("header-less CreateMultipartUpload under a key-id Null deny = %d %s, want 403", w.status, w.body)
	}
	if w := s3Upload(t, u, endpoint+"/plain/parts?uploads", kms); w.status != http.StatusOK {
		t.Errorf("CreateMultipartUpload with both headers under a key-id Null deny = %d %s, want 200", w.status, w.body)
	}

	if got := enforcementAdvisories(t, c, "condition-key-unsupplied"); len(got) != 0 {
		t.Errorf("condition-key-unsupplied advisories = %q, want none", got)
	}
}

// A copy is authorized on the object it reads: x-amz-copy-source is
// form-decoded once for both (wire-rest.md 3.3), so a '+' names the key with
// a space, whether or not a key with a literal '+' exists beside it, and a
// policy scoped to that other key does not admit the copy.
func TestEnforceCopySourceNamesTheDecodedKey(t *testing.T) {
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	for _, target := range []string{"/src", "/dst", "/src/a%20b", "/src/a%2Bb"} {
		if w := s3Call(t, dummy, http.MethodPut, endpoint+target, ""); w.status != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", target, w.status, w.body)
		}
	}
	upload := s3Upload(t, dummy, endpoint+"/dst/parts?uploads", nil)
	if upload.status != http.StatusOK {
		t.Fatalf("CreateMultipartUpload = %d %s", upload.status, upload.body)
	}
	targets := map[string]string{
		"CopyObject":     "/dst/copy",
		"UploadPartCopy": "/dst/parts?partNumber=1&uploadId=" + url.QueryEscape(xmlElement(t, upload.body, "UploadId")),
	}
	readOf := func(key string) string {
		return `{"Version":"2012-10-17","Statement":[` +
			`{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::src/` + key + `"},` +
			`{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::dst/*"}]}`
	}
	form := map[string]string{"x-amz-copy-source": "src%2Fa+b"}

	putUserPolicy(t, endpoint, readOf("a b"))
	for op, target := range targets {
		if w := s3Put(t, u, endpoint+target, "", form); w.status != http.StatusOK {
			t.Errorf("%s from src%%2Fa+b, allowed to read \"a b\" = %d %s, want 200", op, w.status, w.body)
		}
	}
	putUserPolicy(t, endpoint, readOf("a+b"))
	for op, target := range targets {
		w := s3Put(t, u, endpoint+target, "", form)
		if e := parseXMLError(t, w); w.status != http.StatusForbidden || e.S3Code != "AccessDenied" || !strings.Contains(e.S3Message, `s3:GetObject on resource: "arn:aws:s3:::src/a b"`) {
			t.Errorf("%s from src%%2Fa+b, allowed to read \"a+b\" alone = %d %s, want 403 AccessDenied naming src/a b", op, w.status, w.body)
		}
	}
}

// The SSE condition keys describe a copy's destination write and are
// documented for s3:PutObject alone (iam-enforcement-surfaces.md 9.2), so
// CopyObject's read of its source, s3:GetObject, does not carry the
// destination's headers: a Null deny on the source read finds the key
// unsupplied, evaluated as absent, and denies the copy.
func TestEnforceCopyObjectSourceReadCarriesNoSSEConditionKeys(t *testing.T) {
	const algorithm = "s3:x-amz-server-side-encryption"
	c, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`)
	for _, b := range []string{"src", "dst"} {
		if w := s3Call(t, dummy, http.MethodPut, endpoint+"/"+b, ""); w.status != http.StatusOK {
			t.Fatalf("CreateBucket %s = %d %s", b, w.status, w.body)
		}
	}
	if w := s3Call(t, dummy, http.MethodPut, endpoint+"/src/obj", "x"); w.status != http.StatusOK {
		t.Fatalf("PutObject src/obj = %d %s", w.status, w.body)
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Sid":"DenyRead","Effect":"Deny","Principal":"*","Action":"s3:GetObject",` +
		`"Resource":"arn:aws:s3:::src/*","Condition":{"Null":{"` + algorithm + `":"true"}}}]}`
	if w := s3Call(t, dummy, http.MethodPut, endpoint+"/src?policy", policy); w.status/100 != 2 {
		t.Fatalf("PutBucketPolicy = %d %s", w.status, w.body)
	}

	w := s3Put(t, u, endpoint+"/dst/copy", "", map[string]string{"x-amz-copy-source": "src/obj", "x-amz-server-side-encryption": "AES256"})
	want := `User: arn:aws:iam::000000000000:user/u is not authorized to perform: s3:GetObject on resource: "arn:aws:s3:::src/obj"` +
		` with an explicit deny in a resource-based policy`
	if e := parseXMLError(t, w); w.status != http.StatusForbidden || e.S3Code != "AccessDenied" || e.S3Message != want {
		t.Errorf("CopyObject with an SSE header under a source-read Null deny = %d %s, want 403 AccessDenied %q", w.status, w.body, want)
	}
	got := enforcementAdvisories(t, c, "condition-key-unsupplied")
	if !slices.ContainsFunc(got, func(text string) bool {
		return strings.Contains(text, algorithm) && strings.Contains(text, "for s3:GetObject on arn:aws:s3:::src/obj")
	}) {
		t.Errorf("condition-key-unsupplied advisories = %q, want one for %s on the source read", got, algorithm)
	}
}

// s3BucketsOfTwoAccounts creates the buckets mine, owned by the user u's
// account 000000000000, and theirs, owned by 111122223333, each holding the
// object obj. The policy of theirs lets u read and write it, so u's own
// policy decides a call on either (iam-evaluation.md 2.4).
func s3BucketsOfTwoAccounts(t *testing.T, endpoint string) {
	t.Helper()
	put := func(s signer, path, body string) {
		t.Helper()
		if w := s3Call(t, s, http.MethodPut, endpoint+path, body); w.status/100 != 2 {
			t.Fatalf("PUT %s = %d %s", path, w.status, w.body)
		}
	}
	other := signer{key: "111122223333", secret: "test"}
	put(dummy, "/mine", "")
	put(dummy, "/mine/obj", "x")
	put(other, "/theirs", "")
	put(other, "/theirs/obj", "x")
	put(other, "/theirs?policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"`+userU+`"},`+
		`"Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::theirs/*"}]}`)
}

// denyOutsideAccount is a statement that denies action on every bucket that
// account does not own, by s3:ResourceAccount.
func denyOutsideAccount(action, account string) string {
	return `{"Effect":"Deny","Action":"` + action + `","Resource":"*","Condition":{"StringNotEquals":{"s3:ResourceAccount":"` + account + `"}}}`
}

// wantS3IdentityDeny checks that w is S3's 403 and that u's own policy
// denied action on object. The journal tells the second: S3 answers a
// cross-account denial with a bare "Access Denied"
// (iam-enforcement-surfaces.md 4.2).
func wantS3IdentityDeny(t *testing.T, c *admin.Client, what string, w wire, action, object string) {
	t.Helper()
	if e := parseXMLError(t, w); w.status != http.StatusForbidden || e.S3Code != "AccessDenied" {
		t.Errorf("%s = %d %s, want 403 AccessDenied", what, w.status, w.body)
	}
	want := "; decided by identity-based policy for " + userU + " calling " + action + " on arn:aws:s3:::" + object
	if got := enforcementAdvisories(t, c, "access-denied"); !slices.ContainsFunc(got, func(text string) bool { return strings.HasSuffix(text, want) }) {
		t.Errorf("%s: access-denied advisories = %q, want one ending %q", what, got, want)
	}
}

// s3:ResourceAccount is the bucket owner's account
// (iam-enforcement-surfaces.md 9.2, aws-doc), so an identity policy that
// allows a write only on the caller's own buckets allows it, for a bucket
// without a policy.
func TestEnforceAllowsByTheS3ResourceAccount(t *testing.T) {
	c, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	if w := s3Call(t, dummy, http.MethodPut, endpoint+"/reports-data", ""); w.status != http.StatusOK {
		t.Fatalf("CreateBucket = %d %s", w.status, w.body)
	}
	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::*-data/*",`+
		`"Condition":{"StringEquals":{"s3:ResourceAccount":"000000000000"}}}]}`)
	if w := s3Put(t, u, endpoint+"/reports-data/a.txt", "x", nil); w.status != http.StatusOK {
		t.Errorf("PutObject allowed on the owner's account = %d %s, want 200", w.status, w.body)
	}
	if got := enforcementAdvisories(t, c, "condition-key-unsupplied"); len(got) != 0 {
		t.Errorf("condition-key-unsupplied advisories = %q, want none", got)
	}
}

// A policy that denies S3 outside the caller's account refuses a call on
// another account's bucket, which that bucket's policy allows, and leaves
// the caller's own buckets alone.
func TestEnforceDeniesS3OutsideTheAccount(t *testing.T) {
	c, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	s3BucketsOfTwoAccounts(t, endpoint)
	const allowAll = `{"Effect":"Allow","Action":"*","Resource":"*"}`
	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[`+allowAll+`]}`)
	if w := s3Put(t, u, endpoint+"/theirs/a", "x", nil); w.status != http.StatusOK {
		t.Fatalf("PutObject to the other account's bucket without the deny = %d %s, want 200", w.status, w.body)
	}

	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[`+allowAll+`,`+denyOutsideAccount("s3:*", "000000000000")+`]}`)
	if w := s3Put(t, u, endpoint+"/mine/a", "x", nil); w.status != http.StatusOK {
		t.Errorf("PutObject to the caller's bucket = %d %s, want 200", w.status, w.body)
	}
	if w := restGet(t, u, "s3", endpoint+"/mine?list-type=2"); w.status != http.StatusOK {
		t.Errorf("ListObjectsV2 of the caller's bucket = %d %s, want 200", w.status, w.body)
	}
	wantS3IdentityDeny(t, c, "PutObject to the other account's bucket", s3Put(t, u, endpoint+"/theirs/a", "x", nil), "s3:PutObject", "theirs/a")
	if got := enforcementAdvisories(t, c, "condition-key-unsupplied"); len(got) != 0 {
		t.Errorf("condition-key-unsupplied advisories = %q, want none", got)
	}
}

// CopyObject asks s3:GetObject on its source and s3:PutObject on its
// destination, and each carries its own bucket's owner as
// s3:ResourceAccount.
func TestEnforceCopyObjectChecksEachBucketsS3ResourceAccount(t *testing.T) {
	c, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	s3BucketsOfTwoAccounts(t, endpoint)
	const mine, theirs = "000000000000", "111122223333"
	copyFromTheirs := func(readOnlyFrom, writeOnlyTo string) wire {
		t.Helper()
		putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"},`+
			denyOutsideAccount("s3:GetObject", readOnlyFrom)+`,`+denyOutsideAccount("s3:PutObject", writeOnlyTo)+`]}`)
		return s3Put(t, u, endpoint+"/mine/copy", "", map[string]string{"x-amz-copy-source": "theirs/obj"})
	}
	if w := copyFromTheirs(theirs, mine); w.status != http.StatusOK {
		t.Errorf("copy with each side in its own account = %d %s, want 200", w.status, w.body)
	}
	wantS3IdentityDeny(t, c, "copy with reads confined to the destination's account", copyFromTheirs(mine, mine), "s3:GetObject", "theirs/obj")
	wantS3IdentityDeny(t, c, "copy with writes confined to the source's account", copyFromTheirs(theirs, theirs), "s3:PutObject", "mine/copy")
	if got := enforcementAdvisories(t, c, "condition-key-unsupplied"); len(got) != 0 {
		t.Errorf("condition-key-unsupplied advisories = %q, want none", got)
	}
}
