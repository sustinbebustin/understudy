package api_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// This file writes requests the way an SDK does, from the Smithy protocol
// specifications (https://smithy.io/2.0/aws/protocols/) and without the
// codecs under test.

// clientRequest is a request before net/http reads it.
type clientRequest struct {
	method, target string
	header         http.Header
	body           []byte
}

func (c clientRequest) http() *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), c.method, c.target, bytes.NewReader(c.body))
	maps.Copy(r.Header, c.header)
	return r
}

// client renders operation inputs in protocol p. It adds an unknown member
// to a document when the draw says so, which every protocol skips on input.
type client struct {
	t *rapid.T
	p ref.ProtocolID
}

func (c client) request(op *registry.Operation, v structValue) clientRequest {
	out := clientRequest{method: http.MethodPost, target: "/", header: http.Header{}}
	switch c.p {
	case ref.AWSJSON10, ref.AWSJSON11:
		out.header.Set("Content-Type", "application/x-amz-json-1.0")
		out.body = c.json(op.Input, v)
	case ref.AWSQuery, ref.EC2Query:
		form := url.Values{"Action": {op.ID.Name}}
		c.formStruct(form, "", op.Input, v)
		out.header.Set("Content-Type", "application/x-www-form-urlencoded")
		out.body = []byte(form.Encode())
	case ref.RPCv2CBOR:
		out.header.Set("Content-Type", "application/cbor")
		out.header.Set("Smithy-Protocol", "rpc-v2-cbor")
		out.body = c.cborStruct(nil, op.Input, v)
	case ref.RESTJSON1, ref.RESTXML:
		c.rest(&out, op, v)
	case ref.Raw:
		c.t.Fatalf("%s: a raw operation has no protocol to write", op.ID)
	}
	return out
}

// text is a scalar as labels, query strings, headers, forms and XML write
// it.
func (c client) text(m *smithy.Member, at location, v any) string {
	switch v := v.(type) {
	case string:
		if at == inHeader && m.Target.MediaType != "" {
			return base64.StdEncoding.EncodeToString([]byte(v))
		}
		return v
	case bool:
		return strconv.FormatBool(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return floatText(v)
	case []byte:
		return base64.StdEncoding.EncodeToString(v)
	case time.Time:
		return timeText(v, timestampFormat(c.p, m, at))
	}
	c.t.Fatalf("%s: a %T has no text form", m.Name, v)
	return ""
}

func floatText(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func timeText(v time.Time, f smithy.TimestampFormat) string {
	switch f {
	case smithy.HTTPDate:
		return v.Format(http.TimeFormat)
	case smithy.EpochSeconds:
		return strconv.FormatFloat(float64(v.UnixMilli())/1000, 'f', -1, 64)
	case smithy.DateTime, smithy.TimestampProtocolDefault:
	}
	return v.Format("2006-01-02T15:04:05.000Z")
}

func (c client) unknownMember() bool { return rapid.Bool().Draw(c.t, "unknown member") }

// json renders a structure as awsJson or restJson1 does; only restJson1
// honors jsonName.
func (c client) json(s *smithy.Schema, v structValue) []byte {
	b, err := json.Marshal(c.jsonStruct(s, v))
	if err != nil {
		c.t.Fatal(err)
	}
	return b
}

func (c client) jsonStruct(s *smithy.Schema, v structValue) map[string]any {
	out := map[string]any{}
	if c.unknownMember() && s.Type == smithy.TypeStructure {
		out["zzUnknown"] = map[string]any{"a": []any{nil, 1.5, "\u2028", map[string]any{}}}
	}
	for _, m := range s.Members {
		mv, ok := v[m.Name]
		if !ok || m.HTTP != nil {
			continue
		}
		name := m.Name
		if c.p == ref.RESTJSON1 {
			name = cmp.Or(m.JSONName, m.Name)
		}
		out[name] = c.jsonValue(m, mv)
	}
	return out
}

func (c client) jsonValue(m *smithy.Member, v any) any {
	switch v := v.(type) {
	case structValue:
		return c.jsonStruct(m.Target, v)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = c.jsonValue(m.Target.Members[0], e)
		}
		return out
	case mapValue:
		out := map[string]any{}
		for k, e := range v {
			out[k] = c.jsonValue(m.Target.Members[1], e)
		}
		return out
	case time.Time:
		text := timeText(v, timestampFormat(c.p, m, inBody))
		if timestampFormat(c.p, m, inBody) == smithy.EpochSeconds {
			return json.Number(text)
		}
		return text
	case float64:
		if text := floatText(v); math.IsNaN(v) || math.IsInf(v, 0) {
			return text
		}
	}
	return v
}

// cborHead writes a CBOR head of the major type in its shortest form.
func cborHead(b []byte, major byte, n uint64) []byte {
	switch {
	case n < 24:
		return append(b, major<<5|byte(n))
	case n <= math.MaxUint8:
		return append(b, major<<5|24, byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, major<<5|25), uint16(n))
	case n <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(b, major<<5|26), uint32(n))
	}
	return binary.BigEndian.AppendUint64(append(b, major<<5|27), n)
}

