package ses_test

import (
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/sesv2api"
	"github.com/sustinbebustin/understudy/internal/aws"
)

const (
	rsa1024 = sesv2api.DkimSigningKeyLengthRsa1024Bit
	rsa2048 = sesv2api.DkimSigningKeyLengthRsa2048Bit
)

// createDomainWith creates domain through v2 with attrs.
func (h *harness) createDomainWith(domain string, attrs *sesv2api.DkimSigningAttributes) *sesv2api.CreateEmailIdentityOutput {
	h.Helper()
	return must(h, sesv2api.OpCreateEmailIdentity, &sesv2api.CreateEmailIdentityInput{EmailIdentity: domain, DkimSigningAttributes: attrs})
}

// putDkim sets domain's DKIM signing attributes through v2.
func (h *harness) putDkim(domain string, origin sesv2api.DkimSigningAttributesOrigin, attrs *sesv2api.DkimSigningAttributes) *sesv2api.PutEmailIdentityDkimSigningAttributesOutput {
	h.Helper()
	return must(h, sesv2api.OpPutEmailIdentityDkimSigningAttributes, &sesv2api.PutEmailIdentityDkimSigningAttributesInput{
		EmailIdentity: domain, SigningAttributesOrigin: origin, SigningAttributes: attrs,
	})
}

// wantKeyLengths checks the next and current key length of a domain's DKIM
// attributes.
func wantKeyLengths(h *harness, what string, d *sesv2api.DkimAttributes, next, current sesv2api.DkimSigningKeyLength) {
	h.Helper()
	if d == nil || d.NextSigningKeyLength == nil || d.CurrentSigningKeyLength == nil {
		h.Errorf("%s: DKIM = %+v, want both key lengths", what, d)
		return
	}
	if *d.NextSigningKeyLength != next || *d.CurrentSigningKeyLength != current {
		h.Errorf("%s: next %s, current %s; want %s and %s", what, *d.NextSigningKeyLength, *d.CurrentSigningKeyLength, next, current)
	}
}

// The key length asked for reads back as the next one: 2048 at creation,
// then 1024 after the update, as Terraform's acceptance test
// TestAccSESV2EmailIdentity_nextSigningKeyLength reads it from AWS
// (provider, ses.md 5.4), and 1024 at creation, which the developer guide
// documents ("DKIM 2048 by default unless you specify 1024", ses.md 5.4).
// The current length is inferred: that of the pair the creation generated,
// since understudy never generates another (ses.md 5.4, SES-32).
func TestNextSigningKeyLengthReadsBack(t *testing.T) {
	run(t, func(h *harness) {
		h.createDomainWith("long.example.org", &sesv2api.DkimSigningAttributes{NextSigningKeyLength: new(rsa2048)})
		wantKeyLengths(h, "created with 2048", h.getIdentity("long.example.org").DkimAttributes, rsa2048, rsa2048)
		h.putDkim("long.example.org", sesv2api.DkimSigningAttributesOriginAwsSes, &sesv2api.DkimSigningAttributes{NextSigningKeyLength: new(rsa1024)})
		wantKeyLengths(h, "changed to 1024", h.getIdentity("long.example.org").DkimAttributes, rsa1024, rsa2048)

		out := h.createDomainWith("short.example.org", &sesv2api.DkimSigningAttributes{NextSigningKeyLength: new(rsa1024)})
		wantKeyLengths(h, "the create with 1024", out.DkimAttributes, rsa1024, rsa1024)
		wantKeyLengths(h, "created with 1024", h.getIdentity("short.example.org").DkimAttributes, rsa1024, rsa1024)
	})
}

// A put that names no key length asks for no other one, so the last one
// asked for stays (inferred, ses.md 5.4, SES-32).
func TestPutWithoutAKeyLengthKeepsIt(t *testing.T) {
	run(t, func(h *harness) {
		h.createDomainWith("example.org", &sesv2api.DkimSigningAttributes{NextSigningKeyLength: new(rsa1024)})
		h.putDkim("example.org", sesv2api.DkimSigningAttributesOriginExternal,
			&sesv2api.DkimSigningAttributes{DomainSigningSelector: new("sel"), DomainSigningPrivateKey: new("a2V5")})
		h.putDkim("example.org", sesv2api.DkimSigningAttributesOriginAwsSes, nil)
		wantKeyLengths(h, "after BYODKIM and back", h.getIdentity("example.org").DkimAttributes, rsa1024, rsa1024)
	})
}

