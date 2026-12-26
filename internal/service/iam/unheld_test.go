package iam_test

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/protocol/awsquery"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/iam"
)

// listing is what a listing of credentials answered: how many it holds,
// its paging members, and its body on the wire.
type listing struct {
	items     int
	truncated bool
	marker    *string
	body      string
}

// page names the user a credential listing is for, nil for the caller, and
// the Marker it resumes at.
type page struct {
	user   *string
	marker *string
}

// listAs runs the listing op as p and reads its answer with read.
func listAs[In, Out any, Wire interface {
	*Out
	smithy.Serializable
}](h *harness, p identity.Principal, op kernel.Op[In, Out], in *In, read func(*Out) listing) (listing, *awserr.Error) {
	h.Helper()
	out, err := callAs(h, p, op, in)
	if err != nil {
		return listing{}, err
	}
	l := read(out)
	resp, err := awsquery.Codec{}.Encode(op.Descriptor(), "req", Wire(out), http.StatusOK)
	if err != nil {
		h.Fatalf("Encode %s: %s %s", op.Descriptor().ID.Name, err.ID.QueryCode, err.Message)
	}
	l.body = string(resp.Body)
	return l, nil
}

// userListing is a listing of one kind of credential a user holds, a kind
// understudy does not implement. element is its list member, sent even
// when empty where the model requires it.
type userListing struct {
	op       string
	element  string
	required bool
	list     func(h *harness, p identity.Principal, pg page) (listing, *awserr.Error)
}

// userListings are the four listings that name a user, or default to the
// caller (the model's UserName is optional on each): SSH public keys, MFA
// devices, signing certificates and service-specific credentials.
func userListings() []userListing {
	return []userListing{
		{
			op: "ListSSHPublicKeys", element: "SSHPublicKeys",
			list: func(h *harness, p identity.Principal, pg page) (listing, *awserr.Error) {
				return listAs(h, p, iamapi.OpListSSHPublicKeys, &iamapi.ListSSHPublicKeysInput{UserName: pg.user, Marker: pg.marker},
					func(o *iamapi.ListSSHPublicKeysOutput) listing {
						return listing{items: len(o.SSHPublicKeys), truncated: o.IsTruncated, marker: o.Marker}
					})
			},
		},
		{
			op: "ListMFADevices", element: "MFADevices", required: true,
			list: func(h *harness, p identity.Principal, pg page) (listing, *awserr.Error) {
				return listAs(h, p, iamapi.OpListMFADevices, &iamapi.ListMFADevicesInput{UserName: pg.user, Marker: pg.marker},
					func(o *iamapi.ListMFADevicesOutput) listing {
						return listing{items: len(o.MFADevices), truncated: o.IsTruncated, marker: o.Marker}
					})
			},
		},
		{
			op: "ListSigningCertificates", element: "Certificates", required: true,
			list: func(h *harness, p identity.Principal, pg page) (listing, *awserr.Error) {
				return listAs(h, p, iamapi.OpListSigningCertificates, &iamapi.ListSigningCertificatesInput{UserName: pg.user, Marker: pg.marker},
					func(o *iamapi.ListSigningCertificatesOutput) listing {
						return listing{items: len(o.Certificates), truncated: o.IsTruncated, marker: o.Marker}
					})
			},
		},
		{
			op: "ListServiceSpecificCredentials", element: "ServiceSpecificCredentials",
			list: func(h *harness, p identity.Principal, pg page) (listing, *awserr.Error) {
				return listAs(h, p, iamapi.OpListServiceSpecificCredentials, &iamapi.ListServiceSpecificCredentialsInput{UserName: pg.user, Marker: pg.marker},
					func(o *iamapi.ListServiceSpecificCredentialsOutput) listing {
						return listing{items: len(o.ServiceSpecificCredentials), truncated: o.IsTruncated, marker: o.Marker}
					})
			},
		},
	}
}

// listVirtualMFADevices lists the account's virtual MFA devices, which no
// user is named for.
func listVirtualMFADevices(h *harness, p identity.Principal, in *iamapi.ListVirtualMFADevicesInput) (listing, *awserr.Error) {
	return listAs(h, p, iamapi.OpListVirtualMFADevices, in, func(o *iamapi.ListVirtualMFADevicesOutput) listing {
		return listing{items: len(o.VirtualMFADevices), truncated: o.IsTruncated, marker: o.Marker}
	})
}

