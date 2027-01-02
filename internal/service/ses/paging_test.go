package ses_test

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/sesapi"
	"github.com/sustinbebustin/understudy/internal/api/sesv2api"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/paging/pagingtest"
	"github.com/sustinbebustin/understudy/internal/service/ses"
	"github.com/sustinbebustin/understudy/internal/store"
)

// domainsOnly is the v2 Filter that keeps domain identities.
var domainsOnly = map[sesv2api.IdentityFilterKey]string{
	sesv2api.IdentityFilterKeyIdentityType: string(sesv2api.IdentityTypeDomain),
}

// keptSets is the v2 Filter that keeps the configuration sets named
// "keep-...".
var keptSets = map[sesv2api.ConfigurationSetFilterKey]string{
	sesv2api.ConfigurationSetFilterKeyConfigurationSetNameContains: "keep-",
}

// inTurn calls v1 and v2 by turns, v1 first: both APIs write the one store
// every listing reads (SES-12, ses.md 2.3), so each listing pages what both
// made.
func inTurn(v1, v2 func(name string)) func(name string) {
	n := 0
	return func(name string) {
		n++
		if n%2 == 1 {
			v1(name)
			return
		}
		v2(name)
	}
}

func (h *harness) createEmailTemplateNamed(name string) {
	h.Helper()
	h.createEmailTemplate(name, sesv2api.EmailTemplateContent{})
}

func (h *harness) createTemplateNamed(name string) {
	h.Helper()
	h.createTemplate(sesapi.Template{TemplateName: name})
}

func (h *harness) createSetV2(name string) {
	h.Helper()
	must(h, sesv2api.OpCreateConfigurationSet, &sesv2api.CreateConfigurationSetInput{ConfigurationSetName: name})
}

func (h *harness) createDomainV2(name string) {
	h.Helper()
	h.createIdentity(name)
}

func (h *harness) verifyDomainNamed(name string) {
	h.Helper()
	h.verifyDomain(name)
}

// pager reads one page of a listing as a client does: the names of at most
// size items from token (the first page when it is nil), and the token of
// the page after.
type pager func(size int32, token *string) (names []string, next *string)

// namesOf is the name of each of items.
func namesOf[T any](items []T, name func(T) string) []string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = name(item)
	}
	return names
}

func (h *harness) listTemplates(size int32, token *string) (names []string, next *string) {
	h.Helper()
	out := must(h, sesapi.OpListTemplates, &sesapi.ListTemplatesInput{MaxItems: &size, NextToken: token})
	return namesOf(out.TemplatesMetadata, func(m sesapi.TemplateMetadata) string { return *m.Name }), out.NextToken
}

func (h *harness) listEmailTemplates(size int32, token *string) (names []string, next *string) {
	h.Helper()
	out := must(h, sesv2api.OpListEmailTemplates, &sesv2api.ListEmailTemplatesInput{PageSize: &size, NextToken: token})
	return namesOf(out.TemplatesMetadata, func(m sesv2api.EmailTemplateMetadata) string { return *m.TemplateName }), out.NextToken
}

func (h *harness) listIdentities(kind *sesapi.IdentityType) pager {
	return func(size int32, token *string) ([]string, *string) {
		h.Helper()
		out := must(h, sesapi.OpListIdentities, &sesapi.ListIdentitiesInput{IdentityType: kind, MaxItems: &size, NextToken: token})
		return out.Identities, out.NextToken
	}
}

func (h *harness) listEmailIdentities(filter map[sesv2api.IdentityFilterKey]string) pager {
	return func(size int32, token *string) ([]string, *string) {
		h.Helper()
		out := must(h, sesv2api.OpListEmailIdentities, &sesv2api.ListEmailIdentitiesInput{Filter: filter, PageSize: &size, NextToken: token})
		return namesOf(out.EmailIdentities, func(info sesv2api.IdentityInfo) string { return *info.IdentityName }), out.NextToken
	}
}