func cborText(b []byte, s string) []byte { return append(cborHead(b, 3, uint64(len(s))), s...) }

// cborContainer writes an array (major 4) or map (major 5) of n items by
// definite or indefinite length.
func (c client) cborContainer(b []byte, major byte, n int, items func([]byte) []byte) []byte {
	if rapid.Bool().Draw(c.t, "indefinite") {
		return append(items(append(b, major<<5|31)), 0xFF)
	}
	return items(cborHead(b, major, uint64(n))) //nolint:gosec // a count of members or elements
}

func (c client) cborStruct(b []byte, s *smithy.Schema, v structValue) []byte {
	unknown := s.Type == smithy.TypeStructure && c.unknownMember()
	n := len(v)
	if unknown {
		n++
	}
	return c.cborContainer(b, 5, n, func(b []byte) []byte {
		if unknown {
			b = append(cborText(b, "zzUnknown"), 0x82, 0xF6, 0xBF, 0xFF) // [null, {}]
		}
		for _, m := range s.Members {
			if mv, ok := v[m.Name]; ok {
				b = c.cborValue(cborText(b, m.Name), m, mv)
			}
		}
		return b
	})
}

func (c client) cborValue(b []byte, m *smithy.Member, v any) []byte {
	switch v := v.(type) {
	case nil:
		return append(b, 0xF6)
	case structValue:
		return c.cborStruct(b, m.Target, v)
	case []any:
		return c.cborContainer(b, 4, len(v), func(b []byte) []byte {
			for _, e := range v {
				b = c.cborValue(b, m.Target.Members[0], e)
			}
			return b
		})
	case mapValue:
		return c.cborContainer(b, 5, len(v), func(b []byte) []byte {
			for k, e := range v {
				b = c.cborValue(cborText(b, k), m.Target.Members[1], e)
			}
			return b
		})
	}
	return c.cborScalar(b, m, v)
}

func (c client) cborScalar(b []byte, m *smithy.Member, v any) []byte {
	switch v := v.(type) {
	case string:
		return cborText(b, v)
	case []byte:
		return append(cborHead(b, 2, uint64(len(v))), v...)
	case bool:
		if v {
			return append(b, 0xF5)
		}
		return append(b, 0xF4)
	case int64:
		if v < 0 {
			return cborHead(b, 1, uint64(-(v + 1))) //nolint:gosec // v+1 is at most 0
		}
		return cborHead(b, 0, uint64(v))
	case float64:
		return cborFloat(b, v)
	case time.Time:
		return cborFloat(append(b, 0xC1), float64(v.UnixMilli())/1000)
	}
	c.t.Fatalf("%s: a %T has no CBOR form", m.Name, v)
	return nil
}

func cborFloat(b []byte, v float64) []byte {
	return binary.BigEndian.AppendUint64(append(b, 0xFB), math.Float64bits(v))
}

func xmlName(m *smithy.Member) string { return cmp.Or(m.XMLName, m.Name) }

// itemName is the name of a list's elements or a map's keys and values:
// member, key and value unless renamed.
func itemName(m *smithy.Member, def string) string { return cmp.Or(m.XMLName, def) }

