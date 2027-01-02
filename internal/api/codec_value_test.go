package api_test

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// The codec round trips work on plain values rather than on the generated
// types, so one property covers every operation: a structure or union is a
// structValue keyed by member name, a map a mapValue, a list a []any, a
// timestamp a time.Time, a blob a []byte, a sparse collection's null a nil,
// and the other scalars string, bool, int64 and float64.
type (
	structValue map[string]any
	mapValue    map[string]any
)

// location is where a value travels, which decides its text rules.
type location uint8

const (
	inBody location = iota
	inLabel
	inQuery
	inHeader
)

func locationOf(m *smithy.Member) location {
	switch m.HTTP.(type) {
	case smithy.HTTPLabel:
		return inLabel
	case smithy.HTTPQuery, smithy.HTTPQueryParams:
		return inQuery
	case smithy.HTTPHeader, smithy.HTTPPrefixHeaders:
		return inHeader
	case smithy.HTTPPayload, smithy.HTTPResponseCode, nil:
	}
	return inBody
}

// timestampFormat is the format m travels in: its trait, else the default
// of the protocol and location (smithy-protocol-tests.md, and the Smithy
// specifications of the AWS protocols under "Timestamp formats").
func timestampFormat(p ref.ProtocolID, m *smithy.Member, at location) smithy.TimestampFormat {
	for _, f := range []smithy.TimestampFormat{m.TimestampFormat, m.Target.TimestampFormat} {
		if f != smithy.TimestampProtocolDefault && !rpcWithoutTimestampTrait(p) {
			return f
		}
	}
	switch {
	case at == inHeader:
		return smithy.HTTPDate
	case at == inBody && p != ref.RESTXML && !isQuery(p):
		return smithy.EpochSeconds
	}
	return smithy.DateTime
}

// isQuery reports whether p is awsQuery or ec2Query, which send a form and
// answer in XML.
func isQuery(p ref.ProtocolID) bool { return p == ref.AWSQuery || p == ref.EC2Query }

// rpcWithoutTimestampTrait reports whether p ignores timestampFormat:
// rpcv2Cbor writes every timestamp as tag 1.
func rpcWithoutTimestampTrait(p ref.ProtocolID) bool { return p == ref.RPCv2CBOR }

// valueDrawer draws values of a schema that protocol p can carry.
type valueDrawer struct {
	p ref.ProtocolID
	// response draws an output rather than an input.
	response bool
	// full gives every member down to those of a listed structure a value,
	// so that a run reaches members few operations have.
	full bool
}

// drawStructure draws a value of s, half the time a full one.
func drawStructure(t *rapid.T, d valueDrawer, s *smithy.Schema) structValue {
	d.full = rapid.Bool().Draw(t, "full")
	return d.structure(t, s, 0)
}

// omits draws whether a structure at depth leaves m out.
func (d valueDrawer) omits(t *rapid.T, m *smithy.Member, depth int) bool {
	if always(m) || d.full && depth <= 2 {
		return false
	}
	return rapid.IntRange(0, 2+depth).Draw(t, "omit "+m.Name) != 0
}

// dropsEmpty reports whether p has no text for an empty collection or
// structure at m, so a drawn one would read back as absent.
func (d valueDrawer) dropsEmpty(m *smithy.Member, at location) bool {
	_, payload := m.HTTP.(smithy.HTTPPayload)
	return isQuery(d.p) || at != inBody || payload || m.XMLFlattened && d.p == ref.RESTXML
}

// always reports whether every request has a value for m: a path label, and
// a stream, which is empty when nothing is sent.
func always(m *smithy.Member) bool { return locationOf(m) == inLabel || m.Target.Streaming }

// carries reports whether the round trip can carry m: not the response
// status, not an event stream, and not a member a Query protocol leaves
// unset because it shares its key with another.
func (d valueDrawer) carries(m *smithy.Member) bool {
	_, status := m.HTTP.(smithy.HTTPResponseCode)
	stream := m.Target.Streaming && m.Target.Type == smithy.TypeUnion
	ignored := isQuery(d.p) && m.QueryKeyAlias != nil && m.QueryKeyAlias.Decode == smithy.AliasIgnore
	return !status && !stream && !ignored && m.Target.Type != smithy.TypeDocument
}

func (d valueDrawer) structure(t *rapid.T, s *smithy.Schema, depth int) structValue {
	out := structValue{}
	for _, m := range s.Members {
		if !d.carries(m) || d.omits(t, m, depth) {
			continue
		}
		if v, ok := d.value(t, m, locationOf(m), depth+1); ok {
			out[m.Name] = v
		}
	}
	return out
}

