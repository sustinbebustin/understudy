package policydoc_test

import (
	"encoding/json"
	"maps"
	"net/url"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sustinbebustin/understudy/internal/fuzzseed"
	"github.com/sustinbebustin/understudy/internal/policydoc"
)

// Parsing a policy allocates at most this: the JSON tree and the typed
// document, and the error's quoted excerpts.
const (
	policyFixedBytes   = 1 << 20
	policyBytesPerByte = 1024
)

// listForms rewrites every single string an element may hold as a
// one-element list, the other spelling IAM's grammar gives it
// (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_grammar.html),
// and a lone statement as a list of one.
func listForms(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	statements, ok := doc["Statement"].([]any)
	if !ok {
		statements = []any{doc["Statement"]}
	}
	doc["Statement"] = statements
	for _, s := range statements {
		if st, ok := s.(map[string]any); ok {
			wrapStatement(st)
		}
	}
	return doc
}

// tree is doc as listForms gives its text, built from the typed document
// alone, without Encode or Parse.
func tree(doc policydoc.Document) map[string]any {
	out := map[string]any{}
	if doc.Version != policydoc.VersionAbsent {
		out["Version"] = doc.Version.String()
	}
	if doc.ID != "" {
		out["Id"] = doc.ID
	}
	statements := make([]any, len(doc.Statements))
	for i, st := range doc.Statements {
		statements[i] = statementTree(st)
	}
	out["Statement"] = statements
	return out
}

func statementTree(st policydoc.Statement) map[string]any {
	out := map[string]any{"Effect": st.Effect.String()}
	if st.Sid != "" {
		out["Sid"] = st.Sid
	}
	switch p := st.Principal.(type) {
	case nil:
	case policydoc.Principal:
		out["Principal"] = whoTree(p.Who)
	case policydoc.NotPrincipal:
		out["NotPrincipal"] = whoTree(p.Who)
	}
	switch a := st.Action.(type) {
	case nil:
	case policydoc.Action:
		out["Action"] = anys(a)
	case policydoc.NotAction:
		out["NotAction"] = anys(a)
	}
	switch r := st.Resource.(type) {
	case nil:
	case policydoc.Resource:
		out["Resource"] = anys(r)
	case policydoc.NotResource:
		out["NotResource"] = anys(r)
	}
	if len(st.Condition) > 0 {
		out["Condition"] = conditionTree(st.Condition)
	}
	return out
}

func whoTree(who policydoc.Who) any {
	named, ok := who.(policydoc.Named)
	if !ok {
		return "*"
	}
	out := map[string]any{}
	for key, values := range map[string][]string{"AWS": named.AWS, "CanonicalUser": named.CanonicalUser, "Federated": named.Federated, "Service": named.Service} {
		if values != nil {
			out[key] = anys(values)
		}
	}
	return out
}

func conditionTree(c policydoc.Condition) map[string]any {
	out := map[string]any{}
	for _, clause := range c {
		operator := clause.Operator.String()
		block, ok := out[operator].(map[string]any)
		if !ok {
			block = map[string]any{}
			out[operator] = block
		}
		values := make([]any, len(clause.Values))
		for i, v := range clause.Values {
			switch v := v.(type) {
			case policydoc.StringValue:
				values[i] = string(v)
			case policydoc.BoolValue:
				values[i] = bool(v)
			case policydoc.NumberValue:
				values[i] = json.Number(v)
			}
		}
		block[clause.Key] = values
	}
	return out
}