// formKey is m's key segment. ec2Query takes the ec2QueryName, else
// awsQuery's name with its first letter in upper case
// (https://smithy.io/2.0/aws/protocols/aws-ec2-query-protocol.html).
func (c client) formKey(m *smithy.Member) string {
	switch {
	case c.p != ref.EC2Query:
		return xmlName(m)
	case m.EC2QueryName != "":
		return m.EC2QueryName
	}
	return strings.ToUpper(xmlName(m)[:1]) + xmlName(m)[1:]
}

// formStruct writes awsQuery's key paths: Member, List.member.N or List.N
// flattened, Map.entry.N.key and .value or Map.N.key flattened. ec2Query
// writes every list as List.N and has no map.
func (c client) formStruct(form url.Values, prefix string, s *smithy.Schema, v structValue) {
	for _, m := range s.Members {
		if mv, ok := v[m.Name]; ok {
			c.formValue(form, prefix+c.formKey(m), m, mv)
		}
	}
	if prefix != "" && s.Type == smithy.TypeStructure && c.unknownMember() {
		form.Set(prefix+"ZzUnknown.member.1", "x")
	}
}

func (c client) formValue(form url.Values, key string, m *smithy.Member, v any) {
	switch v := v.(type) {
	case structValue:
		c.formStruct(form, key+".", m.Target, v)
	case []any:
		elem := m.Target.Members[0]
		if !m.XMLFlattened && c.p != ref.EC2Query {
			key += "." + itemName(elem, "member")
		}
		for i, e := range v {
			c.formValue(form, key+"."+strconv.Itoa(i+1), elem, e)
		}
	case mapValue:
		if c.p == ref.EC2Query {
			c.t.Fatalf("%s: ec2Query has no form for a map", m.Name)
		}
		k, e := m.Target.Members[0], m.Target.Members[1]
		if !m.XMLFlattened {
			key += ".entry"
		}
		for i, name := range slices.Sorted(maps.Keys(v)) {
			entry := key + "." + strconv.Itoa(i+1) + "."
			form.Set(entry+itemName(k, "key"), name)
			c.formValue(form, entry+itemName(e, "value"), e, v[name])
		}
	default:
		form.Set(key, c.text(m, inBody, v))
	}
}

// xmlEscape escapes text for an element or a quoted attribute.
func xmlEscape(s string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return ""
	}
	return b.String()
}

// xmlElement writes a structure as the element name, attributes in the
// start tag.
func (c client) xmlElement(name string, s *smithy.Schema, v structValue) string {
	var attrs, body strings.Builder
	if c.unknownMember() && s.Type == smithy.TypeStructure {
		body.WriteString("<!-- c --><ZzUnknown a='1'><b/>&amp;</ZzUnknown>")
	}
	for _, m := range s.Members {
		mv, ok := v[m.Name]
		switch {
		case !ok || m.HTTP != nil:
		case m.XMLAttribute:
			fmt.Fprintf(&attrs, ` %s="%s"`, xmlName(m), xmlEscape(c.text(m, inBody, mv)))
		default:
			body.WriteString(c.xmlValue(xmlName(m), m, mv))
		}
	}
	return "<" + name + ` xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"` + attrs.String() + ">" + body.String() + "</" + name + ">"
}

func (c client) xmlValue(name string, m *smithy.Member, v any) string {
	var items strings.Builder
	switch v := v.(type) {
	case structValue:
		return c.xmlElement(name, m.Target, v)
	case []any:
		elem := m.Target.Members[0]
		item := itemName(elem, "member")
		if m.XMLFlattened {
			item = name
		}
		for _, e := range v {
			items.WriteString(c.xmlValue(item, elem, e))
		}
	case mapValue:
		k, e := m.Target.Members[0], m.Target.Members[1]
		item := "entry"
		if m.XMLFlattened {
			item = name
		}
		for key, mv := range v {
			items.WriteString("<" + item + "><" + itemName(k, "key") + ">" + xmlEscape(key) + "</" + itemName(k, "key") + ">" +
				c.xmlValue(itemName(e, "value"), e, mv) + "</" + item + ">")
		}
	default:
		return "<" + name + ">" + xmlEscape(c.text(m, inBody, v)) + "</" + name + ">"
	}
	if m.XMLFlattened {
		return items.String()
	}
	return "<" + name + ">" + items.String() + "</" + name + ">"
}