func (d valueDrawer) union(t *rapid.T, s *smithy.Schema, depth int) (structValue, bool) {
	members := slices.DeleteFunc(slices.Clone(s.Members), func(m *smithy.Member) bool {
		return !d.carries(m) || depth > 4 && isContainer(m.Target)
	})
	if len(members) == 0 {
		return nil, false
	}
	m := rapid.SampledFrom(members).Draw(t, "union member")
	v, ok := d.value(t, m, inBody, depth+1)
	return structValue{m.Name: v}, ok
}

func isContainer(s *smithy.Schema) bool {
	return slices.Contains([]smithy.ShapeType{smithy.TypeStructure, smithy.TypeUnion, smithy.TypeList, smithy.TypeMap}, s.Type)
}

// value draws the value of m, and false when the protocol cannot carry the
// one drawn.
func (d valueDrawer) value(t *rapid.T, m *smithy.Member, at location, depth int) (any, bool) {
	switch s := m.Target; s.Type {
	case smithy.TypeStructure:
		v := d.structure(t, s, depth)
		return v, len(v) > 0 || !d.dropsEmpty(m, at)
	case smithy.TypeUnion:
		return d.union(t, s, depth)
	case smithy.TypeList:
		var out []any
		counts := rapid.IntRange(0, max(0, 3-depth/3))
		if depth == 1 && !isContainer(s.Members[0].Target) {
			// Query indexes past nine sort differently as numbers and as
			// text.
			counts = rapid.OneOf(counts, rapid.Just(11))
		}
		for range counts.Draw(t, "elements") {
			if v, ok := d.element(t, s, s.Members[0], at, depth); ok {
				out = append(out, v)
			}
		}
		return out, len(out) > 0 || !d.dropsEmpty(m, at)
	case smithy.TypeMap:
		out := mapValue{}
		for range rapid.IntRange(0, max(0, 3-depth/3)).Draw(t, "entries") {
			k := d.text(t, m, at, "key")
			if at != inBody {
				k = rapid.StringMatching(`[a-z][a-z0-9-]{0,8}`).Draw(t, "header key")
			}
			if v, ok := d.element(t, s, s.Members[1], at, depth); ok {
				out[k] = v
			}
		}
		return out, len(out) > 0 || !d.dropsEmpty(m, at)
	case smithy.TypeString, smithy.TypeEnum, smithy.TypeIntEnum, smithy.TypeBlob, smithy.TypeBoolean, smithy.TypeByte,
		smithy.TypeShort, smithy.TypeInteger, smithy.TypeLong, smithy.TypeFloat, smithy.TypeDouble, smithy.TypeBigInteger,
		smithy.TypeBigDecimal, smithy.TypeTimestamp, smithy.TypeDocument, smithy.TypeUnit:
	}
	v := d.scalar(t, m, at)
	_, payload := m.HTTP.(smithy.HTTPPayload)
	return v, !payload || v != ""
}

// element draws a list element or map value, null in a sparse collection of
// a protocol with a null.
func (d valueDrawer) element(t *rapid.T, parent *smithy.Schema, m *smithy.Member, at location, depth int) (any, bool) {
	hasNull := !isQuery(d.p) && d.p != ref.RESTXML
	if parent.Sparse && hasNull && rapid.Bool().Draw(t, "null") {
		return nil, true
	}
	return d.value(t, m, at, depth+1)
}

func (d valueDrawer) scalar(t *rapid.T, m *smithy.Member, at location) any {
	switch s := m.Target; s.Type {
	case smithy.TypeBoolean:
		return rapid.Bool().Draw(t, "bool")
	case smithy.TypeByte:
		return int64(rapid.Int8().Draw(t, "int8"))
	case smithy.TypeShort:
		return int64(rapid.Int16().Draw(t, "int16"))
	case smithy.TypeInteger, smithy.TypeIntEnum:
		return int64(rapid.Int32().Draw(t, "int32"))
	case smithy.TypeLong:
		return rapid.Int64().Draw(t, "int64")
	case smithy.TypeFloat:
		return float64(rapid.OneOf(rapid.Float32(), rapid.SampledFrom([]float32{float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1))})).Draw(t, "float32"))
	case smithy.TypeDouble:
		return rapid.OneOf(rapid.Float64(), rapid.SampledFrom([]float64{math.NaN(), math.Inf(1), math.Inf(-1)})).Draw(t, "float64")
	case smithy.TypeTimestamp:
		return d.timestamp(t, timestampFormat(d.p, m, at))
	case smithy.TypeBlob:
		return rapid.SliceOfN(rapid.Byte(), 1, 12).Draw(t, "blob")
	case smithy.TypeString, smithy.TypeEnum:
		return d.text(t, m, at, "string")
	case smithy.TypeStructure, smithy.TypeUnion, smithy.TypeList, smithy.TypeMap, smithy.TypeBigInteger,
		smithy.TypeBigDecimal, smithy.TypeDocument, smithy.TypeUnit:
	}
	t.Fatalf("%s: the test draws no scalar of type %v", m.Name, m.Target.Type)
	return nil
}

