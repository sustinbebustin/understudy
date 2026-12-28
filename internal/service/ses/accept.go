package ses

import (
	"context"
	"slices"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/sesapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/blob"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// outgoing is a send that passed the checks needing no state (SendChecks up
// to CheckRecipientCount), ready for the configuration-set, sender, sandbox
// and daily-quota checks.
type outgoing struct {
	api API
	// configurationSet is the configuration set the send names, by member
	// or raw header, nil when none.
	configurationSet *string
	// senders are the addresses that must be verified, as given, in the
	// order the unverified text lists them: Source or From, then ReturnPath
	// (ses.md 6.1, 11.3).
	senders []string
	// envelope is the recipients the sandbox check and the counter use, as
	// given, in request order.
	envelope []string
	// prepare, when set, reads what the send needs from the scope's state
	// before the identity checks: a templated send's stored template.
	prepare func(st *state) *refusal
	// fill writes the message's own fields into its record.
	fill func(r *record)
	// refuse is the answer of a failed check in the send's API.
	refuse func(r *refusal) *awserr.Error
}

// accept runs the configuration-set check, o.prepare, then the sender,
// sandbox-recipient and daily-quota checks, in SendChecks order, on the
// caller's scope; a send that passes them is counted and recorded, and
// accept returns its MessageId. Nothing changes when a check fails.
//
// A send that names no set and takes its sender identity's default
// journals a check-not-run advisory naming that set: step 8 asked about
// the identity alone, since the default is state read here, under the
// write, and AWS's guide says SES checks permission for it on every send
// (iam-enforcement-surfaces.md 10.6; inferred, SES-34).
func (s *Service) accept(ctx context.Context, c *kernel.Call, o outgoing) (string, *awserr.Error) {
	type accepted struct {
		id       string
		released []blob.Ref
		// defaultSet is the sender identity's default configuration set
		// the send took, nil when it named its set or took none.
		defaultSet *aws.ARN
	}
	scope := c.Scope()
	got, err := kernel.Write(c, s.cells, scope, func(st *state, now clock.Instant, _ *kernel.Tx) (accepted, *awserr.Error) {
		if r := s.checkBeforeIdentities(c, st, o); r != nil {
			return accepted{}, o.refuse(r)
		}
		access := s.opts.ProductionAccess.of(scope)
		if r := s.checkIdentities(st, scope.Region, access, o); r != nil {
			return accepted{}, o.refuse(r)
		}
		counted, simulated := tally(o.envelope)
		if access == accessSandbox && float64(st.sentLast24Hours(now)+counted) > SandboxMax24HourSend {
			return accepted{}, o.refuse(&refusal{class: refusalThrottled, text: DailyQuotaText})
		}
		st.count(now, counted)
		r := s.newRecord(c, o.api, KindSend, now)
		r.Envelope = slices.Clone(o.envelope)
		r.Simulator = simulated
		var defaultSet *aws.ARN
		if o.configurationSet != nil {
			r.ConfigurationSet = *o.configurationSet
		} else if name := st.defaultConfigurationSet(s.view(o.api), o.senders); name != "" {
			r.ConfigurationSet = name
			defaultSet = new(configurationSetARN(scope, name))
			c.Touch(*defaultSet)
		}
		o.fill(&r)
		return accepted{id: r.MessageID, released: st.record(r), defaultSet: defaultSet}, nil
	})
	if err != nil {
		return "", err
	}
	s.release(ctx, got.released...)
	if got.defaultSet != nil {
		c.Record(ctx, scope, journal.Advisory{Kind: journal.AdvisoryCheckNotRun, Resource: *got.defaultSet, Text: DefaultSetUncheckedText})
	}
	return got.id, nil
}

// checkBeforeIdentities runs the state checks that precede the sender's:
// CheckConfigurationSet, touching the named set's ARN when it exists,
// CheckAccountSending, then o.prepare.
func (s *Service) checkBeforeIdentities(c *kernel.Call, st *state, o outgoing) *refusal {
	if o.configurationSet != nil {
		arn, r := st.checkConfigurationSet(s.view(o.api), c.Scope(), *o.configurationSet)
		if r != nil {
			return r
		}
		c.Touch(arn)
	}
	if st.SendingPaused {
		return &refusal{class: refusalAccountSendingPaused, text: AccountSendingPausedText}
	}
	if o.prepare != nil {
		return o.prepare(st)
	}
	return nil
}

// tally is how many envelope recipients the quota counts, every one but
// the mailbox simulator's, and the scenario of each simulator recipient,
// nil when there is none (ses.md 6.2, 6.3).
func tally(envelope []string) (counted int, simulated map[string]Scenario) {
	for _, to := range envelope {
		sc, ok := simulatorScenario(addrSpec(to))
		if !ok {
			counted++
			continue
		}
		if simulated == nil {
			simulated = map[string]Scenario{}
		}
		simulated[to] = sc
	}
	return counted, simulated
}

// checkIdentities runs CheckSender and, in the sandbox,
// CheckSandboxRecipients. Every sender must be verified (ses.md 6.1, 5.1);
// in the sandbox every envelope recipient must be verified or a simulator
// address (ses.md 6.1, 6.2). Both failures answer one MessageRejected
// listing each failing identity as given, ordered per switch
// ses.error.unverified.text.
func (s *Service) checkIdentities(st *state, region aws.Region, access sendingAccess, o outgoing) *refusal {
	var senders, recipients []string
	v := s.view(o.api)
	for _, a := range o.senders {
		if st.matchIdentity(v, addrSpec(a), true, nil) == nil {
			senders = append(senders, a)
		}
	}
	if access == accessSandbox {
		for _, a := range o.envelope {
			spec := addrSpec(a)
			if _, sim := simulatorScenario(spec); !sim && st.matchIdentity(v, spec, SandboxRecipientLabels, nil) == nil {
				recipients = append(recipients, a)
			}
		}
	}
	if len(senders) == 0 && len(recipients) == 0 {
		return nil
	}
	var failed []string
	switch s.opts.UnverifiedText {
	case UnverifiedHashOrder:
		failed = hashSetOrder(slices.Concat(senders, recipients))
	case UnverifiedSendersFirst:
		failed = slices.Concat(senders, recipients)
	case UnverifiedRecipientsFirst:
		failed = slices.Concat(recipients, senders)
	}
	return &refusal{class: refusalRejected, text: UnverifiedTextPrefix + strings.ToUpper(region.String()) + ": " + strings.Join(failed, ", ")}
}

// matchIdentity is the Success identity in v that addr-spec addr passes the
// identity rules against (ses.md 5.1), nil when there is none: with any
// +label removed from its local part when labels is set, addr equals an
// email identity, byte for byte, or its domain equals or is a subdomain of
// a domain identity, regardless of case. An email identity wins over a
// domain, and of several domains the most specific one does. Only
// identities eligible reports true for are considered; nil considers all.
func (s *state) matchIdentity(v view, addr string, labels bool, eligible func(*identity) bool) *identity {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return nil
	}
	local, domain := addr[:at], strings.ToLower(addr[at+1:])
	if labels {
		local, _, _ = strings.Cut(local, "+")
	}
	exact := local + addr[at:]
	var byDomain *identity
	longest := -1
	for i := range s.Identities {
		id := &s.Identities[i]
		if _, ok := id.Status.(statusSuccess); !ok || !v.sees(id) || (eligible != nil && !eligible(id)) {
			continue
		}
		switch id.Kind {
		case sesapi.IdentityTypeEmailAddress:
			if id.Name == exact {
				return id
			}
		case sesapi.IdentityTypeDomain:
			d := strings.ToLower(id.Name)
			if (domain == d || strings.HasSuffix(domain, "."+d)) && len(d) > longest {
				byDomain, longest = id, len(d)
			}
		}
	}
	return byDomain
}

