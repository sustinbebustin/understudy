package ses_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/sesapi"
	"github.com/sustinbebustin/understudy/internal/api/sesv2api"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/service/ses"
)

// pairsAsked is q's pairs as "action resource", in order; "*" for a pair
// on any resource.
func pairsAsked(q kernel.AuthzQuery) []string {
	out := make([]string, 0, len(q.Pairs))
	for _, p := range q.Pairs {
		on := "*"
		if r, ok := p.Resource.(kernel.ResourceARN); ok {
			on = r.ARN.String()
		}
		out = append(out, p.Action.String()+" "+on)
	}
	return out
}

// A send that names a configuration set is authorized on its sender's
// identity and then on the set, configuration-set/<name>
// (iam-enforcement-surfaces.md 10.6): AWS's service reference lists
// configuration-set among the resources of ses:SendEmail,
// ses:SendTemplatedEmail and ses:SendRawEmail, and the developer guide's
// application policy grants the send on identity/* and on
// configuration-set/default-example_com, "because SES checks permission
// for it on every send from your domain". The set is the request's
// ConfigurationSetName, else a raw message's X-SES-CONFIGURATION-SET
// header (ses.md 8); when both are given the member counts, as it does
// for the send itself (inferred).
//
// Inferred, switch ses.authorize.configuration-set, SES-34 unrecorded: the
// identity is asked first; a set that does not exist is asked about all
// the same, before the handler looks for it; a send that names no set is
// asked on the identity alone, also when the identity's default set
// applies to it; and a template is never asked about.
func TestSendsAreAuthorizedOnTheConfigurationSetTheyName(t *testing.T) {
	const template = "receipt"
	headed := mime("body\r\n", "From: "+sender, "To: "+simulator, "X-SES-CONFIGURATION-SET: orders")
	plain := mime("body\r\n", "From: "+sender, "To: "+simulator)
	v1Raw := func(data []byte, set *string) *sesapi.SendRawEmailInput {
		in := rawEmail(data)
		in.ConfigurationSetName = set
		return in
	}
	v2Raw := func(data []byte, set *string) *sesv2api.SendEmailInput {
		return &sesv2api.SendEmailInput{ConfigurationSetName: set, Content: sesv2api.EmailContent{Raw: &sesv2api.RawMessage{Data: data}}}
	}
	for _, tc := range []struct {
		name string
		// op is the operation asked about and action the action it is
		// authorized as.
		op, action string
		// sets are the configuration sets the send is authorized on, after
		// its sender's identity.
		sets []string
		send func(h *harness)
	}{
		{"v1 SendEmail, the member", "ses.SendEmail", "ses:SendEmail", []string{"orders"}, func(h *harness) {
			in := email(sender, simulator)
			in.ConfigurationSetName = new("orders")
			must(h, sesapi.OpSendEmail, in)
		}},
		{"v1 SendTemplatedEmail, the member", "ses.SendTemplatedEmail", "ses:SendTemplatedEmail", []string{"orders"}, func(h *harness) {
			must(h, sesapi.OpSendTemplatedEmail, &sesapi.SendTemplatedEmailInput{
				Source: sender, Destination: sesapi.Destination{ToAddresses: []string{simulator}},
				Template: template, TemplateData: "{}", ConfigurationSetName: new("orders"),
			})
		}},
		{"v1 SendRawEmail, the member", "ses.SendRawEmail", "ses:SendRawEmail", []string{"orders"}, func(h *harness) {
			must(h, sesapi.OpSendRawEmail, v1Raw(plain, new("orders")))
		}},
		{"v1 SendRawEmail, the header", "ses.SendRawEmail", "ses:SendRawEmail", []string{"orders"}, func(h *harness) {
			must(h, sesapi.OpSendRawEmail, v1Raw(headed, nil))
		}},
		{"v1 SendRawEmail, the member over the header", "ses.SendRawEmail", "ses:SendRawEmail", []string{"audit"}, func(h *harness) {
			must(h, sesapi.OpSendRawEmail, v1Raw(headed, new("audit")))
		}},
		{"v2 Simple, the member", "sesv2.SendEmail", "ses:SendEmail", []string{"orders"}, func(h *harness) {
			in := simpleEmail(sender, simulator)
			in.ConfigurationSetName = new("orders")
			must(h, sesv2api.OpSendEmail, in)
		}},
		{"v2 Template, the member and no template ARN", "sesv2.SendEmail", "ses:SendEmail", []string{"orders"}, func(h *harness) {
			in := simpleEmail(sender, simulator)
			in.ConfigurationSetName = new("orders")
			in.Content = sesv2api.EmailContent{Template: &sesv2api.Template{TemplateName: new(template), TemplateData: new("{}")}}
			must(h, sesv2api.OpSendEmail, in)
		}},
		{"v2 Raw, the member", "sesv2.SendEmail", "ses:SendRawEmail", []string{"orders"}, func(h *harness) {
			must(h, sesv2api.OpSendEmail, v2Raw(plain, new("orders")))
		}},
		{"v2 Raw, the header", "sesv2.SendEmail", "ses:SendRawEmail", []string{"orders"}, func(h *harness) {
			must(h, sesv2api.OpSendEmail, v2Raw(headed, nil))
		}},
		{"a set that does not exist", "ses.SendEmail", "ses:SendEmail", []string{"missing"}, func(h *harness) {
			in := email(sender, simulator)
			in.ConfigurationSetName = new("missing")
			_, err := call(h, sesapi.OpSendEmail, in)
			wantErr(h, err, sesapi.IdentityConfigurationSetDoesNotExistException(), setMissingText("missing"))
		}},
		{"no set", "ses.SendEmail", "ses:SendEmail", nil, func(h *harness) {
			must(h, sesapi.OpSendEmail, email(sender, simulator))
		}},
		{"no set, a raw send", "ses.SendRawEmail", "ses:SendRawEmail", nil, func(h *harness) {
			must(h, sesapi.OpSendRawEmail, v1Raw(plain, nil))
		}},
		{"the identity's default set", "sesv2.SendEmail", "ses:SendEmail", nil, func(h *harness) {
			h.putDefaultSet(sender, new("orders"))
			if got := h.sentSet(simpleEmail(sender, simulator)); got != "orders" {
				h.Fatalf("the send recorded set %q, want the sender's default orders", got)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &refusals{got: map[string][]kernel.AuthzQuery{}}
			runVerified(t, ses.Options{}, func(h *harness) {
				h.createSet("orders")
				h.createSet("audit")
				must(h, sesapi.OpCreateTemplate, &sesapi.CreateTemplateInput{Template: sesapi.Template{TemplateName: template, SubjectPart: new("s"), TextPart: new("b")}})
				tc.send(h)

				want := make([]string, 0, 1+len(tc.sets))
				want = append(want, tc.action+" "+h.identityARN(sender))
				for _, set := range tc.sets {
					want = append(want, tc.action+" "+h.setARN(set))
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				asked := r.got[tc.op]
				if len(asked) != 1 {
					h.Fatalf("%s was asked about %d times, want once", tc.op, len(asked))
				}
				if got := pairsAsked(asked[0]); !slices.Equal(got, want) {
					h.Errorf("step 8 asked about %q, want exactly %q in that order", got, want)
				}
			}, kerneltest.Authorizer(r))
		})
	}
}

// Switches lists ses.authorize.configuration-set, inferred, with the
// iam-enforcement-surfaces.md 10.6 anchor and SES-34, governing the v1
// sends (it governs v2 SendEmail too, which, being another service's
// operation, it does not list). Its value says what a send is authorized
// on and what it is not; its reason names the unrecorded case and the two
// sources that disagree about the default set.
// TestSendsAreAuthorizedOnTheConfigurationSetTheyName fails when the
// behaviour leaves the value.
func TestConfigurationSetAuthorizationSwitch(t *testing.T) {
	const value = "a send that names a configuration set, by ConfigurationSetName or a raw message's X-SES-CONFIGURATION-SET header, " +
		"is authorized on its sender's identity and then on the set; an identity's default configuration set and a template are not authorized"
	run(t, func(h *harness) {
		entries := h.svc.Switches()
		i := slices.IndexFunc(entries, func(e fidelity.Entry) bool { return e.Name == "ses.authorize.configuration-set" })
		if i < 0 {
			h.Fatal("Switches omits ses.authorize.configuration-set")
		}
		e := entries[i]
		if e.Value != value || e.Label != evidence.Inferred || e.Record != "SES-34" || e.Ref != "docs/research/iam-enforcement-surfaces.md#10.6" {
			h.Errorf("ses.authorize.configuration-set = %+v", e)
		}
		if want := []string{"ses.SendEmail", "ses.SendRawEmail", "ses.SendTemplatedEmail"}; !slices.Equal(e.Ops, want) {
			h.Errorf("ses.authorize.configuration-set governs %q, want %q", e.Ops, want)
		}
		reason, unsettled := e.Settles.(fidelity.NoScenario)
		if !unsettled || !strings.Contains(reason.Reason, "SES-34") || !strings.Contains(reason.Reason, "default") {
			h.Errorf("ses.authorize.configuration-set is settled by %+v, want SES-34 unrecorded and the default-set disagreement named", e.Settles)
		}
	})
}
