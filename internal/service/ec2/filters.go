package ec2

import (
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/paging"
)

// attributes are the filters a listing takes, each with the values of an
// item it is matched against (the filter documentation of the model, ec2.md
// 6). tag:<key> and tag-key come from tagsOf instead; tag alone is no
// filter: the documentation uses it as the heading of tag:<key>. A nil
// function is a filter AWS documents over something understudy does not
// hold.
type attributes[T any] map[string]func(T) []string

// matching returns the items every filter matches: one whose values hold a
// pattern of the filter's, where * stands for any run of characters and ?
// for one, and a backslash takes the next character as it is.
func matching[T any](operation string, items []T, filters []ec2api.Filter, known attributes[T], tagsOf func(T) map[string]string) ([]T, *awserr.Error) {
	for _, f := range filters {
		values, err := attributeOf(operation, f, known, tagsOf)
		if err != nil {
			return nil, err
		}
		items = slices.DeleteFunc(slices.Clone(items), func(item T) bool {
			held := values(item)
			return !slices.ContainsFunc(f.Values, func(pattern string) bool {
				return slices.ContainsFunc(held, func(v string) bool { return like(pattern, v) })
			})
		})
	}
	return items, nil
}

// attributeOf returns the values of an item that f is matched against.
func attributeOf[T any](operation string, f ec2api.Filter, known attributes[T], tagsOf func(T) map[string]string) (func(T) []string, *awserr.Error) {
	if f.Name == nil {
		return nil, errInvalidFilter("null")
	}
	if key, ok := strings.CutPrefix(*f.Name, "tag:"); ok {
		return func(item T) []string {
			if v, ok := tagsOf(item)[key]; ok {
				return []string{v}
			}
			return nil
		}, nil
	}
	if *f.Name == "tag-key" {
		return func(item T) []string {
			tags := tagsOf(item)
			keys := make([]string, 0, len(tags))
			for k := range tags {
				keys = append(keys, k)
			}
			return keys
		}, nil
	}
	values, ok := known[*f.Name]
	switch {
	case !ok:
		return nil, errInvalidFilter(*f.Name)
	case values == nil:
		return nil, errNotImplemented("the filter "+*f.Name, operation)
	}
	return values, nil
}

// like reports whether value matches the filter value pattern whole, by
// character.
func like(pattern, value string) bool {
	pat, val := []rune(pattern), []rune(value)
	// star and resume are where to go back to when a later part of the
	// pattern fails: past the last * and one character further into value.
	star, resume := -1, 0
	p, v := 0, 0
	for v < len(val) {
		switch {
		case p < len(pat) && pat[p] == '*':
			star, resume = p+1, v
			p++
			continue
		case p < len(pat) && pat[p] == '?':
			p, v = p+1, v+1
			continue
		case p < len(pat):
			at := p
			if pat[p] == '\\' && p+1 < len(pat) {
				at = p + 1
			}
			if pat[at] == val[v] {
				p, v = at+1, v+1
				continue
			}
		}
		if star < 0 {
			return false
		}
		resume++
		p, v = star, resume
	}
	return !slices.ContainsFunc(pat[p:], func(r rune) bool { return r != '*' })
}

// one is the value list of an attribute an item always has.
func one[T any](value func(T) string) func(T) []string {
	return func(item T) []string { return []string{value(item)} }
}

// always is the value list of an attribute every item has with one value.
func always[T any](value string) func(T) []string {
	return func(T) []string { return []string{value} }
}

// none is the value list of an attribute no item here has, such as an IPv6
// block: AWS matches the filter against nothing on such an item too.
func none[T any](T) []string { return nil }

// page cuts the page of items at token, MaxResults long, in id order;
// without MaxResults it is every item from token on (ec2.md 6). The
// generated validator has refused a MaxResults outside the model's 5 to
// 1000 (switch ec2.paging.max-results-range). page sorts pointers, so that
// every listing shares one copy of the sort code (ADR 0001, amendment
// 2026-11-11).
func page[T any](listing string, items []T, id func(T) string, maxResults *int32, token *string) (paging.Page[*T], *awserr.Error) {
	limit := max(len(items), 1) // a page holds at least one item
	if maxResults != nil {
		limit = int(*maxResults)
	}
	refs := make([]*T, 0, len(items))
	for i := range items {
		refs = append(refs, &items[i])
	}
	p, err := paging.SortedKeyset(paging.Listing("ec2."+listing), refs, func(item *T) string { return id(*item) }, limit, token)
	if err != nil {
		return paging.Page[*T]{}, errInvalidToken()
	}
	return p, nil
}

// named keeps the items whose id is in ids, all of them when ids is empty;
// an id no item has is refused with missing.
func named[T any](items []T, ids []string, id func(T) string, missing func(string) *awserr.Error) ([]T, *awserr.Error) {
	if len(ids) == 0 {
		return items, nil
	}
	for _, want := range ids {
		if !slices.ContainsFunc(items, func(item T) bool { return id(item) == want }) {
			return nil, missing(want)
		}
	}
	return slices.DeleteFunc(slices.Clone(items), func(item T) bool { return !slices.Contains(ids, id(item)) }), nil
}

func boolText(b bool) string { return strconv.FormatBool(b) }