// rest binds the input's members to the path, query, headers and body.
func (c client) rest(out *clientRequest, op *registry.Operation, v structValue) {
	query := url.Values{}
	var payload *smithy.Member
	unbound := false
	for _, m := range op.Input.Members {
		mv, ok := v[m.Name]
		switch loc := m.HTTP.(type) {
		case smithy.HTTPPayload:
			payload = m
		case smithy.HTTPQuery:
			if ok {
				query[loc.Name] = c.texts(m, inQuery, mv)
			}
		case smithy.HTTPHeader:
			if ok {
				out.header.Set(loc.Name, strings.Join(quoteElements(m, c.texts(m, inHeader, mv)), ", "))
			}
		case smithy.HTTPPrefixHeaders:
			if entries, isMap := mv.(mapValue); isMap {
				for k, e := range entries {
					out.header.Set(loc.Prefix+k, c.text(m.Target.Members[1], inHeader, e))
				}
			}
		case nil:
			unbound = true
		case smithy.HTTPLabel, smithy.HTTPQueryParams, smithy.HTTPResponseCode:
		}
	}
	for _, q := range op.HTTP.Query {
		switch q := q.(type) {
		case registry.QueryPresent:
			query.Set(q.Key, "")
		case registry.QueryEquals:
			query.Set(q.Key, q.Value)
		}
	}
	out.method, out.target = op.HTTP.Method, c.path(op, v)
	if len(query) > 0 {
		out.target += "?" + query.Encode()
	}
	switch {
	case payload != nil:
		if pv, ok := v[payload.Name]; ok {
			out.body = c.payload(payload, pv)
		}
	case unbound && c.p == ref.RESTXML:
		out.body = []byte(c.xmlElement(cmp.Or(op.Input.XMLName, op.Input.ID.Name()), op.Input, v))
	case unbound:
		out.body = c.json(op.Input, v)
	}
}

func (c client) payload(m *smithy.Member, v any) []byte {
	switch v := v.(type) {
	case []byte:
		return v
	case string:
		return []byte(v)
	case structValue:
		if c.p == ref.RESTXML {
			return []byte(c.xmlElement(cmp.Or(m.XMLName, m.Target.XMLName, m.Target.ID.Name()), m.Target, v))
		}
		return c.json(m.Target, v)
	}
	c.t.Fatalf("%s: a %T payload is not modeled by the test", m.Name, v)
	return nil
}

func (c client) texts(m *smithy.Member, at location, v any) []string {
	list, ok := v.([]any)
	if !ok {
		return []string{c.text(m, at, v)}
	}
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = c.text(m.Target.Members[0], at, e)
	}
	return out
}

// quoteElements quotes the string elements of a header list that hold a
// comma or a quote.
func quoteElements(m *smithy.Member, elems []string) []string {
	if m.Target.Type != smithy.TypeList || m.Target.Members[0].Target.Type == smithy.TypeTimestamp {
		return elems
	}
	for i, e := range elems {
		if strings.ContainsAny(e, `",`) {
			elems[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(e) + `"`
		}
	}
	return elems
}

func (c client) path(op *registry.Operation, v structValue) string {
	label := func(name string) string {
		i := slices.IndexFunc(op.Input.Members, func(m *smithy.Member) bool { return m.Name == name })
		if i < 0 {
			c.t.Fatalf("%s: the path label %s names no input member", op.ID, name)
		}
		return url.PathEscape(c.text(op.Input.Members[i], inLabel, v[name]))
	}
	var b strings.Builder
	for _, s := range op.HTTP.Path {
		b.WriteByte('/')
		switch s := s.(type) {
		case registry.Literal:
			b.WriteString(url.PathEscape(s.Value))
		case registry.Label:
			b.WriteString(label(s.Name))
		case registry.Greedy:
			b.WriteString(strings.ReplaceAll(label(s.Name), "%2F", "/"))
		}
	}
	return cmp.Or(b.String(), "/")
}