func (h *harness) listSets(size int32, token *string) (names []string, next *string) {
	h.Helper()
	out := must(h, sesapi.OpListConfigurationSets, &sesapi.ListConfigurationSetsInput{MaxItems: &size, NextToken: token})
	return namesOf(out.ConfigurationSets, func(cs sesapi.ConfigurationSet) string { return cs.Name }), out.NextToken
}

func (h *harness) listSetsV2(filter map[sesv2api.ConfigurationSetFilterKey]string) pager {
	return func(size int32, token *string) ([]string, *string) {
		h.Helper()
		out := must(h, sesv2api.OpListConfigurationSets, &sesv2api.ListConfigurationSetsInput{Filter: filter, PageSize: &size, NextToken: token})
		return out.ConfigurationSets, out.NextToken
	}
}

// pagedListing is one SES listing, driven as a client drives it.
type pagedListing struct {
	name string
	of   func(h *harness) pagingtest.Listing
}

// pagedListings are the six SES listings, the three that take a filter
// also under one that leaves out every second item, so a token must seek
// among the items the filter keeps.
func pagedListings() []pagedListing {
	templates := func(h *harness, page pager) pagingtest.Listing {
		create := inTurn(h.createTemplateNamed, h.createEmailTemplateNamed)
		return pagingtest.Listing{
			Add: func(name string) string { create(name); return name },
			Remove: func(name string) {
				must(h, sesapi.OpDeleteTemplate, &sesapi.DeleteTemplateInput{TemplateName: name})
			},
			Page: page,
		}
	}
	// identities lists domains <name>.example. With noise, each comes with
	// an address <name>@noise.example the listing's filter leaves out.
	identities := func(h *harness, noise bool, page pager) pagingtest.Listing {
		create := inTurn(h.verifyDomainNamed, h.createDomainV2)
		return pagingtest.Listing{
			Add: func(name string) string {
				create(name + ".example")
				if noise {
					h.verifyEmail(name + "@noise.example")
				}
				return name + ".example"
			},
			Remove: func(id string) {
				must(h, sesv2api.OpDeleteEmailIdentity, &sesv2api.DeleteEmailIdentityInput{EmailIdentity: id})
			},
			Page: page,
		}
	}
	// sets lists configuration sets keep-<name>. With noise, each comes
	// with a set drop-<name> the listing's filter leaves out.
	sets := func(h *harness, noise bool, page pager) pagingtest.Listing {
		create := inTurn(h.createSet, h.createSetV2)
		return pagingtest.Listing{
			Add: func(name string) string {
				create("keep-" + name)
				if noise {
					create("drop-" + name)
				}
				return "keep-" + name
			},
			Remove: func(name string) {
				must(h, sesapi.OpDeleteConfigurationSet, &sesapi.DeleteConfigurationSetInput{ConfigurationSetName: name})
			},
			Page: page,
		}
	}
	return []pagedListing{
		{"ses ListTemplates", func(h *harness) pagingtest.Listing { return templates(h, h.listTemplates) }},
		{"ses ListIdentities", func(h *harness) pagingtest.Listing { return identities(h, false, h.listIdentities(nil)) }},
		{"ses ListIdentities IdentityType", func(h *harness) pagingtest.Listing {
			return identities(h, true, h.listIdentities(new(sesapi.IdentityTypeDomain)))
		}},
		{"ses ListConfigurationSets", func(h *harness) pagingtest.Listing { return sets(h, false, h.listSets) }},
		{"sesv2 ListEmailTemplates", func(h *harness) pagingtest.Listing { return templates(h, h.listEmailTemplates) }},
		{"sesv2 ListEmailIdentities", func(h *harness) pagingtest.Listing { return identities(h, false, h.listEmailIdentities(nil)) }},
		{"sesv2 ListEmailIdentities Filter", func(h *harness) pagingtest.Listing {
			return identities(h, true, h.listEmailIdentities(domainsOnly))
		}},
		{"sesv2 ListConfigurationSets", func(h *harness) pagingtest.Listing { return sets(h, false, h.listSetsV2(nil)) }},
		{"sesv2 ListConfigurationSets Filter", func(h *harness) pagingtest.Listing { return sets(h, true, h.listSetsV2(keptSets)) }},
	}
}