// The DKIM domains of the AWS General Reference (aws-doc, ses.md 5.4):
// SigningHostedZone is dkim.<region>.amazonses.com in 17 Regions and
// dkim.amazonses.com in "All other regions", of which us-east-2 is
// recorded (SES-13). The create, the read and the put name the same zone.
func TestSigningHostedZoneFollowsTheRegion(t *testing.T) {
	regions, err := aws.KnownRegions().WithExtra("us-gov-east-1", "us-gov-west-1")
	if err != nil {
		t.Fatal(err)
	}
	const global = "dkim.amazonses.com"
	for region, want := range map[string]string{
		"af-south-1":     "dkim.af-south-1.amazonses.com",
		"ap-east-2":      "dkim.ap-east-2.amazonses.com",
		"ap-northeast-3": "dkim.ap-northeast-3.amazonses.com",
		"ap-south-2":     "dkim.ap-south-2.amazonses.com",
		"ap-southeast-3": "dkim.ap-southeast-3.amazonses.com",
		"ap-southeast-4": "dkim.ap-southeast-4.amazonses.com",
		"ap-southeast-5": "dkim.ap-southeast-5.amazonses.com",
		"ap-southeast-6": "dkim.ap-southeast-6.amazonses.com",
		"ap-southeast-7": "dkim.ap-southeast-7.amazonses.com",
		"ca-west-1":      "dkim.ca-west-1.amazonses.com",
		"eu-central-2":   "dkim.eu-central-2.amazonses.com",
		"eu-south-1":     "dkim.eu-south-1.amazonses.com",
		"eu-south-2":     "dkim.eu-south-2.amazonses.com",
		"il-central-1":   "dkim.il-central-1.amazonses.com",
		"me-central-1":   "dkim.me-central-1.amazonses.com",
		"mx-central-1":   "dkim.mx-central-1.amazonses.com",
		"us-gov-east-1":  "dkim.us-gov-east-1.amazonses.com",
		"us-east-1":      global,
		"us-east-2":      global,
		"us-west-2":      global,
		"us-gov-west-1":  global,
		"ap-east-1":      global,
		"ap-southeast-2": global,
		"eu-central-1":   global,
		"eu-west-1":      global,
	} {
		r, err := regions.Parse(region)
		if err != nil {
			t.Fatal(err)
		}
		run(t, func(h *harness) {
			h.Scope.Region = r
			created := h.createIdentity("example.org").DkimAttributes
			got := h.getIdentity("example.org").DkimAttributes
			put := h.putDkim("example.org", sesv2api.DkimSigningAttributesOriginAwsSes, nil)
			for call, zone := range map[string]*string{
				"CreateEmailIdentity": created.SigningHostedZone, "GetEmailIdentity": got.SigningHostedZone,
				"PutEmailIdentityDkimSigningAttributes": put.SigningHostedZone,
			} {
				switch {
				case zone == nil:
					h.Errorf("%s: %s has no SigningHostedZone, want %s", region, call, want)
				case *zone != want:
					h.Errorf("%s: %s SigningHostedZone = %s, want %s", region, call, *zone, want)
				}
			}
		})
	}
}

// The recordings cover Easy DKIM domains only. A BYODKIM domain and one v1
// created name no hosted zone, and the create of a BYODKIM domain keeps the
// status GetEmailIdentity reads: what AWS answers there is unrecorded
// (ses.md 5.4, SES-32).
func TestOnlyEasyDKIMDomainsNameAHostedZone(t *testing.T) {
	run(t, func(h *harness) {
		created := h.createDomainWith("byo.example.org", &sesv2api.DkimSigningAttributes{DomainSigningSelector: new("sel"), DomainSigningPrivateKey: new("a2V5")})
		if d := created.DkimAttributes; d == nil || d.SigningHostedZone != nil || d.Status == nil || *d.Status != sesv2api.DkimStatusPending {
			h.Errorf("create of a BYODKIM domain: DKIM = %+v, want PENDING without a hosted zone", d)
		}
		h.verifyDomain("v1.example.org")
		for _, domain := range []string{"byo.example.org", "v1.example.org"} {
			if d := h.getIdentity(domain).DkimAttributes; d == nil || d.SigningHostedZone != nil {
				h.Errorf("GetEmailIdentity(%s) DKIM = %+v, want no hosted zone", domain, d)
			}
		}
	})
}