func anys(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// dropEmpty removes from a listForms tree what a Document does not keep: an
// empty Id or Sid, and a condition or an operator without keys.
func dropEmpty(doc map[string]any) {
	if doc["Id"] == "" {
		delete(doc, "Id")
	}
	statements, ok := doc["Statement"].([]any)
	if !ok {
		return
	}
	for _, s := range statements {
		st, ok := s.(map[string]any)
		if !ok {
			continue
		}
		if st["Sid"] == "" {
			delete(st, "Sid")
		}
		condition, ok := st["Condition"].(map[string]any)
		if !ok {
			continue
		}
		maps.DeleteFunc(condition, func(_ string, block any) bool {
			keys, ok := block.(map[string]any)
			return ok && len(keys) == 0
		})
		if len(condition) == 0 {
			delete(st, "Condition")
		}
	}
}

func wrapStatement(st map[string]any) {
	wrap(st, "Action", "NotAction", "Resource", "NotResource")
	for _, k := range []string{"Principal", "NotPrincipal"} {
		if who, ok := st[k].(map[string]any); ok {
			wrap(who, "AWS", "Federated", "Service", "CanonicalUser")
		}
	}
	condition, ok := st["Condition"].(map[string]any)
	if !ok {
		return
	}
	for _, block := range condition {
		if keys, ok := block.(map[string]any); ok {
			for k := range keys {
				wrap(keys, k)
			}
		}
	}
}

func wrap(obj map[string]any, names ...string) {
	for _, name := range names {
		v, ok := obj[name]
		if _, list := v.([]any); ok && !list {
			obj[name] = []any{v}
		}
	}
}

// FuzzParse parses arbitrary text as a policy: Parse and the validators
// never panic, a refusal carries one of IAM's two messages, an accepted
// document holds what encoding/json reads in the text, survives Encode, and
// means the same with its single strings as lists.
func FuzzParse(f *testing.F) {
	for _, text := range []string{
		`{"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":"s3:*","Resource":"*"}}`,
		`{"Statement":[{"Sid":"","Effect":"Deny","NotPrincipal":{"AWS":["1","2"],"Service":"a"},"NotAction":[],"NotResource":"a"}]}`,
		`{"Statement":[{"Effect":"allow","Principal":"*","Action":"a","Condition":{"ForAllValues:StringEqualsIfExists":{"aws:x":[1,true,"${a}"]},"Null":{"k":false}}}]}`,
		`{"Statement":[{"Effect":"Allow","Condition":{"NumericLessThan":{"a":1e999999},"Bogus":{}}}]}`,
		`{"Statement":[{"Effect":"Allow","Effect":"Deny","Action":"\ud800"}]}`, `{"Statement":[]}`, `{"Statement":[null]}`, `null`, `[]`, `{}{}`,
		strings.Repeat(`{"Statement":`, 11000), strings.Repeat("[", 11000),
	} {
		f.Add([]byte(text))
	}
	for _, x := range fuzzseed.RecordedRequests(f, "iam") {
		body, _ := fuzzseed.Bytes(x.Request.Body)
		if form, err := url.ParseQuery(string(body)); err == nil && form.Get("PolicyDocument") != "" {
			f.Add([]byte(form.Get("PolicyDocument")))
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var doc policydoc.Document
		var perr *policydoc.ParseError
		allocated := fuzzseed.Allocated(func() { doc, perr = policydoc.Parse(b) })
		if limit := uint64(policyFixedBytes + policyBytesPerByte*len(b)); allocated > limit {
			t.Fatalf("parsing %d bytes allocated %d, over %d", len(b), allocated, limit)
		}
		if perr != nil {
			if m := perr.Message(); m != "Syntax errors in policy." && m != "The policy failed legacy parsing" {
				t.Fatalf("Parse(%q) message = %q", b, m)
			}
			return
		}
		for _, validate := range []func(policydoc.Document) *policydoc.ValidationError{
			policydoc.ValidateIdentity, policydoc.ValidateSession, policydoc.ValidateIdentityForm, policydoc.ValidateTrust,
		} {
			if err := validate(doc); err != nil && err.Error() == "" {
				t.Fatalf("a validator refuses %q without saying why", b)
			}
		}
		text := listForms(t, b)
		lists, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		dropEmpty(text)
		if diff := cmp.Diff(text, tree(doc)); diff != "" {
			t.Fatalf("Parse(%q) holds another document (-text +parsed):\n%s", b, diff)
		}
		for name, form := range map[string][]byte{"encoding": policydoc.Encode(doc), "list form": lists} {
			again, perr := policydoc.Parse(form)
			if perr != nil {
				t.Fatalf("Parse accepts %q and refuses its %s %q: %v", b, name, form, perr)
			}
			if diff := cmp.Diff(doc, again); diff != "" {
				t.Fatalf("%q and its %s %q differ:\n%s", b, name, form, diff)
			}
		}
	})
}