// Every SES listing, paged while the item each token names, an item
// already served and a new item come and go between pages, serves each item
// once and skips none present throughout. The rule is understudy's own
// (internal/paging); what AWS does when an identity, template or
// configuration set is created or deleted between pages is unrecorded
// (ses.md 5.3).
func TestListingsSurviveChangesBetweenPages(t *testing.T) {
	for _, l := range pagedListings() {
		t.Run(l.name, func(t *testing.T) {
			run(t, func(h *harness) {
				pagingtest.SurvivesChanges(h, l.of(h), 10, 3)
			})
		})
	}
}

// walk follows page's tokens two items at a time and returns every item.
func walk(h *harness, page pager) []string {
	h.Helper()
	var all []string
	var token *string
	for range 100 {
		items, next := page(2, token)
		all = append(all, items...)
		if next == nil {
			return all
		}
		token = next
	}
	h.Fatalf("the listing did not end; it served %q", all)
	return nil
}

// Paging by key keeps each listing's order. Templates and configuration
// sets list in creation order through both APIs, whatever their names and
// though all were created at one instant (the order is understudy's;
// AWS's is unrecorded). Identities list by name descending, and ascending
// under a v2 Filter (each inferred from the one page SES-14 recorded,
// ses.md 5.3, 5.4).
func TestListingsKeepTheirOrder(t *testing.T) {
	run(t, func(h *harness) {
		created := []string{"q", "c", "x", "a", "m"}
		createTemplate := inTurn(h.createTemplateNamed, h.createEmailTemplateNamed)
		createSet := inTurn(h.createSet, h.createSetV2)
		createDomain := inTurn(h.verifyDomainNamed, h.createDomainV2)
		for _, name := range created {
			createTemplate(name)
			createSet(name)
			createDomain(name + ".example")
		}
		ascending := []string{"a.example", "c.example", "m.example", "q.example", "x.example"}
		descending := slices.Clone(ascending)
		slices.Reverse(descending)
		for _, tc := range []struct {
			listing string
			page    pager
			want    []string
		}{
			{"ses ListTemplates", h.listTemplates, created},
			{"sesv2 ListEmailTemplates", h.listEmailTemplates, created},
			{"ses ListConfigurationSets", h.listSets, created},
			{"sesv2 ListConfigurationSets", h.listSetsV2(nil), created},
			{"ses ListIdentities", h.listIdentities(nil), descending},
			{"sesv2 ListEmailIdentities", h.listEmailIdentities(nil), descending},
			{"sesv2 ListEmailIdentities Filter", h.listEmailIdentities(domainsOnly), ascending},
		} {
			if got := walk(h, tc.page); !slices.Equal(got, tc.want) {
				h.Errorf("%s in pages of 2 = %q, want %q", tc.listing, got, tc.want)
			}
		}
	})
}

// The v1 model sets no constraint on a domain's name, and understudy stores
// one named "" (what AWS answers is unrecorded). Sorting last in the
// descending listings, it is an item a token has to name: the page before
// it issues a token, and that token resumes at it.
func TestListingsPageAnIdentityNamedEmpty(t *testing.T) {
	run(t, func(h *harness) {
		h.verifyDomain("b.example")
		h.verifyDomain("")
		for _, tc := range []struct {
			listing string
			page    pager
		}{
			{"ses ListIdentities", h.listIdentities(nil)},
			{"sesv2 ListEmailIdentities", h.listEmailIdentities(nil)},
		} {
			first, token := tc.page(1, nil)
			if !slices.Equal(first, []string{"b.example"}) || token == nil {
				h.Fatalf("%s first page of 1 = %q, token %v; want [b.example] and a token", tc.listing, first, token)
			}
			if rest, next := tc.page(1, token); !slices.Equal(rest, []string{""}) || next != nil {
				h.Errorf("%s second page = %q, token %v; want the identity named \"\" and no token", tc.listing, rest, next)
			}
		}
	})
}

