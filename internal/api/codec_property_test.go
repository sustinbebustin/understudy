package api_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	gocmp "github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/edge"
	"github.com/sustinbebustin/understudy/internal/fuzzseed"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/protocoltest/gen"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/server"
)

// operationsOf are the operations of every generated service that speaks p,
// in service and name order, whose input is generated: an operation the
// overlay leaves out keeps its route but has an input without members.
func operationsOf(tb testing.TB, p ref.ProtocolID) []*registry.Operation {
	tb.Helper()
	var out []*registry.Operation
	for _, svc := range generated() {
		if !slices.Contains(svc.Protocols, p) {
			continue
		}
		for _, op := range svc.Operations {
			if op.Kind == registry.Modeled && op.Input != nil && op.Input.Type == smithy.TypeStructure && bindsItsLabels(op) {
				out = append(out, op)
			}
		}
	}
	if len(out) == 0 {
		tb.Fatalf("no generated service speaks %s", p)
	}
	return out
}

func bindsItsLabels(op *registry.Operation) bool {
	if op.HTTP == nil {
		return true
	}
	return !slices.ContainsFunc(op.HTTP.Path, func(s registry.Segment) bool {
		_, literal := s.(registry.Literal)
		return !literal && !slices.ContainsFunc(op.Input.Members, func(m *smithy.Member) bool {
			return s == registry.Label{Name: m.Name} || s == registry.Greedy{Name: m.Name}
		})
	})
}

func protocols() []ref.ProtocolID {
	return []ref.ProtocolID{ref.AWSJSON10, ref.AWSJSON11, ref.AWSQuery, ref.EC2Query, ref.RPCv2CBOR, ref.RESTJSON1, ref.RESTXML}
}

func diffValues(want, got structValue) string {
	if reflect.DeepEqual(want, got) {
		return "" // cmp.Diff on equal values takes as long as the rest of the round trip
	}
	return gocmp.Diff(want, got, cmpopts.EquateEmpty(), cmpopts.EquateNaNs())
}

// roundTrip is one codec property over one operation.
type roundTrip func(t *rapid.T, op *registry.Operation)

// everyOperation checks trip on a sixteenth of ops in each draw, so that the
// 100 draws of a run try every operation about six times. The four bits are
// drawn apart because rapid.IntRange and rapid.SampledFrom favor small
// numbers, which would leave the operations late in the list untried.
func everyOperation(ops []*registry.Operation, trip roundTrip) func(*rapid.T) {
	return func(t *rapid.T) {
		share := 0
		for range 4 {
			share *= 2
			if rapid.Bool().Draw(t, "share bit") {
				share++
			}
		}
		for i := share; i < len(ops); i += 16 {
			trip(t, ops[i])
		}
	}
}

// inputRoundTrip draws an input of an operation, writes it as a client of
// the codec's protocol does, and requires the codec to read back the same
// value.
func inputRoundTrip(codec edge.Codec) roundTrip {
	p := codec.Protocol()
	return func(t *rapid.T, op *registry.Operation) {
		want := drawStructure(t, valueDrawer{p: p}, op.Input)
		request := client{t: t, p: p}.request(op, want)
		in := &decodedValue{schema: op.Input}
		if err := codec.DecodeBody(request.http(), op, gen.TextBody(request.body), in); err != nil {
			t.Fatalf("%s: %s refuses the request: %s (%#v)\n%s %s\n%v\n%q", op.ID, p, err.Message, err.Origin, request.method, request.target, request.header, request.body)
		}
		if diff := diffValues(want, in.got); diff != "" {
			t.Fatalf("%s: %s reads another value (-sent +read):\n%s\n%s %s\n%v\n%q", op.ID, p, diff, request.method, request.target, request.header, request.body)
		}
	}
}

func TestCodecsReadWhatAClientSends(t *testing.T) {
	t.Parallel()
	for _, p := range protocols() {
		t.Run(string(p), func(t *testing.T) {
			t.Parallel()
			rapid.Check(t, everyOperation(operationsOf(t, p), inputRoundTrip(server.Codecs()[p])))
		})
	}
}

// FuzzCodecRoundTrip runs both round trips of a protocol, each on one
// operation, from the fuzzer's bytes, which rapid reads as its draws.
func FuzzCodecRoundTrip(f *testing.F) {
	type property struct {
		ops  []*registry.Operation
		trip roundTrip
	}
	codecs := server.Codecs()
	properties := make([]property, 0, 2*len(protocols()))
	for _, p := range protocols() {
		ops := operationsOf(f, p)
		properties = append(properties, property{ops, inputRoundTrip(codecs[p])}, property{writable(ops), outputRoundTrip(codecs, p)})
	}
	for i := range properties {
		f.Add(uint8(i), uint16(i), fuzzseed.Draws(f, uint64(i)))
	}
	f.Fuzz(func(t *testing.T, i uint8, op uint16, draws []byte) {
		p := properties[int(i)%len(properties)]
		rapid.MakeFuzz(func(t *rapid.T) { p.trip(t, p.ops[int(op)%len(p.ops)]) })(t, draws)
	})
}