// timestamp draws an instant between 1900 and 2100, to the millisecond
// where the format holds one.
func (d valueDrawer) timestamp(t *rapid.T, f smithy.TimestampFormat) time.Time {
	at := time.UnixMilli(rapid.Int64Range(-2208988800000, 4102444800000).Draw(t, "timestamp")).UTC()
	if f == smithy.HTTPDate {
		at = at.Truncate(time.Second)
	}
	return at
}

// text draws a string that p carries at the location: header text is
// printable ASCII without outer spaces, a label is not empty and not a dot
// segment, XML holds only XML characters.
func (d valueDrawer) text(t *rapid.T, m *smithy.Member, at location, name string) string {
	switch {
	case at == inHeader && m.Target.MediaType == "":
		return rapid.OneOf(
			rapid.StringMatching(`[!-~]([ -~]{0,6}[!-~])?`),
			rapid.StringMatching(`[a",\\]{1,6}`), // what a header list quotes and escapes
		).Draw(t, name)
	case at == inLabel:
		return "l" + rapid.String().Draw(t, name)
	case d.response && m.Target.ID == "com.amazonaws.iam#policyDocumentType":
		// IAM percent-encodes these in its answers (iam-sts-kms.md 3.3).
		return rapid.StringMatching(`[A-Za-z0-9._~-]{0,8}`).Draw(t, name)
	case d.p == ref.RESTXML || isQuery(d.p):
		return strings.Map(xmlChar, rapid.String().Draw(t, name))
	}
	return rapid.String().Draw(t, name)
}

// xmlChar drops what an XML 1.0 document cannot hold.
func xmlChar(r rune) rune {
	if r == '\t' || r == '\n' || r == '\r' || r >= ' ' && r <= 0xD7FF || r >= 0xE000 && r <= 0xFFFD || r >= 0x10000 {
		return r
	}
	return -1
}

// decodedValue is a smithy.Deserializable that reads any structure into a
// structValue.
type decodedValue struct {
	schema *smithy.Schema
	got    structValue
}

func (v *decodedValue) Deserialize(d smithy.Deserializer) error {
	got, err := readStructure(d, v.schema)
	v.got = got
	return err
}

func readStructure(d smithy.Deserializer, s *smithy.Schema) (structValue, error) {
	out := structValue{}
	if err := d.ReadStruct(s); err != nil {
		return nil, err
	}
	for {
		m, ok, err := d.ReadStructMember()
		if err != nil || !ok {
			return out, err
		}
		if out[m.Name], err = readValue(d, m); err != nil {
			return nil, err
		}
	}
}

func readUnion(d smithy.Deserializer, s *smithy.Schema) (structValue, error) {
	m, err := d.ReadUnion(s)
	if err != nil {
		return nil, err
	}
	v, err := readValue(d, m)
	if err != nil {
		return nil, err
	}
	return structValue{m.Name: v}, d.CloseUnion()
}

func readElement(d smithy.Deserializer, parent *smithy.Schema, m *smithy.Member) (any, error) {
	if parent.Sparse {
		if null, err := d.ReadNull(m); err != nil || null {
			return nil, err
		}
	}
	return readValue(d, m)
}