// tokenListing is one listing as a token reaches it.
type tokenListing struct {
	op string
	// refusal is the error identity a token the listing did not issue
	// answers: InvalidParameterValue on v1, BadRequestException on v2.
	refusal awserr.Identity
	// page is the NextToken of the page of size items token starts, or the
	// listing's refusal of token.
	page func(h *harness, size *int32, token *string) (*string, *awserr.Error)
}

// nextToken runs list operation op and reads its output's NextToken.
func nextToken[In, Out any](h *harness, op kernel.Op[In, Out], in *In, next func(*Out) *string) (*string, *awserr.Error) {
	out, err := call(h, op, in)
	if err != nil {
		return nil, err
	}
	return next(out), nil
}

func tokenListings() []tokenListing {
	return []tokenListing{
		{"ListTemplates", sesapi.IdentityInvalidParameterValue(), func(h *harness, size *int32, token *string) (*string, *awserr.Error) {
			return nextToken(h, sesapi.OpListTemplates, &sesapi.ListTemplatesInput{MaxItems: size, NextToken: token},
				func(o *sesapi.ListTemplatesOutput) *string { return o.NextToken })
		}},
		{"ListIdentities", sesapi.IdentityInvalidParameterValue(), func(h *harness, size *int32, token *string) (*string, *awserr.Error) {
			return nextToken(h, sesapi.OpListIdentities, &sesapi.ListIdentitiesInput{MaxItems: size, NextToken: token},
				func(o *sesapi.ListIdentitiesOutput) *string { return o.NextToken })
		}},
		{"ListConfigurationSets", sesapi.IdentityInvalidParameterValue(), func(h *harness, size *int32, token *string) (*string, *awserr.Error) {
			return nextToken(h, sesapi.OpListConfigurationSets, &sesapi.ListConfigurationSetsInput{MaxItems: size, NextToken: token},
				func(o *sesapi.ListConfigurationSetsOutput) *string { return o.NextToken })
		}},
		{"ListEmailTemplates", sesv2api.IdentityBadRequestException(), func(h *harness, size *int32, token *string) (*string, *awserr.Error) {
			return nextToken(h, sesv2api.OpListEmailTemplates, &sesv2api.ListEmailTemplatesInput{PageSize: size, NextToken: token},
				func(o *sesv2api.ListEmailTemplatesOutput) *string { return o.NextToken })
		}},
		{"ListEmailIdentities", sesv2api.IdentityBadRequestException(), func(h *harness, size *int32, token *string) (*string, *awserr.Error) {
			return nextToken(h, sesv2api.OpListEmailIdentities, &sesv2api.ListEmailIdentitiesInput{PageSize: size, NextToken: token},
				func(o *sesv2api.ListEmailIdentitiesOutput) *string { return o.NextToken })
		}},
		{"ListConfigurationSets", sesv2api.IdentityBadRequestException(), func(h *harness, size *int32, token *string) (*string, *awserr.Error) {
			return nextToken(h, sesv2api.OpListConfigurationSets, &sesv2api.ListConfigurationSetsInput{PageSize: size, NextToken: token},
				func(o *sesv2api.ListConfigurationSetsOutput) *string { return o.NextToken })
		}},
	}
}