// wantNone fails the test unless l is the answer for none: an empty list,
// not truncated, without a Marker, and with the list's element on the wire
// when the model requires the member (MFADevices, VirtualMFADevices and
// Certificates; iam-sts-kms.md 3.7).
func wantNone(h *harness, op, element string, required bool, l listing, err *awserr.Error) {
	h.Helper()
	if err != nil {
		h.Errorf("%s = %s %q, want an empty list", op, err.ID.QueryCode, err.Message)
		return
	}
	if l.items != 0 || l.truncated || l.marker != nil {
		h.Errorf("%s = %d items, IsTruncated %t, Marker %v; want none, false and no Marker", op, l.items, l.truncated, l.marker)
	}
	if required && !strings.Contains(l.body, "<"+element+"/>") && !strings.Contains(l.body, "<"+element+"></"+element+">") {
		h.Errorf("%s body = %s, want an empty %s element: the model requires the member", op, l.body, element)
	}
}

// wantError fails the test unless err has the Query code and status and a
// message containing text.
func wantError(h *harness, what string, err *awserr.Error, code string, status int, text string) {
	h.Helper()
	switch {
	case err == nil:
		h.Errorf("%s succeeded, want %d %s", what, status, code)
	case err.ID.QueryCode != code || err.ID.Status != status || !strings.Contains(err.Message, text):
		h.Errorf("%s = %d %s %q, want %d %s containing %q", what, err.ID.Status, err.ID.QueryCode, err.Message, status, code, text)
	}
}

func deleteLoginProfile(h *harness, p identity.Principal, user *string) *awserr.Error {
	_, err := callAs(h, p, iamapi.OpDeleteLoginProfile, &iamapi.DeleteLoginProfileInput{UserName: user})
	return err
}

// TestTerraformUserForceDestroy replays the delete of an aws_iam_user with
// force_destroy = true, call for call (tf-remaining.md 3.1): the provider
// lists and removes everything the user may hold before DeleteUser, and
// gives up on any error but NoSuchEntity. For a user that holds none, AWS
// answers each listing with an empty list ("If none exists, the operation
// returns an empty list": the ListSSHPublicKeys, ListSigningCertificates
// and ListServiceSpecificCredentials API references; inferred for the two
// MFA listings) and DeleteLoginProfile with 404 NoSuchEntity
// (iam-sts-kms.md 3.7).
func TestTerraformUserForceDestroy(t *testing.T) {
	run(t, func(h *harness) {
		root := identity.Root{Account: h.Scope.Account}
		user := new("fd-user")
		must(h, iamapi.OpCreateUser, &iamapi.CreateUserInput{UserName: *user, Path: new("/svc/")})

		if groups := must(h, iamapi.OpListGroupsForUser, &iamapi.ListGroupsForUserInput{UserName: *user}).Groups; len(groups) != 0 {
			t.Errorf("ListGroupsForUser = %+v, want none", groups)
		}
		if names := must(h, iamapi.OpListUserPolicies, &iamapi.ListUserPoliciesInput{UserName: *user}).PolicyNames; len(names) != 0 {
			t.Errorf("ListUserPolicies = %v, want none", names)
		}
		if attached := must(h, iamapi.OpListAttachedUserPolicies, &iamapi.ListAttachedUserPoliciesInput{UserName: *user}).AttachedPolicies; len(attached) != 0 {
			t.Errorf("ListAttachedUserPolicies = %+v, want none", attached)
		}
		if keys := must(h, iamapi.OpListAccessKeys, &iamapi.ListAccessKeysInput{UserName: user}).AccessKeyMetadata; len(keys) != 0 {
			t.Errorf("ListAccessKeys = %+v, want none", keys)
		}

		listings := userListings()
		sshKeys, mfaDevices, certificates, credentials := listings[0], listings[1], listings[2], listings[3]
		l, err := sshKeys.list(h, root, page{user: user})
		wantNone(h, sshKeys.op, sshKeys.element, sshKeys.required, l, err)
		// The provider lists the account's assigned virtual devices and
		// picks the user's own.
		l, err = listVirtualMFADevices(h, root, &iamapi.ListVirtualMFADevicesInput{AssignmentStatus: new(iamapi.AssignmentStatusTypeAssigned)})
		wantNone(h, "ListVirtualMFADevices", "VirtualMFADevices", true, l, err)
		l, err = mfaDevices.list(h, root, page{user: user})
		wantNone(h, mfaDevices.op, mfaDevices.element, mfaDevices.required, l, err)
		// The provider reads this answer by its code alone.
		wantError(h, "DeleteLoginProfile of a user without a password", deleteLoginProfile(h, root, user), "NoSuchEntity", http.StatusNotFound, "")
		l, err = certificates.list(h, root, page{user: user})
		wantNone(h, certificates.op, certificates.element, certificates.required, l, err)
		l, err = credentials.list(h, root, page{user: user})
		wantNone(h, credentials.op, credentials.element, credentials.required, l, err)

		must(h, iamapi.OpDeleteUser, &iamapi.DeleteUserInput{UserName: *user})
		fails(h, iamapi.OpGetUser, &iamapi.GetUserInput{UserName: user}, "NoSuchEntity", "The user with name fd-user cannot be found.")
	})
}

