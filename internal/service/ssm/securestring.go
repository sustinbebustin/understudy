package ssm

import (
	"context"
	"encoding/base64"
	"fmt"

	"github.com/sustinbebustin/understudy/internal/api/kmsapi"
	"github.com/sustinbebustin/understudy/internal/api/ssmapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// defaultKey is the KMS key a SecureString written without KeyId is
// encrypted under, and the KeyId it reads back with (ssm-parameters.md 5.1,
// 5.4). KMS creates the AWS managed key behind it on first use
// (internal/service/kms/doc.go).
const defaultKey = "alias/aws/ssm"

// encryptionContext is the context Parameter Store sends KMS for a
// Standard SecureString (ssm-parameters.md 5.2): the parameter's ARN.
func encryptionContext(arn aws.ARN) map[string]string {
	return map[string]string{"PARAMETER_ARN": arn.String()}
}

// keyRefFor is the KeyId a SecureString version is encrypted under: the
// request's KeyId as given, else, under switch ssm.put.omitted-fields
// (preserved), the one base was encrypted under, else the default key.
// Under switch ssm.kms.key-id-echo (verbatim) it is also the KeyId read
// back (ssm-parameters.md 5.4).
func keyRefFor(requested *string, base value) string {
	if requested != nil {
		return *requested
	}
	if sv, ok := base.(sealedValue); ok {
		return sv.KeyRef
	}
	return defaultKey
}

// kmsTarget is how Parameter Store calls KMS in scope: as the caller,
// through forward access. A customer managed key asks for the caller's own
// permission; the default key's policy grants every principal of the
// account that calls through Parameter Store (ssm-parameters.md 5.6).
func kmsTarget(scope aws.Scope) kernel.Target {
	return kernel.Target{Scope: scope, As: kernel.AsCaller{}, Via: ref.KMSForward}
}

// seal encrypts plaintext as the value of the parameter canonical of scope
// under keyRef: KMS Encrypt with the parameter's ARN as encryption context
// (ssm-parameters.md 5.2). It runs before the caller takes its cell, since
// an internal call under a cell lock is a bug (ARCHITECTURE.md 8 rule 1).
func (s *Service) seal(ctx context.Context, c *kernel.Call, scope aws.Scope, canonical, keyRef, plaintext string) (sealedValue, *awserr.Error) {
	out, err := kernel.Invoke(ctx, s.k, c, kmsapi.OpEncrypt, kmsTarget(scope), &kmsapi.EncryptInput{
		KeyId:             keyRef,
		Plaintext:         []byte(plaintext),
		EncryptionContext: encryptionContext(parameterARN(scope, canonical)),
	})
	if err != nil {
		return sealedValue{}, kmsFailure(sealing, err, s.kmsRequestID())
	}
	return sealedValue{Ciphertext: out.CiphertextBlob, KeyRef: keyRef}, nil
}

// open decrypts a SecureString value of the parameter canonical of scope.
// Like seal, it runs outside any cell.
func (s *Service) open(ctx context.Context, c *kernel.Call, scope aws.Scope, canonical string, v sealedValue) (string, *awserr.Error) {
	out, err := kernel.Invoke(ctx, s.k, c, kmsapi.OpDecrypt, kmsTarget(scope), &kmsapi.DecryptInput{
		CiphertextBlob:    v.Ciphertext,
		EncryptionContext: encryptionContext(parameterARN(scope, canonical)),
	})
	if err != nil {
		return "", kmsFailure(opening, err, s.kmsRequestID())
	}
	return string(out.Plaintext), nil
}

// valueText is a version's Value as a read returns it: the text of a String
// or StringList whatever decrypt says (ssm-parameters.md 5.3); for a
// SecureString the plaintext with decrypt, else the base64 of the KMS
// ciphertext blob, which KMS Decrypt opens with the parameter's ARN as
// encryption context (ssm-parameters.md 5.2, 5.3).
func (s *Service) valueText(ctx context.Context, c *kernel.Call, scope aws.Scope, canonical string, v value, decrypt bool) (string, *awserr.Error) {
	switch v := v.(type) {
	case plainValue:
		return v.Text, nil
	case sealedValue:
		if decrypt {
			return s.open(ctx, c, scope, canonical, v)
		}
		return base64.StdEncoding.EncodeToString(v.Ciphertext), nil
	}
	return "", awserr.Internalf(&valueKindError{Name: canonical})
}

// valueKindError is a stored value of neither kind, a bug in this package.
type valueKindError struct{ Name string }

func (e *valueKindError) Error() string {
	return "ssm: parameter " + e.Name + " holds a value that is neither plain nor sealed"
}

// keyIDOf is the KeyId metadata reports for v: the KeyRef of a SecureString,
// none for a String or StringList (ssm-parameters.md 5.4 [M]).
func keyIDOf(v value) *string {
	if sv, ok := v.(sealedValue); ok {
		return new(sv.KeyRef)
	}
	return nil
}

// kmsCall is a call Parameter Store makes to KMS for a SecureString.
type kmsCall int

const (
	sealing kmsCall = iota + 1 // KMS Encrypt, for a value PutParameter would store
	opening                    // KMS Decrypt, for a value a read would return
)

// failed is the KMS operation c calls, and what a caller is told was left as
// it was when that fails.
func (c kmsCall) failed() (op, outcome string) {
	if c == opening {
		return "Decrypt", "The value was not returned and the parameter is unchanged; try the request again."
	}
	return "Encrypt", "Nothing was written; try the request again."
}

// kmsClient is the client Parameter Store calls KMS through, whose suffix
// ends the KMS message of a KMS failure (SSM-22 steps 04-07).
var kmsClient = awserr.SDKv1("AWSKMS") //nolint:gochecknoglobals // a constant value; Go has no struct constants.

// kmsRequestID is the request id of a failed KMS call: a fresh one, as
// Step Functions mints for its Lambda calls, since the kernel does not
// expose the id of the internal call that failed.
func (s *Service) kmsRequestID() string { return string(s.k.IDs().RequestID()) }

// kmsFailure is Parameter Store's answer for call failing with err, whose
// request id is requestID: a KMS access denial is SSM's
// AccessDeniedException carrying KMS's message (SSM-22 step 07); any other
// KMS client error is InvalidKeyId carrying KMS's message
// (ssm-parameters.md 5.5, 12.3; SSM-22 steps 04-06 for a missing alias and
// a disabled key); both end with the KMS client's suffix, which names KMS's
// status, error code and requestID. A KMS server error is
// InternalServerError in understudy's own words, naming the call and what
// was left as it was; an understudy bug passes through.
func kmsFailure(call kmsCall, err *awserr.Error, requestID string) *awserr.Error {
	if _, internal := err.Origin.(awserr.Internal); internal {
		return err
	}
	if err.ID.Shape == kmsapi.DenialError().Shape {
		return ssmapi.ErrAccessDeniedException(kmsClient.Message(err, requestID))
	}
	if err.ID.Status >= 500 {
		op, outcome := call.failed()
		return ssmapi.ErrInternalServerError(fmt.Sprintf(
			"The KMS %s call for this SecureString parameter failed with %s (%d): %s %s",
			op, err.ID.Shape, err.ID.Status, err.Message, outcome))
	}
	return ssmapi.ErrInvalidKeyId(kmsClient.Message(err, requestID))
}
