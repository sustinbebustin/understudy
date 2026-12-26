package ses_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/sesapi"
	"github.com/sustinbebustin/understudy/internal/api/sesv2api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/ses"
	"github.com/sustinbebustin/understudy/internal/store"
)

// Export, Reset, Import gives back the identities, the templates, the
// configuration sets with their stored options, the messages and the
// recipient counter, and a domain's two DKIM key lengths apart from each
// other; Resources lists identities, then templates, then
// configuration sets, each in creation order, with the v1 status,
// "template" or "configuration-set" as summary.
func TestSnapshotRoundTrip(t *testing.T) {
	runVerified(t, ses.Options{}, func(h *harness) {
		h.verifyEmail("pending@example.com")
		token := h.verifyDomain("example.org")
		h.createDomainWith("key.example.org", &sesv2api.DkimSigningAttributes{NextSigningKeyLength: new(rsa1024)})
		h.putDkim("key.example.org", sesv2api.DkimSigningAttributesOriginAwsSes, &sesv2api.DkimSigningAttributes{NextSigningKeyLength: new(rsa2048)})
		must(h, sesapi.OpCreateTemplate, &sesapi.CreateTemplateInput{Template: sesapi.Template{TemplateName: "welcome", SubjectPart: new("Hi"), TextPart: new("t")}})
		created := &sesv2api.CreateConfigurationSetInput{
			ConfigurationSetName: "orders",
			TrackingOptions:      &sesv2api.TrackingOptions{CustomRedirectDomain: "click.example.org", HttpsPolicy: new(sesv2api.HttpsPolicyRequire)},
			ReputationOptions:    &sesv2api.ReputationOptions{ReputationMetricsEnabled: true},
		}
		must(h, sesv2api.OpCreateConfigurationSet, created)
		in := email(sender, recipient)
		in.ConfigurationSetName = new("orders")
		id := must(h, sesapi.OpSendEmail, in).MessageId

		sections, err := h.svc.Export()
		if err != nil || len(sections) != 1 {
			h.Fatalf("Export = %d sections, %v; want one for the scope", len(sections), err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if got := h.svc.Scopes(); len(got) != 0 {
			h.Fatalf("Scopes after Reset = %v, want none", got)
		}
		if got := h.attributes(sender, "pending@example.com"); len(got) != 0 {
			h.Fatalf("after Reset the identities remain: %v", got)
		}
		if got := h.quota().SentLast24Hours; got != 0 {
			h.Errorf("SentLast24Hours = %v after Reset, want 0", got)
		}
		// A load imports under the gate's exclusive side.
		release := h.Kernel.Gate().Exclusive()
		err = h.svc.Import(sections)
		release()
		if err != nil {
			h.Fatal(err)
		}
		if got := h.status(sender); got != sesapi.VerificationStatusSuccess {
			h.Errorf("%s = %q after the load, want Success", sender, got)
		}
		if got := h.status("pending@example.com"); got != sesapi.VerificationStatusPending {
			h.Errorf("pending@example.com = %q after the load, want Pending", got)
		}
		if a := h.attributes("example.org")["example.org"]; a.VerificationToken == nil || *a.VerificationToken != token {
			h.Errorf("domain token after the load = %v, want %q", a.VerificationToken, token)
		}
		wantKeyLengths(h, "after the load", h.getIdentity("key.example.org").DkimAttributes, rsa2048, rsa1024)
		if got := messageIDs(h.sends()); !slices.Equal(got, []string{id}) {
			h.Errorf("sends after the load = %q, want [%s]", got, id)
		}
		if got := h.sends()[0].ConfigurationSet; got != "orders" {
			h.Errorf("configuration set of the loaded send = %q, want orders", got)
		}
		set := must(h, sesv2api.OpGetConfigurationSet, &sesv2api.GetConfigurationSetInput{ConfigurationSetName: "orders"})
		if tr := set.TrackingOptions; tr == nil || tr.CustomRedirectDomain != "click.example.org" || tr.HttpsPolicy == nil || *tr.HttpsPolicy != sesv2api.HttpsPolicyRequire {
			h.Errorf("TrackingOptions after the load = %+v, want %+v", tr, created.TrackingOptions)
		}
		if rep := set.ReputationOptions; rep == nil || !rep.ReputationMetricsEnabled {
			h.Errorf("ReputationOptions after the load = %+v, want metrics enabled", rep)
		}
		if got := h.quota().SentLast24Hours; got != 1 {
			h.Errorf("SentLast24Hours = %v after the load, want 1", got)
		}
		tmpl := must(h, sesapi.OpGetTemplate, &sesapi.GetTemplateInput{TemplateName: "welcome"}).Template
		if tmpl == nil || tmpl.SubjectPart == nil || *tmpl.SubjectPart != "Hi" {
			h.Errorf("template after the load = %+v", tmpl)
		}

		resources := h.svc.Resources(h.Scope)
		got := make([]string, 0, len(resources))
		for _, r := range resources {
			got = append(got, r.ARN.String()+" "+r.Summary)
		}
		want := []string{
			h.identityARN(sender) + " Success",
			h.identityARN(verifiedDomain) + " Success",
			h.identityARN("pending@example.com") + " Pending",
			h.identityARN("example.org") + " Pending",
			h.identityARN("key.example.org") + " Pending",
			"arn:aws:ses:us-east-1:000000000000:template/welcome template",
			h.setARN("orders") + " configuration-set",
		}
		if !slices.Equal(got, want) {
			h.Errorf("Resources = %q\nwant %q", got, want)
		}
		if r := h.v2.Resources(h.Scope); r != nil {
			h.Errorf("the v2 view lists %v, want nothing", r)
		}
		if s, err := h.v2.Export(); s != nil || err != nil {
			h.Errorf("the v2 view exports %v, %v; want nothing", s, err)
		}
	})
}

// Import refuses a section of a version it does not read: newer than the
// running one, or older than the oldest it declares.
func TestImportRefusesAnotherVersion(t *testing.T) {
	run(t, func(h *harness) {
		h.verifyEmail(sender)
		sections, err := h.svc.Export()
		if err != nil || len(sections) == 0 {
			h.Fatalf("Export = %d sections, %v", len(sections), err)
		}
		for _, version := range []int{h.svc.SchemaVersion() + 1, h.svc.OldestSchemaVersion() - 1} {
			other := slices.Clone(sections)
			for i := range other {
				other[i].Version = version
			}
			if _, ok := errors.AsType[*store.VersionMismatchError](h.svc.Import(other)); !ok {
				h.Errorf("Import of a version %d section did not answer *store.VersionMismatchError", version)
			}
		}
	})
}

// version4Section is the state 0.2.1 saves for a domain v2 created: version
// 4, without the key lengths version 5 added.
const version4Section = `{"evicted":0,"identities":[{"api":"sesv2","created":"2026-11-03T16:42:25Z",` +
	`"dkimTokens":["q47p0umfkl40negvskt0mtyg6dmwrz85","b0d6ygv4cwo1zcepftdznidjojv5apid","kj5k6s55vw98genp7zeuid7qdkk50dms"],` +
	`"domainToken":"PbGE9A2qnBa/belFpsMUSiJ2VK2PyINGx+cLSt0SPwk=","kind":"Domain","name":"example.org",` +
	`"status":{"kind":"Pending","since":"2026-11-03T16:42:25Z"}}],"sendingPaused":false}`

// A version 4 section loads with the key lengths every domain had before
// version 5, 2048 both, and a length set after the load is kept by the next
// save (ADR 0009, amendment 2026-12-26).
func TestImportReadsAVersion4Section(t *testing.T) {
	run(t, func(h *harness) {
		if h.svc.OldestSchemaVersion() != 4 {
			h.Errorf("OldestSchemaVersion = %d, want 4", h.svc.OldestSchemaVersion())
		}
		path := h.Scope.Account.String() + "/" + h.Scope.Region.String() + ".json"
		if err := h.svc.Import([]store.Section{{Path: path, Version: 4, Data: []byte(version4Section)}}); err != nil {
			h.Fatalf("Import(a version 4 section) = %v, want it loaded", err)
		}
		d := h.getIdentity("example.org").DkimAttributes
		wantKeyLengths(h, "after the load", d, rsa2048, rsa2048)
		if len(d.Tokens) != 3 || d.Tokens[0] != "q47p0umfkl40negvskt0mtyg6dmwrz85" {
			h.Errorf("tokens after the load = %q, want the saved ones", d.Tokens)
		}

		h.putDkim("example.org", sesv2api.DkimSigningAttributesOriginAwsSes, &sesv2api.DkimSigningAttributes{NextSigningKeyLength: new(rsa1024)})
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		wantKeyLengths(h, "after the next save and load", h.getIdentity("example.org").DkimAttributes, rsa1024, rsa2048)
	})
}

// A loaded snapshot re-arms expiry: an identity Pending at save time turns
// Failed at its original deadline (ses.md 5.2, the deadline
// read from EmailVerificationExpiry).
func TestRearmRestoresExpiry(t *testing.T) {
	run(t, func(h *harness) {
		const addr = "pending@example.com"
		h.verifyEmail(addr)
		half := ses.EmailVerificationExpiry / 2
		h.advance(half)
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		h.svc.Rearm(h.Clock.Now())
		h.advance(ses.EmailVerificationExpiry - half - 1)
		if got := h.status(addr); got != sesapi.VerificationStatusPending {
			h.Fatalf("before the original deadline %s = %q, want Pending", addr, got)
		}
		h.advance(1)
		if got := h.status(addr); got != sesapi.VerificationStatusFailed {
			h.Errorf("at the original deadline %s = %q, want Failed", addr, got)
		}
	})
}

// A reset scoped to one Region leaves the others (kernel.ResetScope), and
// Scopes lists the scopes that hold state through both views.
func TestResetIsScoped(t *testing.T) {
	run(t, func(h *harness) {
		h.verifyEmail(sender)
		east := h.Scope
		h.Scope.Region = westRegion(h)
		h.verifyEmail(sender)
		if got := h.v2.Scopes(); len(got) != 2 || !slices.Equal(got, h.svc.Scopes()) {
			h.Errorf("Scopes: v1 %v, v2 %v; want both Regions in each", h.svc.Scopes(), got)
		}
		h.svc.Reset(kernel.ResetScope{Regions: []aws.Region{h.Scope.Region}})
		if got := h.attributes(sender); len(got) != 0 {
			h.Errorf("us-west-2 still holds %v after its reset", got)
		}
		h.Scope = east
		if got := h.status(sender); got != sesapi.VerificationStatusPending {
			h.Errorf("us-east-1 %s = %q after the us-west-2 reset, want Pending", sender, got)
		}
	})
}

// Switches lists the five Options switches with their Ref and Record,
// each Value the String of the value in effect, so flipping one
// through Options changes the entry. The two whose default SES-12 and
// SES-08 recorded are labelled aws-recorded, the rest inferred.
func TestSwitchesListTheOptionsSwitches(t *testing.T) {
	type row struct {
		ref, record, def, flipped string
		label                     evidence.Label
	}
	want := map[string]row{
		"ses.store.shared-v1-v2":            {"docs/research/ses.md#23-decision", "SES-12", ses.StoreShared.String(), ses.StoreSeparate.String(), evidence.AWSRecorded},
		"ses.message-id.format":             {"docs/research/ses.md#47-messageid", "SES-07", ses.MessageIDTimestamped.String(), ses.MessageIDRandom.String(), evidence.Inferred},
		"ses.error.unverified.text":         {"docs/research/ses.md#61-sandbox-rules-per-send", "SES-01, SES-03", ses.UnverifiedHashOrder.String(), ses.UnverifiedRecipientsFirst.String(), evidence.Inferred},
		"ses.verification.unknown-identity": {"docs/research/ses.md#53-v1-identity-operations", "SES-08", ses.UnknownIdentityOmitted.String(), ses.UnknownIdentityNotStarted.String(), evidence.AWSRecorded},
		"ses.raw.envelope":                  {"docs/research/ses.md#42-v1-sendrawemail", "SES-20", ses.RawEnvelopeDestinations.String(), ses.RawEnvelopeUnion.String(), evidence.Inferred},
	}
	check := func(h *harness, flipped bool) {
		entries := h.svc.Switches()
		for name, w := range want {
			i := slices.IndexFunc(entries, func(e fidelity.Entry) bool { return e.Name == name })
			if i < 0 {
				h.Errorf("Switches omits %s", name)
				continue
			}
			e := entries[i]
			value := w.def
			if flipped {
				value = w.flipped
			}
			if e.Value != value || e.Label != w.label || e.Ref != w.ref || e.Record != w.record {
				h.Errorf("%s = %+v, want value %q, %s, Ref %s, Record %s", name, e, value, w.label, w.ref, w.record)
			}
		}
	}
	run(t, func(h *harness) { check(h, false) })
	runWith(t, ses.Options{
		Store: ses.StoreSeparate, MessageID: ses.MessageIDRandom, UnverifiedText: ses.UnverifiedRecipientsFirst,
		UnknownIdentity: ses.UnknownIdentityNotStarted, RawEnvelope: ses.RawEnvelopeUnion,
	}, func(h *harness) { check(h, true) })
}

// Every bound operation whose generated list holds more than one ses
// action decides which of them its calls use (iam-enforcement-surfaces.md
// 10.2).
func TestEveryMultiActionOperationDeclaresItsActions(t *testing.T) {
	run(t, func(h *harness) {
		for _, svc := range []*registry.Service{sesapi.Service(), sesv2api.Service()} {
			if got := kerneltest.UndeclaredActions(h.Kernel, svc); len(got) != 0 {
				h.Errorf("%s operations without an actions decision: %v", svc.ID, got)
			}
		}
	})
}

// Identity operations touch the identity ARN, so the
// journal names the identity a call acted on.
func TestIdentityOperationsTouchTheIdentityARN(t *testing.T) {
	run(t, func(h *harness) {
		h.verifyEmail(sender)
		h.createIdentity("example.org")
		must(h, sesv2api.OpGetEmailIdentity, &sesv2api.GetEmailIdentityInput{EmailIdentity: "example.org"})
		must(h, sesapi.OpDeleteIdentity, &sesapi.DeleteIdentityInput{Identity: sender})
		for _, c := range []struct{ svc, op, identity string }{
			{"ses", "VerifyEmailIdentity", sender},
			{"sesv2", "CreateEmailIdentity", "example.org"},
			{"sesv2", "GetEmailIdentity", "example.org"},
			{"ses", "DeleteIdentity", sender},
		} {
			calls := h.apiCalls(c.svc, c.op)
			if len(calls) != 1 {
				h.Errorf("%s.%s journaled %d times, want 1", c.svc, c.op, len(calls))
				continue
			}
			wantTouches(h, calls[0].Resources, h.identityARN(c.identity))
		}
	})
}

// Operations outside the slice stay unbound and answer 501 (invariant 3),
// including the first calls the LocalStack refusal checks make that
// understudy still refuses: CreateConfigurationSetEventDestination
// (test_ses.py L817, and the event-destination fixture after L545) and
// CreateReceiptRuleSet (L350), localstack@8b9a79f
// tests/aws/services/ses/test_ses.py. Event destinations stay unbound
// with a configuration set existing or not.
func TestOutOfScopeOperationsAnswerNotImplemented(t *testing.T) {
	run(t, func(h *harness) {
		h.createSet("set")
		for _, name := range []string{"set", "missing"} {
			_, err := call(h, sesapi.OpCreateConfigurationSetEventDestination, &sesapi.CreateConfigurationSetEventDestinationInput{
				ConfigurationSetName: name,
				EventDestination:     sesapi.EventDestination{Name: "dest", MatchingEventTypes: []sesapi.EventType{sesapi.EventTypeSend}},
			})
			wantCode(h, err, awserr.NotImplemented())
		}
		_, err := call(h, sesapi.OpCreateReceiptRuleSet, &sesapi.CreateReceiptRuleSetInput{RuleSetName: "rules"})
		wantCode(h, err, awserr.NotImplemented())
	})
}