// responseSchema is output as a response carries it: the request-only
// bindings some models leave on an output (API Gateway's position is
// httpQuery on both sides) mean nothing there, so the member is in the
// body.
func responseSchema(output *smithy.Schema) *smithy.Schema {
	s := *output
	s.Members = make([]*smithy.Member, len(output.Members))
	for i, m := range output.Members {
		s.Members[i] = m
		if at := locationOf(m); at == inQuery || at == inLabel {
			unbound := *m
			unbound.HTTP = nil
			s.Members[i] = &unbound
		}
	}
	return &s
}

// queryResult is the content of the <Result> element of an awsQuery answer.
func queryResult(t *rapid.T, op *registry.Operation, body []byte) []byte {
	var envelope struct {
		Elements []struct {
			XMLName xml.Name
			Inner   []byte `xml:",innerxml"`
		} `xml:",any"`
	}
	if err := xml.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("%s: the answer is not XML: %v\n%s", op.ID, err, body)
	}
	for _, e := range envelope.Elements {
		if e.XMLName.Local == op.ID.Name+"Result" {
			return e.Inner
		}
	}
	t.Fatalf("%s: the answer has no %sResult\n%s", op.ID, op.ID.Name, body)
	return nil
}

// answerID is the request id of every answer outputRoundTrip has written.
const answerID = "4442587FB7D0A2F9"

// ec2Result is the content of an ec2Query answer, whose members sit in the
// root element before the request id (ADR 0021).
func ec2Result(t *rapid.T, op *registry.Operation, body []byte) []byte {
	var root struct {
		XMLName xml.Name
		Inner   []byte `xml:",innerxml"`
	}
	if err := xml.Unmarshal(body, &root); err != nil {
		t.Fatalf("%s: the answer is not XML: %v\n%s", op.ID, err, body)
	}
	members, ok := bytes.CutSuffix(root.Inner, []byte("<requestId>"+answerID+"</requestId>"))
	if want := op.ID.Name + "Response"; root.XMLName.Local != want || !ok {
		t.Fatalf("%s: the answer is no %s that ends with its requestId\n%s", op.ID, want, body)
	}
	return members
}

// readOutput reads resp as a client of p does: as the input of a request
// with the answer's headers and body. The Query protocols answer in XML.
func readOutput(t *rapid.T, codecs map[ref.ProtocolID]edge.Codec, p ref.ProtocolID, op *registry.Operation, resp edge.Response) structValue {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	reading := *op
	reading.Input, reading.HTTP, reading.AdditionalRoutes = responseSchema(op.Output), &registry.HTTPBinding{Method: http.MethodPost}, nil
	if isQuery(p) {
		result := queryResult
		if p == ref.EC2Query {
			result = ec2Result
		}
		root := cmp.Or(op.Output.XMLName, op.Output.ID.Name())
		body = slices.Concat([]byte("<"+root+">"), result(t, op, body), []byte("</"+root+">"))
		p = ref.RESTXML
	}
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(body))
	r.Header = resp.Header.Clone()
	out := &decodedValue{schema: reading.Input}
	if err := codecs[p].DecodeBody(r, &reading, gen.TextBody(body), out); err != nil {
		t.Fatalf("%s: the answer does not read back: %s\n%v\n%q", op.ID, err.Message, resp.Header, body)
	}
	return out.got
}

// writable are the operations of ops the output round trip covers: a
// streaming output has no structure to read back, and GetBucketLocation's
// root element is its member (s3UnwrappedXmlOutput).
func writable(ops []*registry.Operation) []*registry.Operation {
	return slices.DeleteFunc(slices.Clone(ops), func(op *registry.Operation) bool {
		return op.Output == nil || op.Output.Type != smithy.TypeStructure || op.ID.Name == "GetBucketLocation" ||
			slices.ContainsFunc(op.Output.Members, func(m *smithy.Member) bool { return m.Target.Streaming })
	})
}

// outputRoundTrip draws an output, writes it with the codec, and requires
// DecodeBody to read the same value. The reader is understudy's own, the
// restXml one for the Query protocols: inputRoundTrip checks it against
// client, which shares no code with it, so an encoder and a decoder wrong in
// the same way fail there. What passes both is an encoder writing a second
// form its decoder also takes; the protocol compliance corpus pins the exact
// bytes (internal/protocoltest).
func outputRoundTrip(codecs map[ref.ProtocolID]edge.Codec, p ref.ProtocolID) roundTrip {
	return func(t *rapid.T, op *registry.Operation) {
		want := drawStructure(t, valueDrawer{p: p, response: true}, responseSchema(op.Output))
		request := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", http.NoBody)
		resp, err := codecs[p].Encode(request, op, answerID, encodedValue{schema: op.Output, value: want}, http.StatusOK)
		if err != nil {
			t.Fatalf("%s: %s cannot write the output: %s (%#v)\n%#v", op.ID, p, err.Message, err.Origin, want)
		}
		if diff := diffValues(want, readOutput(t, codecs, p, op, resp)); diff != "" {
			t.Fatalf("%s: %s wrote another value (-value +read back):\n%s\n%v", op.ID, p, diff, resp.Header)
		}
	}
}

func TestCodecsWriteWhatAClientReads(t *testing.T) {
	t.Parallel()
	for _, p := range protocols() {
		t.Run(string(p), func(t *testing.T) {
			t.Parallel()
			rapid.Check(t, everyOperation(writable(operationsOf(t, p)), outputRoundTrip(server.Codecs(), p)))
		})
	}
}