// The five operations that name a user answer 404 NoSuchEntity for one IAM
// does not hold, the error each declares, with the user text of
// iam-sts-kms.md 3.4.
func TestUnheldCredentialsOfAMissingUser(t *testing.T) {
	run(t, func(h *harness) {
		root := identity.Root{Account: h.Scope.Account}
		const text = "The user with name ghost cannot be found."
		for _, ul := range userListings() {
			_, err := ul.list(h, root, page{user: new("ghost")})
			wantError(h, ul.op+" of a missing user", err, "NoSuchEntity", http.StatusNotFound, text)
		}
		wantError(h, "DeleteLoginProfile of a missing user", deleteLoginProfile(h, root, new("ghost")), "NoSuchEntity", http.StatusNotFound, text)
	})
}

// UserName is optional on the five operations (the model), and IAM then
// acts on whoever signed the request: "If none is specified, the UserName
// field is determined implicitly based on the AWS access key used to sign
// the request" (the ListSSHPublicKeys API reference; iam-sts-kms.md 3.7).
// An IAM user is answered for itself, and a role session, which has no
// user, is told to name one, as ListAccessKeys answers both. The account
// root lists none: ListSigningCertificates "works for access keys under
// the AWS account", and understudy manages no credential of the root.
func TestUnheldCredentialsDefaultToTheCaller(t *testing.T) {
	run(t, func(h *harness) {
		root := identity.Root{Account: h.Scope.Account}
		must(h, iamapi.OpCreateUser, &iamapi.CreateUserInput{UserName: "self", Path: new("/svc/")})
		key := must(h, iamapi.OpCreateAccessKey, &iamapi.CreateAccessKeyInput{UserName: new("self")}).AccessKey
		self, _ := h.Identity.Resolve(key.AccessKeyId)
		r := h.role("r")
		session := identity.AssumedRole{Account: h.Scope.Account, Role: identity.RoleRef{Name: "r", Path: "/", ID: r.RoleId}, Session: "s", Source: identity.FromAssumeRole{}}

		for _, ul := range userListings() {
			l, err := ul.list(h, self, page{})
			wantNone(h, ul.op+" as the user", ul.element, ul.required, l, err)
			l, err = ul.list(h, root, page{})
			wantNone(h, ul.op+" as the root", ul.element, ul.required, l, err)
			_, err = ul.list(h, session, page{})
			wantError(h, ul.op+" as a role session", err, "ValidationError", http.StatusBadRequest, "Must specify userName")
		}

		// The answer names the user that signed.
		wantError(h, "DeleteLoginProfile as the user", deleteLoginProfile(h, self, nil), "NoSuchEntity", http.StatusNotFound, "self")
		wantError(h, "DeleteLoginProfile as a role session", deleteLoginProfile(h, session, nil), "ValidationError", http.StatusBadRequest, "Must specify userName")
		// AWS deletes the root user's password only for an AssumeRoot
		// session ("When you make this request with root user credentials,
		// you must use an AssumeRoot session to omit the user name", the
		// DeleteLoginProfile API reference). understudy holds no root
		// password and has no such session, so it refuses.
		wantError(h, "DeleteLoginProfile as the root", deleteLoginProfile(h, root, nil), "NotImplemented", http.StatusNotImplemented, "root user")

		// ListVirtualMFADevices names no user, so every caller lists the
		// account's, under each assignment status.
		for _, status := range []*iamapi.AssignmentStatusType{nil, new(iamapi.AssignmentStatusTypeAny), new(iamapi.AssignmentStatusTypeAssigned), new(iamapi.AssignmentStatusTypeUnassigned)} {
			for name, p := range map[string]identity.Principal{"the root": root, "the user": self, "a role session": session} {
				l, err := listVirtualMFADevices(h, p, &iamapi.ListVirtualMFADevicesInput{AssignmentStatus: status})
				wantNone(h, "ListVirtualMFADevices as "+name, "VirtualMFADevices", true, l, err)
			}
		}
	})
}