// defaultConfigurationSet is the configuration set a send that names none
// records: the default of the verified identity matching its first sender,
// "" when there is none. An address identity's default overrides its
// domain's; of several domains the most specific one counts. An
// unverified identity, and a default naming a set that no longer exists,
// apply nothing (ses.md 8).
func (s *state) defaultConfigurationSet(v view, senders []string) string {
	if len(senders) == 0 {
		return ""
	}
	id := s.matchIdentity(v, addrSpec(senders[0]), true, func(id *identity) bool {
		return id.ConfigurationSet != "" && s.findConfigurationSet(v, id.ConfigurationSet) >= 0
	})
	if id == nil {
		return ""
	}
	return id.ConfigurationSet
}

// simulatorScenario is the scenario of a mailbox simulator addr-spec: the
// domain SimulatorDomain regardless of case, and the local part, with any
// +label removed, exactly one of Scenarios (ses.md 6.2;
// ses.simulator.addresses, SES-19).
func simulatorScenario(addr string) (Scenario, bool) {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 || !strings.EqualFold(addr[at+1:], SimulatorDomain) {
		return "", false
	}
	local, _, _ := strings.Cut(addr[:at], "+")
	if i := slices.Index(Scenarios(), Scenario(local)); i >= 0 {
		return Scenarios()[i], true
	}
	return "", false
}