// A NextToken is understudy's own and opaque, and each listing reads only
// the tokens its own pages issued. Any other is refused: InvalidParameterValue
// on v1 and BadRequestException on v2, naming the token and the operation
// (understudy's text; AWS's answer is unrecorded, ses.md 11.4). That holds
// for text that is no token, for a token of another listing, v1's of the
// same resources included, and for a position, the form of the tokens release
// 0.3.0 issued for all six listings.
func TestListingsRefuseTokensTheyDidNotIssue(t *testing.T) {
	run(t, func(h *harness) {
		for _, name := range []string{"one", "two"} {
			h.createTemplateNamed(name)
			h.createSet(name)
			h.verifyDomain(name + ".example")
		}
		listings := tokenListings()
		issued := make([]string, len(listings))
		for i, l := range listings {
			next, err := l.page(h, new(int32(1)), nil)
			if err != nil || next == nil {
				h.Fatalf("%s of two items in pages of 1 = token %v, error %v; want a NextToken", l.op, next, err)
			}
			if _, err := l.page(h, nil, next); err != nil {
				h.Errorf("%s refused its own token %q: %v", l.op, *next, err)
			}
			issued[i] = *next
		}
		for i, l := range listings {
			// "MQ" is base64url of "1", a position token of release 0.3.0.
			tokens := []string{"forged", "!!", "MQ"}
			tokens = append(tokens, issued[:i]...)
			tokens = append(tokens, issued[i+1:]...)
			for _, token := range tokens {
				_, err := l.page(h, nil, &token)
				wantErr(h, err, l.refusal, "NextToken "+strconv.Quote(token)+" was not returned by "+l.op)
			}
		}
	})
}

// version5Section is a state saved before version 6: three templates and
// three configuration sets, in creation order, without the creation
// sequence version 6 added.
const version5Section = `{"identities":[],` +
	`"templates":[{"name":"zeta","text":"t","api":"ses","created":"2026-11-03T16:42:25Z"},` +
	`{"name":"alpha","text":"t","api":"sesv2","created":"2026-11-03T16:42:25Z"},` +
	`{"name":"mid","text":"t","api":"ses","created":"2026-11-03T16:42:25Z"}],` +
	`"configurationSets":[{"name":"z-set","api":"ses","created":"2026-11-03T16:42:25Z"},` +
	`{"name":"a-set","api":"sesv2","created":"2026-11-03T16:42:25Z"},` +
	`{"name":"m-set","api":"ses","created":"2026-11-03T16:42:25Z"}]}`

// An older section whose data does not decode is refused as one of the
// running version is, naming the section, with nothing loaded.
func TestImportRefusesAnUndecodableOlderSection(t *testing.T) {
	run(t, func(h *harness) {
		h.createTemplateNamed("kept")
		path := h.Scope.Account.String() + "/" + h.Scope.Region.String() + ".json"
		err := h.svc.Import([]store.Section{{Path: path, Version: 5, Data: []byte(`{"templates":7}`)}})
		if e, ok := errors.AsType[*store.SectionError](err); !ok || e.Path != path || e.Defect != store.UndecodableState {
			h.Errorf("Import(an undecodable version 5 section) = %v, want a *store.SectionError naming %s as undecodable", err, path)
		}
		if got := walk(h, h.listTemplates); !slices.Equal(got, []string{"kept"}) {
			h.Errorf("ListTemplates after the refused load = %q, want [kept]", got)
		}
	})
}