// A listing of none never issues a Marker, so one a client sends is not
// "the value of the Marker element in the response that you received" (the
// API references) and answers InvalidInput, as it does on every IAM
// listing here (the text is inferred). MaxItems is read and changes
// nothing.
func TestUnheldCredentialsRefuseAMarkerNoResponseIssued(t *testing.T) {
	run(t, func(h *harness) {
		root := identity.Root{Account: h.Scope.Account}
		must(h, iamapi.OpCreateUser, &iamapi.CreateUserInput{UserName: "u"})
		for _, ul := range userListings() {
			_, err := ul.list(h, root, page{user: new("u"), marker: new("not-issued")})
			wantError(h, ul.op+" with a Marker", err, "InvalidInput", http.StatusBadRequest, "Invalid Marker")
		}
		_, err := listVirtualMFADevices(h, root, &iamapi.ListVirtualMFADevicesInput{Marker: new("not-issued")})
		wantError(h, "ListVirtualMFADevices with a Marker", err, "InvalidInput", http.StatusBadRequest, "Invalid Marker")
		l, err := listVirtualMFADevices(h, root, &iamapi.ListVirtualMFADevicesInput{MaxItems: new(int32(1))})
		wantNone(h, "ListVirtualMFADevices with MaxItems", "VirtualMFADevices", true, l, err)
		got := must(h, iamapi.OpListSSHPublicKeys, &iamapi.ListSSHPublicKeysInput{UserName: new("u"), MaxItems: new(int32(1))})
		if len(got.SSHPublicKeys) != 0 || got.IsTruncated {
			t.Errorf("ListSSHPublicKeys with MaxItems = %+v, want none", got)
		}
		// The groups of a user are a listing of none too.
		fails(h, iamapi.OpListGroupsForUser, &iamapi.ListGroupsForUserInput{UserName: "u", Marker: new("not-issued")}, "InvalidInput", "Invalid Marker")
	})
}

// ListServiceSpecificCredentials refuses the two members whose answer does
// not follow from "the user has none": AllUsers, which "cannot be specified
// together with UserName" and whose refusal is unrecorded, and ServiceName,
// for which AWS declares NotSupportedService without saying which services
// it names (the ListServiceSpecificCredentials API reference;
// iam-sts-kms.md 3.7). Each answers 501 NotImplemented naming the member,
// understudy's refusal of what it does not implement (ADR 0003).
func TestListServiceSpecificCredentialsRefusesAllUsersAndServiceName(t *testing.T) {
	run(t, func(h *harness) {
		must(h, iamapi.OpCreateUser, &iamapi.CreateUserInput{UserName: "u"})
		for name, in := range map[string]*iamapi.ListServiceSpecificCredentialsInput{
			"AllUsers":                   {AllUsers: new(true)},
			"AllUsers false":             {AllUsers: new(false)},
			"AllUsers with UserName":     {AllUsers: new(true), UserName: new("u")},
			"AllUsers of a missing user": {AllUsers: new(true), UserName: new("ghost")},
		} {
			_, err := call(h, iamapi.OpListServiceSpecificCredentials, in)
			wantError(h, "ListServiceSpecificCredentials with "+name, err, "NotImplemented", http.StatusNotImplemented, "AllUsers")
		}
		_, err := call(h, iamapi.OpListServiceSpecificCredentials, &iamapi.ListServiceSpecificCredentialsInput{UserName: new("u"), ServiceName: new("codecommit.amazonaws.com")})
		wantError(h, "ListServiceSpecificCredentials with ServiceName", err, "NotImplemented", http.StatusNotImplemented, "ServiceName")
	})
}

