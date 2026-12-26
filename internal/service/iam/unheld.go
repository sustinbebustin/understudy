package iam

import (
	"context"

	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/paging"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// The credentials no user holds: SSH public keys, MFA devices, signing
// certificates, service-specific credentials and a password (a login
// profile). understudy binds no operation that creates, uploads or enables
// one, so the operations here that list them answer what AWS answers for a
// user that has none, an empty list, and DeleteLoginProfile answers
// NoSuchEntity (iam-sts-kms.md 3.7). They are the calls Terraform makes to
// delete an aws_iam_user with force_destroy, and AWS's own procedure for
// deleting a user (tf-remaining.md 3.1). Binding an operation that makes
// one of these credentials makes its "none" false: implement the kind
// then, or leave that operation unbound.

// The coverage notes say that none can exist and name what would make one,
// and which answers no source states.
const (
	noteRootLists = "; credentials of the root user are not managed, so a root caller that names no user lists none"
	noteNonUser   = "; a role session that names no user answers ValidationError, as ListAccessKeys does, inferred (iam.credentials.non-user-caller)"

	noteSSHPublicKeys = "always an empty list: no user holds an SSH public key, since UploadSSHPublicKey is not implemented" + noteRootLists + noteNonUser
	noteMFADevices    = "always an empty list, the answer for no device being inferred (iam.mfa-devices.none): no user holds an MFA device, since EnableMFADevice is not implemented" + noteRootLists + noteNonUser
	noteCertificates  = "always an empty list: no user holds a signing certificate, since UploadSigningCertificate is not implemented" + noteRootLists + noteNonUser
	noteCredentials   = "always an empty list: no user holds a service-specific credential, since CreateServiceSpecificCredential is not implemented" + noteRootLists + noteNonUser +
		"; AllUsers and ServiceName answer NotImplemented, since AWS's refusal of AllUsers with UserName and of a ServiceName without such credentials (NotSupportedService) is unrecorded"
	noteVirtualMFADevices = "always an empty list, under every AssignmentStatus, the answer for no device being inferred (iam.mfa-devices.none): the account holds no virtual MFA device, since CreateVirtualMFADevice is not implemented; " +
		"under iam.enforce a denial names arn:aws:iam::<account>:mfa/, inferred from AWS's denial of ListRoles (IAM-ENF-10), and is evaluated on \"*\" (iam.denial.list-resource)"
	noteLoginProfile = "always NoSuchEntity, with an inferred text (iam.login-profile.missing-text): no user has a password, since CreateLoginProfile is not implemented; " +
		"a root caller that names no user answers NotImplemented, since the root user's password is not managed and AWS takes that call only from an AssumeRoot session" + noteNonUser
)

// bindUnheld binds the operations on the credentials no user holds.
// ListVirtualMFADevices names no user, and the Service Authorization
// Reference gives its action no resource type, so it is authorized on its
// action alone, on any resource; the others are authorized on the user
// (declareUsers). Its denial names the collection ARN, mfa/ with no device
// name: AWS's denial of ListRoles names arn:aws:iam::<account>:role/
// (IAM-ENF-10), and that it names mfa/ here is inferred from that and from
// one third-party report (iam-sts-kms.md 3.7).
func (s *Service) bindUnheld(b iamapi.Binder) {
	b.ListSSHPublicKeys(s.listSSHPublicKeys, registry.Partial{Note: withByName(noteSSHPublicKeys)})
	b.ListMFADevices(s.listMFADevices, registry.Partial{Note: withByName(noteMFADevices)})
	b.ListSigningCertificates(s.listSigningCertificates, registry.Partial{Note: withByName(noteCertificates)})
	b.ListServiceSpecificCredentials(s.listServiceSpecificCredentials, registry.Partial{Note: withByName(noteCredentials)})
	b.ListVirtualMFADevices(s.listVirtualMFADevices, registry.Partial{Note: noteVirtualMFADevices},
		kernel.WithDenialResource(func(c *kernel.Call, _ *iamapi.ListVirtualMFADevicesInput) string {
			return iamARN(c.Scope().Account, "mfa/").String()
		}))
	b.DeleteLoginProfile(s.deleteLoginProfile, registry.Partial{Note: withByName(noteLoginProfile)})
}

// unheldSwitches are the answers for credentials no user holds that no AWS
// document states (iam-sts-kms.md 3.7): the API reference says "If none
// exists, the operation returns an empty list" of SSH public keys, signing
// certificates and service-specific credentials, and not of MFA devices;
// it gives DeleteLoginProfile's NoSuchEntity no text; and it says that the
// five operations with an optional UserName act on the caller, not what
// they answer a caller that is no user.
func unheldSwitches() []fidelity.Entry {
	const (
		ref    = "docs/research/iam-sts-kms.md#3.7"
		record = "IAM-CRED-01"
	)
	nonUser := errNonUserCredentials()
	return []fidelity.Entry{
		fidelity.Switch[string]{
			Name: "iam.credentials.non-user-caller", Value: nonUser.ID.QueryCode + ": " + nonUser.Message, Label: evidence.Inferred, Ref: ref, Record: record,
			Ops:     []string{"iam.DeleteLoginProfile", "iam.ListMFADevices", "iam.ListSSHPublicKeys", "iam.ListServiceSpecificCredentials", "iam.ListSigningCertificates"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording calls one of the five as a role session without UserName; the answer is the one ListAccessKeys gives such a caller"},
		}.Entry(),
		fidelity.Switch[string]{
			Name: "iam.mfa-devices.none", Value: "empty-list", Label: evidence.Inferred, Ref: ref, Record: record,
			Ops:     []string{"iam.ListMFADevices", "iam.ListVirtualMFADevices"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording lists the MFA devices of a user or an account that has none"},
		}.Entry(),
		fidelity.Switch[string]{
			Name: "iam.login-profile.missing-text", Value: errNoLoginProfile("<name>").Message, Label: evidence.Inferred, Ref: ref, Record: record,
			Ops:     []string{"iam.DeleteLoginProfile"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: no recording deletes the login profile of a user that has none"},
		}.Entry(),
	}
}

// credentialHolder resolves the user an operation on credentials names, or
// the caller when it names none, and touches it: the root's ARN for a root
// caller, else the user's, under the name IAM holds it by. A user IAM does
// not hold is NoSuchEntity.
func (s *Service) credentialHolder(c *kernel.Call, userName *string) (subject, *awserr.Error) {
	who, err := callerUser(c, userName)
	if err != nil {
		return nil, err
	}
	account := c.Scope().Account
	switch who := who.(type) {
	case accountRoot:
		c.Touch(rootARN(account))
	case namedUser:
		u, err := store.View2(s.cells, account, func(st *State) (User, *awserr.Error) { return st.user(who.name) })
		if err != nil {
			return nil, err
		}
		c.Touch(userARN(account, u.Path, u.Name))
		return namedUser{name: u.Name}, nil
	}
	return who, nil
}

// nonePage reads the Marker and MaxItems of a request for a page of
// listing l, which holds nothing: it has issued no Marker, so one a client
// sends is InvalidInput.
func nonePage(l paging.Listing, marker *string, maxItems *int32) *awserr.Error {
	_, err := paginate(l, []struct{}(nil), func(struct{}) string { return "" }, marker, maxItems)
	return err
}

// holdsNone answers a request for a page of listing l, a kind of
// credential that the user userName names, or the caller, cannot hold.
func (s *Service) holdsNone(c *kernel.Call, userName *string, l paging.Listing, marker *string, maxItems *int32) *awserr.Error {
	if _, err := s.credentialHolder(c, userName); err != nil {
		return err
	}
	return nonePage(l, marker, maxItems)
}

func (s *Service) listSSHPublicKeys(_ context.Context, c *kernel.Call, in *iamapi.ListSSHPublicKeysInput) (*iamapi.ListSSHPublicKeysOutput, *awserr.Error) {
	if err := s.holdsNone(c, in.UserName, "ssh-public-keys", in.Marker, in.MaxItems); err != nil {
		return nil, err
	}
	return &iamapi.ListSSHPublicKeysOutput{SSHPublicKeys: []iamapi.SSHPublicKeyMetadata{}}, nil
}

func (s *Service) listMFADevices(_ context.Context, c *kernel.Call, in *iamapi.ListMFADevicesInput) (*iamapi.ListMFADevicesOutput, *awserr.Error) {
	if err := s.holdsNone(c, in.UserName, "mfa-devices", in.Marker, in.MaxItems); err != nil {
		return nil, err
	}
	return &iamapi.ListMFADevicesOutput{MFADevices: []iamapi.MFADevice{}}, nil
}

func (s *Service) listSigningCertificates(_ context.Context, c *kernel.Call, in *iamapi.ListSigningCertificatesInput) (*iamapi.ListSigningCertificatesOutput, *awserr.Error) {
	if err := s.holdsNone(c, in.UserName, "signing-certificates", in.Marker, in.MaxItems); err != nil {
		return nil, err
	}
	return &iamapi.ListSigningCertificatesOutput{Certificates: []iamapi.SigningCertificate{}}, nil
}

// listServiceSpecificCredentials lists a user's credentials, which are
// none. It refuses the two members whose answer "none exists" does not
// settle: AllUsers, which AWS refuses together with UserName, and
// ServiceName, for which AWS declares NotSupportedService; neither refusal
// is recorded (iam-sts-kms.md 3.7).
func (s *Service) listServiceSpecificCredentials(_ context.Context, c *kernel.Call, in *iamapi.ListServiceSpecificCredentialsInput) (*iamapi.ListServiceSpecificCredentialsOutput, *awserr.Error) {
	switch {
	case in.AllUsers != nil:
		return nil, errCredentialsMember("AllUsers")
	case in.ServiceName != nil:
		return nil, errCredentialsMember("ServiceName")
	}
	if err := s.holdsNone(c, in.UserName, "service-specific-credentials", in.Marker, in.MaxItems); err != nil {
		return nil, err
	}
	return &iamapi.ListServiceSpecificCredentialsOutput{ServiceSpecificCredentials: []iamapi.ServiceSpecificCredentialMetadata{}}, nil
}

// listVirtualMFADevices lists the account's virtual MFA devices, which are
// none whatever AssignmentStatus selects. Terraform lists the assigned ones
// before it deletes a user with force_destroy (tf-remaining.md 3.1).
func (s *Service) listVirtualMFADevices(_ context.Context, _ *kernel.Call, in *iamapi.ListVirtualMFADevicesInput) (*iamapi.ListVirtualMFADevicesOutput, *awserr.Error) {
	if err := nonePage("virtual-mfa-devices", in.Marker, in.MaxItems); err != nil {
		return nil, err
	}
	return &iamapi.ListVirtualMFADevicesOutput{VirtualMFADevices: []iamapi.VirtualMFADevice{}}, nil
}

// deleteLoginProfile answers that the user has no password to delete, the
// one error Terraform's delete of a user with force_destroy passes over
// (tf-remaining.md 3.1). The root user's password is not managed either,
// and AWS deletes it only for an AssumeRoot session, which understudy does
// not have, so a root caller that names no user is refused.
func (s *Service) deleteLoginProfile(_ context.Context, c *kernel.Call, in *iamapi.DeleteLoginProfileInput) (*iamapi.DeleteLoginProfileOutput, *awserr.Error) {
	who, err := s.credentialHolder(c, in.UserName)
	if err != nil {
		return nil, err
	}
	var name string
	switch who := who.(type) {
	case accountRoot:
		return nil, errRootLoginProfile()
	case namedUser:
		name = who.name
	}
	return nil, errNoLoginProfile(name)
}