func readList(d smithy.Deserializer, m *smithy.Member) (any, error) {
	var out []any
	if err := d.ReadList(m); err != nil {
		return nil, err
	}
	for {
		more, err := d.ReadListElement()
		if err != nil || !more {
			return out, err
		}
		v, err := readElement(d, m.Target, m.Target.Members[0])
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
}

func readMap(d smithy.Deserializer, m *smithy.Member) (any, error) {
	out := mapValue{}
	if err := d.ReadMap(m); err != nil {
		return nil, err
	}
	for {
		k, more, err := d.ReadMapKey()
		if err != nil || !more {
			return out, err
		}
		if out[k], err = readElement(d, m.Target, m.Target.Members[1]); err != nil {
			return nil, err
		}
	}
}

func readValue(d smithy.Deserializer, m *smithy.Member) (any, error) {
	switch s := m.Target; {
	case s.Type == smithy.TypeStructure:
		return readStructure(d, s)
	case s.Type == smithy.TypeUnion:
		return readUnion(d, s)
	case s.Type == smithy.TypeList:
		return readList(d, m)
	case s.Type == smithy.TypeMap:
		return readMap(d, m)
	case s.Type == smithy.TypeBlob && s.Streaming:
		return readStream(d, m)
	case s.Type == smithy.TypeBlob:
		return d.ReadBlob(m)
	case s.Type == smithy.TypeBoolean:
		return d.ReadBool(m)
	case s.Type == smithy.TypeTimestamp:
		return d.ReadTimestamp(m)
	case s.Type == smithy.TypeString, s.Type == smithy.TypeEnum:
		return d.ReadString(m)
	}
	return readNumber(d, m)
}

func readStream(d smithy.Deserializer, m *smithy.Member) (any, error) {
	b, err := d.ReadBody(m)
	if err != nil {
		return nil, err
	}
	rc, err := b.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func readNumber(d smithy.Deserializer, m *smithy.Member) (any, error) {
	switch s := m.Target; s.Type {
	case smithy.TypeByte:
		v, err := d.ReadInt8(m)
		return int64(v), err
	case smithy.TypeShort:
		v, err := d.ReadInt16(m)
		return int64(v), err
	case smithy.TypeInteger, smithy.TypeIntEnum:
		v, err := d.ReadInt32(m)
		return int64(v), err
	case smithy.TypeLong:
		return d.ReadInt64(m)
	case smithy.TypeFloat:
		v, err := d.ReadFloat32(m)
		return float64(v), err
	case smithy.TypeDouble:
		return d.ReadFloat64(m)
	case smithy.TypeStructure, smithy.TypeUnion, smithy.TypeList, smithy.TypeMap, smithy.TypeString, smithy.TypeEnum,
		smithy.TypeBlob, smithy.TypeBoolean, smithy.TypeBigInteger, smithy.TypeBigDecimal, smithy.TypeTimestamp,
		smithy.TypeDocument, smithy.TypeUnit:
	}
	return nil, fmt.Errorf("the test reads no value of type %v (%s)", m.Target.Type, m.Name)
}

// encodedValue is a smithy.Serializable that writes a structValue through
// its schema, as a generated output would.
type encodedValue struct {
	schema *smithy.Schema
	value  structValue
}

func (v encodedValue) Serialize(s smithy.Serializer) { writeStructure(s, nil, v.schema, v.value) }

func writeStructure(s smithy.Serializer, m *smithy.Member, schema *smithy.Schema, v structValue) {
	s.WriteStruct(m, schema)
	writeMembers(s, schema, v)
	s.CloseStruct()
}

func writeMembers(s smithy.Serializer, schema *smithy.Schema, v structValue) {
	for _, m := range schema.Members {
		if mv, ok := v[m.Name]; ok {
			writeValue(s, m, mv)
		}
	}
}

func writeValue(s smithy.Serializer, m *smithy.Member, v any) {
	switch v := v.(type) {
	case nil:
		s.WriteNull(m)
	case structValue:
		if m.Target.Type == smithy.TypeUnion {
			s.WriteUnion(m, m.Target)
			writeMembers(s, m.Target, v)
			s.CloseUnion()
			return
		}
		writeStructure(s, m, m.Target, v)
	case []any:
		s.WriteList(m, len(v))
		for _, e := range v {
			writeValue(s, m.Target.Members[0], e)
		}
		s.CloseList()
	case mapValue:
		s.WriteMap(m, len(v))
		for k, e := range v {
			s.WriteMapKey(k)
			writeValue(s, m.Target.Members[1], e)
		}
		s.CloseMap()
	default:
		writeScalar(s, m, v)
	}
}

func writeScalar(s smithy.Serializer, m *smithy.Member, v any) {
	switch v := v.(type) {
	case string:
		s.WriteString(m, v)
	case bool:
		s.WriteBool(m, v)
	case []byte:
		s.WriteBlob(m, v)
	case time.Time:
		s.WriteTimestamp(m, v)
	case float64:
		if m.Target.Type == smithy.TypeFloat {
			s.WriteFloat32(m, float32(v))
			return
		}
		s.WriteFloat64(m, v)
	case int64:
		writeInt(s, m, v)
	}
}

func writeInt(s smithy.Serializer, m *smithy.Member, v int64) {
	t := m.Target.Type
	if t == smithy.TypeByte {
		s.WriteInt8(m, int8(v)) //nolint:gosec // drawn as an int8
		return
	}
	if t == smithy.TypeShort {
		s.WriteInt16(m, int16(v)) //nolint:gosec // drawn as an int16
		return
	}
	if t == smithy.TypeLong {
		s.WriteInt64(m, v)
		return
	}
	s.WriteInt32(m, int32(v)) //nolint:gosec // drawn as an int32
}