// Under an Authorizer the five operations that name a user are asked about
// that user's ARN, its path read from IAM's state, and name it "user
// <name>" in a denial, as the other operations on a user are
// (iam-enforcement-surfaces.md 5.3): the Service Authorization Reference
// authorizes each on the user resource type. ListVirtualMFADevices names
// no resource there, so it is asked about its action alone, on any
// resource. A denial of it names arn:aws:iam::<account>:mfa/, as AWS's
// denial of ListRoles names arn:aws:iam::<account>:role/ (IAM-ENF-10);
// for mfa/ that is inferred (iam-sts-kms.md 3.7).
func TestUnheldCredentialsAreAuthorizedOnTheUser(t *testing.T) {
	gate := &roleGate{}
	runGated(t, gate, func(h *harness) {
		root := identity.Root{Account: h.Scope.Account}
		must(h, iamapi.OpCreateUser, &iamapi.CreateUserInput{UserName: "u", Path: new("/svc/")})
		user := kernel.ResourceARN{ARN: parseARN(h, "arn:aws:iam::000000000000:user/svc/u")}
		asked := func(do func()) []kernel.AuthzQuery {
			gate.denyRole(aws.ARN{}, "")
			do()
			gate.mu.Lock()
			defer gate.mu.Unlock()
			return slices.Clone(gate.asked)
		}
		onUser := func(action string) []kernel.AuthzQuery {
			return []kernel.AuthzQuery{{Pairs: []kernel.Pair{{Action: registry.IAMAction{Prefix: "iam", Name: action}, Resource: user, DenialResource: "user u"}}}}
		}

		for _, ul := range userListings() {
			got := asked(func() {
				if _, err := ul.list(h, root, page{user: new("u")}); err != nil {
					t.Errorf("%s = %s %q", ul.op, err.ID.QueryCode, err.Message)
				}
			})
			if want := onUser(ul.op); !reflect.DeepEqual(got, want) {
				t.Errorf("%s asked %+v, want only %+v", ul.op, got, want)
			}
		}
		got := asked(func() {
			wantError(h, "DeleteLoginProfile", deleteLoginProfile(h, root, new("u")), "NoSuchEntity", http.StatusNotFound, "")
		})
		if want := onUser("DeleteLoginProfile"); !reflect.DeepEqual(got, want) {
			t.Errorf("DeleteLoginProfile asked %+v, want only %+v", got, want)
		}
		got = asked(func() {
			if _, err := listVirtualMFADevices(h, root, &iamapi.ListVirtualMFADevicesInput{}); err != nil {
				t.Errorf("ListVirtualMFADevices = %s %q", err.ID.QueryCode, err.Message)
			}
		})
		want := []kernel.AuthzQuery{{Pairs: []kernel.Pair{{
			Action: registry.IAMAction{Prefix: "iam", Name: "ListVirtualMFADevices"}, Resource: kernel.AnyResource{}, DenialResource: "arn:aws:iam::000000000000:mfa/",
		}}}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ListVirtualMFADevices asked %+v, want only %+v", got, want)
		}
	})
}

// The answers no AWS document states are registered switches, labelled
// inferred until IAM-CRED-01 is recorded (iam-sts-kms.md 3.7, 6.2): the
// empty list of the two MFA listings, the text of DeleteLoginProfile's
// NoSuchEntity, and what a role session that names no user is answered on
// the five operations that default to the caller. The last two are reported
// as the handlers send them.
func TestUnheldCredentialSwitches(t *testing.T) {
	kerneltest.Run(t, func(k *kerneltest.K) {
		svc := iam.New(k.Deps(iamapi.Service()), iam.Options{})
		h := &harness{K: k}
		must(h, iamapi.OpCreateUser, &iamapi.CreateUserInput{UserName: "u"})
		_, err := call(h, iamapi.OpDeleteLoginProfile, &iamapi.DeleteLoginProfileInput{UserName: new("u")})
		if err == nil {
			t.Fatal("DeleteLoginProfile succeeded, want NoSuchEntity")
		}
		r := h.role("r")
		session := identity.AssumedRole{Account: h.Scope.Account, Role: identity.RoleRef{Name: "r", Path: "/", ID: r.RoleId}, Session: "s", Source: identity.FromAssumeRole{}}
		_, noUser := callAs(h, session, iamapi.OpListSSHPublicKeys, &iamapi.ListSSHPublicKeysInput{})
		if noUser == nil {
			t.Fatal("ListSSHPublicKeys as a role session that names no user succeeded, want ValidationError")
		}
		// value is the value a switch reports, with the user named where
		// it names one.
		want := map[string]struct {
			value string
			ops   []string
		}{
			"iam.mfa-devices.none":           {value: "empty-list", ops: []string{"iam.ListMFADevices", "iam.ListVirtualMFADevices"}},
			"iam.login-profile.missing-text": {value: err.Message, ops: []string{"iam.DeleteLoginProfile"}},
			"iam.credentials.non-user-caller": {
				value: noUser.ID.QueryCode + ": " + noUser.Message,
				ops:   []string{"iam.DeleteLoginProfile", "iam.ListMFADevices", "iam.ListSSHPublicKeys", "iam.ListServiceSpecificCredentials", "iam.ListSigningCertificates"},
			},
		}
		var seen []string
		for _, e := range svc.Switches() {
			w, ok := want[e.Name]
			if !ok {
				continue
			}
			seen = append(seen, e.Name)
			if got := strings.Replace(e.Value, "<name>", "u", 1); got != w.value || !slices.Equal(e.Ops, w.ops) {
				t.Errorf("switch %s = %q governing %v, want %q governing %v", e.Name, e.Value, e.Ops, w.value, w.ops)
			}
			if e.Label != evidence.Inferred || e.Record != "IAM-CRED-01" || e.Ref != "docs/research/iam-sts-kms.md#3.7" {
				t.Errorf("switch %s = %s, %s, %s; want inferred, settled by IAM-CRED-01, citing iam-sts-kms.md 3.7", e.Name, e.Label, e.Record, e.Ref)
			}
			if _, unrecorded := e.Settles.(fidelity.NoScenario); !unrecorded {
				t.Errorf("switch %s Settles = %+v, want no scenario: nothing is recorded", e.Name, e.Settles)
			}
		}
		if len(seen) != len(want) {
			t.Errorf("IAM reports the switches %v, want iam.mfa-devices.none, iam.login-profile.missing-text and iam.credentials.non-user-caller", seen)
		}
	}, kerneltest.Services(iamapi.Service()))
}