// A section of the running version numbers its templates and its
// configuration sets as a store does: each above the one before it, none
// past the section's resourceSeq. The listings page by those numbers, so a
// section numbered otherwise is refused, naming the resource, with nothing
// loaded.
func TestImportRefusesASectionNumberedAsNoStoreNumbers(t *testing.T) {
	const tmpl, set = `"text":"t","api":"ses","created":"2026-11-03T16:42:25Z"}`, `"api":"ses","created":"2026-11-03T16:42:25Z"}`
	for _, tc := range []struct {
		name, data string
		want       ses.StoredSeqError
	}{
		{
			"a template without a sequence",
			`{"identities":[],"templates":[{"name":"a",` + tmpl + `],"resourceSeq":1}`,
			ses.StoredSeqError{Resource: "template", Name: "a", Seq: 0, Before: 0, Last: 1},
		},
		{
			"two templates sharing a sequence",
			`{"identities":[],"templates":[{"name":"a","seq":1,` + tmpl + `,{"name":"b","seq":1,` + tmpl + `],"resourceSeq":2}`,
			ses.StoredSeqError{Resource: "template", Name: "b", Seq: 1, Before: 1, Last: 2},
		},
		{
			"configuration sets out of order",
			`{"identities":[],"configurationSets":[{"name":"a","seq":2,` + set + `,{"name":"b","seq":1,` + set + `],"resourceSeq":2}`,
			ses.StoredSeqError{Resource: "configuration set", Name: "b", Seq: 1, Before: 2, Last: 2},
		},
		{
			"a configuration set past the last sequence",
			`{"identities":[],"configurationSets":[{"name":"a","seq":3,` + set + `],"resourceSeq":2}`,
			ses.StoredSeqError{Resource: "configuration set", Name: "a", Seq: 3, Before: 0, Last: 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run(t, func(h *harness) {
				h.createTemplateNamed("kept")
				path := h.Scope.Account.String() + "/" + h.Scope.Region.String() + ".json"
				err := h.svc.Import([]store.Section{{Path: path, Version: h.svc.SchemaVersion(), Data: []byte(tc.data)}})
				if e, ok := errors.AsType[*ses.StoredSeqError](err); !ok || *e != tc.want {
					h.Errorf("Import = %v, want %+v", err, tc.want)
				}
				if e, ok := errors.AsType[*store.SectionError](err); !ok || e.Path != path {
					h.Errorf("Import = %v, want a *store.SectionError naming %s", err, path)
				}
				if got := walk(h, h.listTemplates); !slices.Equal(got, []string{"kept"}) {
					h.Errorf("ListTemplates after the refused load = %q, want [kept]", got)
				}
			})
		})
	}
}

// A section of version 4 or 5 holds templates and configuration sets
// without a creation sequence. It loads with them numbered in the order it
// saved them, so they list in that order, a token survives the deletion of
// the item it names, and what is created after the load lists last, also
// after the next save and load (ADR 0009, amendment 2026-12-28).
func TestImportNumbersOlderSections(t *testing.T) {
	for _, version := range []int{4, 5} {
		t.Run("version "+strconv.Itoa(version), func(t *testing.T) {
			run(t, func(h *harness) {
				path := h.Scope.Account.String() + "/" + h.Scope.Region.String() + ".json"
				if err := h.svc.Import([]store.Section{{Path: path, Version: version, Data: []byte(version5Section)}}); err != nil {
					h.Fatalf("Import(a version %d section) = %v, want it loaded", version, err)
				}
				for _, tc := range []struct {
					listing string
					page    pager
					want    []string
				}{
					{"ListTemplates", h.listTemplates, []string{"zeta", "alpha", "mid"}},
					{"ListConfigurationSets", h.listSets, []string{"z-set", "a-set", "m-set"}},
				} {
					if got := walk(h, tc.page); !slices.Equal(got, tc.want) {
						h.Errorf("%s after the load = %q, want the saved order %q", tc.listing, got, tc.want)
					}
				}

				first, token := h.listTemplates(1, nil)
				must(h, sesapi.OpDeleteTemplate, &sesapi.DeleteTemplateInput{TemplateName: "zeta"})
				h.createTemplateNamed("beta")
				rest, _ := h.listTemplates(10, token)
				if got, want := slices.Concat(first, rest), []string{"zeta", "alpha", "mid", "beta"}; !slices.Equal(got, want) {
					h.Errorf("ListTemplates paged across a delete and a create = %q, want %q", got, want)
				}

				sections, err := h.svc.Export()
				if err != nil || len(sections) != 1 || sections[0].Version != h.svc.SchemaVersion() {
					h.Fatalf("Export = %+v, %v; want one section of version %d", sections, err, h.svc.SchemaVersion())
				}
				h.svc.Reset(kernel.ResetScope{})
				if err := h.svc.Import(sections); err != nil {
					h.Fatal(err)
				}
				h.createTemplateNamed("aaa")
				if got, want := walk(h, h.listTemplates), []string{"alpha", "mid", "beta", "aaa"}; !slices.Equal(got, want) {
					h.Errorf("ListTemplates after a save and a load = %q, want %q", got, want)
				}
			})
		})
	}
}