// A coverage note says what its operation answers without a source (ADR
// 0003): each of the five operations that default to the caller names the
// switch for a role session that names no user, and ListVirtualMFADevices
// says which resource its denial names and that the name is inferred.
func TestUnheldCredentialNotesSayWhatIsInferred(t *testing.T) {
	run(t, func(h *harness) {
		const (
			nonUser    = "a role session that names no user answers ValidationError, as ListAccessKeys does, inferred (iam.credentials.non-user-caller)"
			collection = "under iam.enforce a denial names arn:aws:iam::<account>:mfa/, inferred from AWS's denial of ListRoles (IAM-ENF-10), and is evaluated on \"*\" (iam.denial.list-resource)"
		)
		for name, text := range map[string]string{
			"ListSSHPublicKeys":              nonUser,
			"ListMFADevices":                 nonUser,
			"ListSigningCertificates":        nonUser,
			"ListServiceSpecificCredentials": nonUser,
			"DeleteLoginProfile":             nonUser,
			"ListVirtualMFADevices":          collection,
		} {
			op, ok := iamapi.Service().Operation(name)
			if !ok {
				t.Fatalf("IAM has no operation %s", name)
			}
			bound, ok := h.Kernel.Bindings().Status(op).(kernel.Bound)
			if !ok {
				t.Errorf("%s is unbound", name)
				continue
			}
			if c, partial := bound.Coverage.(registry.Partial); !partial || !strings.Contains(c.Note, text) {
				t.Errorf("%s coverage = %#v, want Partial containing %q", name, bound.Coverage, text)
			}
		}
	})
}

// "None exists" is the true answer only while nothing makes one (ADR 0003:
// an unimplemented operation stays unbound): each operation that would give
// a user such a credential, or a group, answers 501. Binding one makes the
// matching listing a fake until it lists what was made.
func TestNothingMakesAnUnheldCredential(t *testing.T) {
	run(t, func(h *harness) {
		for _, c := range []struct{ makes, answersNone string }{
			{"UploadSSHPublicKey", "ListSSHPublicKeys"},
			{"EnableMFADevice", "ListMFADevices"},
			{"CreateVirtualMFADevice", "ListVirtualMFADevices"},
			{"UploadSigningCertificate", "ListSigningCertificates"},
			{"CreateServiceSpecificCredential", "ListServiceSpecificCredentials"},
			{"CreateLoginProfile", "DeleteLoginProfile"},
			{"AddUserToGroup", "ListGroupsForUser"},
		} {
			for _, name := range []string{c.makes, c.answersNone} {
				op, ok := iamapi.Service().Operation(name)
				if !ok {
					t.Fatalf("IAM has no operation %s", name)
				}
				if _, bound := h.Kernel.Bindings().Status(op).(kernel.Bound); bound != (name == c.answersNone) {
					t.Errorf("%s bound = %t: %s answers that none exists, which holds only while %s is unbound", name, bound, c.answersNone, c.makes)
				}
			}
		}
	})
}
