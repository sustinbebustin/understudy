package api_test

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/apigatewayapi"
	"github.com/sustinbebustin/understudy/internal/api/apigatewayv2api"
	"github.com/sustinbebustin/understudy/internal/api/cloudwatchapi"
	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/api/dynamodbstreamsapi"
	"github.com/sustinbebustin/understudy/internal/api/ec2api"
	"github.com/sustinbebustin/understudy/internal/api/ecrapi"
	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/api/iamapi"
	"github.com/sustinbebustin/understudy/internal/api/kinesisapi"
	"github.com/sustinbebustin/understudy/internal/api/kmsapi"
	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/logsapi"
	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/api/schedulerapi"
	"github.com/sustinbebustin/understudy/internal/api/secretsmanagerapi"
	"github.com/sustinbebustin/understudy/internal/api/sesapi"
	"github.com/sustinbebustin/understudy/internal/api/sesv2api"
	"github.com/sustinbebustin/understudy/internal/api/sfnapi"
	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/api/ssmapi"
	"github.com/sustinbebustin/understudy/internal/api/stsapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/edge"
	"github.com/sustinbebustin/understudy/internal/fuzzseed"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/protocoltest/gen"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/server"
)

// binders are the generated packages' Binder types, whose methods name each
// operation's generated input type.
func binders() map[ref.ServiceID]reflect.Type {
	return map[ref.ServiceID]reflect.Type{
		apigatewayapi.Service().ID: reflect.TypeFor[apigatewayapi.Binder](), apigatewayv2api.Service().ID: reflect.TypeFor[apigatewayv2api.Binder](),
		cloudwatchapi.Service().ID: reflect.TypeFor[cloudwatchapi.Binder](), dynamodbapi.Service().ID: reflect.TypeFor[dynamodbapi.Binder](),
		ec2api.Service().ID: reflect.TypeFor[ec2api.Binder](), ecrapi.Service().ID: reflect.TypeFor[ecrapi.Binder](),
		dynamodbstreamsapi.Service().ID: reflect.TypeFor[dynamodbstreamsapi.Binder](), eventbridgeapi.Service().ID: reflect.TypeFor[eventbridgeapi.Binder](),
		iamapi.Service().ID: reflect.TypeFor[iamapi.Binder](), kinesisapi.Service().ID: reflect.TypeFor[kinesisapi.Binder](),
		kmsapi.Service().ID: reflect.TypeFor[kmsapi.Binder](), lambdaapi.Service().ID: reflect.TypeFor[lambdaapi.Binder](),
		logsapi.Service().ID: reflect.TypeFor[logsapi.Binder](), s3api.Service().ID: reflect.TypeFor[s3api.Binder](),
		schedulerapi.Service().ID: reflect.TypeFor[schedulerapi.Binder](), secretsmanagerapi.Service().ID: reflect.TypeFor[secretsmanagerapi.Binder](),
		sesapi.Service().ID: reflect.TypeFor[sesapi.Binder](), sesv2api.Service().ID: reflect.TypeFor[sesv2api.Binder](),
		sfnapi.Service().ID: reflect.TypeFor[sfnapi.Binder](), snsapi.Service().ID: reflect.TypeFor[snsapi.Binder](),
		sqsapi.Service().ID: reflect.TypeFor[sqsapi.Binder](), ssmapi.Service().ID: reflect.TypeFor[ssmapi.Binder](),
		stsapi.Service().ID: reflect.TypeFor[stsapi.Binder](),
	}
}

// fuzzOperation is an operation with its generated input type.
type fuzzOperation struct {
	op    *registry.Operation
	input reflect.Type
}

// fuzzOperations are operationsOf(p) that have a binder method. A method's
// handler argument is func(context, *Call, *Input) (*Output, *Error).
func fuzzOperations(tb testing.TB, p ref.ProtocolID) []fuzzOperation {
	tb.Helper()
	all := binders()
	var out []fuzzOperation
	for _, op := range operationsOf(tb, p) {
		binder, ok := all[op.ID.Service]
		if !ok {
			tb.Fatalf("generated() lists the service %s and binders() does not; add its Binder there", op.ID.Service)
		}
		if m, ok := binder.MethodByName(op.ID.Name); ok {
			out = append(out, fuzzOperation{op: op, input: m.Type.In(1).In(2).Elem()})
		}
	}
	if len(out) == 0 {
		tb.Fatalf("no operation of %s has a binder method", p)
	}
	return out
}

func indexOf(ops []fuzzOperation, svc ref.ServiceID, name string) (uint16, bool) {
	i := slices.IndexFunc(ops, func(o fuzzOperation) bool { return o.op.ID == ref.OperationID{Service: svc, Name: name} })
	return uint16(max(i, 0)), i >= 0 //nolint:gosec // an index into a few hundred operations
}

// A decode allocates at most this: a fixed part, and a multiple of the
// input for the values it builds. The dearest honest input is a list of
// empty structures, two or three bytes each on the wire and a few hundred
// in memory, doubled as the list grows.
const (
	decodeFixedBytes   = 1 << 20
	decodeBytesPerByte = 4096
)

// decodeHostile decodes a request the fuzzer made. The codec must answer
// with a value the generated Validate and Redact can walk or with an error
// about the request that it can render, without a panic, an internal
// failure or an allocation out of proportion to the input.
func decodeHostile(t *testing.T, codec edge.Codec, o fuzzOperation, r *http.Request, body []byte) {
	t.Helper()
	in, ok := reflect.TypeAssert[smithy.Deserializable](reflect.New(o.input))
	if !ok {
		t.Fatalf("%s: *%s is not a smithy.Deserializable", o.op.ID, o.input)
	}
	var err *awserr.Error
	allocated := fuzzseed.Allocated(func() { err = codec.DecodeBody(r, o.op, gen.TextBody(body), in) })
	size := len(body) + len(r.URL.String())
	for k, v := range r.Header {
		size += len(k) + len(strings.Join(v, ""))
	}
	if limit := uint64(decodeFixedBytes + decodeBytesPerByte*size); allocated > limit {
		t.Fatalf("%s: decoding %d bytes allocated %d, over %d", o.op.ID, size, allocated, limit)
	}
	if err != nil {
		if internal, isInternal := err.Origin.(awserr.Internal); isInternal {
			t.Fatalf("%s: the codec failed on a client's input: %v", o.op.ID, internal.Cause)
		}
		if _, err := io.Copy(io.Discard, codec.EncodeError(r, o.op.Service, "id", err).Body); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, name := range []string{"Validate", "Redact"} {
		if m := reflect.ValueOf(in).MethodByName(name); m.IsValid() {
			m.Call(nil)
		}
	}
}

// fuzzRPC fuzzes the decoder of a protocol that carries the whole input in
// the body. Every run tries the hostile bodies. The compliance corpus and the
// recorded requests, which internal/protocoltest and internal/parity replay,
// are seeds only under -fuzz.
func fuzzRPC(f *testing.F, p ref.ProtocolID, corpus string, hostile []string) {
	f.Helper()
	ops := fuzzOperations(f, p)
	codec := server.Codecs()[p]
	for i, text := range hostile {
		f.Add(uint16(i*31%len(ops)), []byte(text)) //nolint:gosec // below the operation count
	}
	if fuzzseed.Fuzzing() {
		for i, c := range fuzzseed.CorpusRequests(f, corpus) {
			f.Add(uint16(i*7%len(ops)), c.Body) //nolint:gosec // below the operation count
		}
		addRecorded(f, ops, p)
	}
	f.Fuzz(func(t *testing.T, i uint16, body []byte) {
		o := ops[int(i)%len(ops)]
		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(body))
		if isQuery(p) {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		decodeHostile(t, codec, o, r, body)
	})
}

// addRecorded seeds an RPC target with bodies recorded from AWS clients.
func addRecorded(f *testing.F, ops []fuzzOperation, p ref.ProtocolID) {
	f.Helper()
	for _, svc := range recordedServices(p) {
		for _, x := range fuzzseed.RecordedRequests(f, string(svc)) {
			body, _ := fuzzseed.Bytes(x.Request.Body)
			if i, ok := indexOf(ops, svc, recordedOperation(x, body)); ok {
				f.Add(i, body)
			}
		}
	}
}

// recordedServices are services with recordings in testdata/parity whose
// clients speak p.
func recordedServices(p ref.ProtocolID) []ref.ServiceID {
	switch p {
	case ref.AWSJSON10:
		return []ref.ServiceID{"sqs", "dynamodb"}
	case ref.AWSJSON11:
		return []ref.ServiceID{"kms", "secretsmanager"}
	case ref.AWSQuery:
		return []ref.ServiceID{"iam", "sns", "sts"}
	case ref.EC2Query, ref.RPCv2CBOR, ref.RESTJSON1, ref.RESTXML, ref.Raw:
	}
	return nil
}

// recordedOperation is the operation an RPC request names, in X-Amz-Target
// or the form's Action.
func recordedOperation(x fuzzseed.Recorded, body []byte) string {
	for _, h := range x.Request.Headers {
		if strings.EqualFold(h.Name, "X-Amz-Target") {
			_, name, _ := strings.Cut(h.Value, ".")
			return name
		}
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return ""
	}
	return form.Get("Action")
}

func hostileJSON() []string {
	return []string{
		strings.Repeat("[", 20000), strings.Repeat(`{"a":`, 20000), `{"a":` + strings.Repeat("[", 9000) + strings.Repeat("]", 9000) + "}",
		`{"MaxNumberOfMessages":1e999999}`, `{"MaxNumberOfMessages":-0.0}`, `{"MaxNumberOfMessages":1e0,"MaxNumberOfMessages":2}`,
		`{"MaxNumberOfMessages":` + strings.Repeat("9", 5000) + "}", `{"QueueUrl":"\ud800"}`, "{\"QueueUrl\":\"\xff\"}", `{"QueueUrl":null}`, "", "null", "[]", "{}{}",
		`{"Item":{"a":{"M":{"b":{"L":[{"N":"1"},{"NULL":true},{"B":"AA=="}]}}}}}`, `{"Item":{"a":{}}}`, `{"Item":{"a":{"S":"x","N":"1"}}}`,
	}
}

func FuzzDecodeAWSJSON10(f *testing.F) { fuzzRPC(f, ref.AWSJSON10, "awsJson1_0", hostileJSON()) }

func FuzzDecodeAWSJSON11(f *testing.F) { fuzzRPC(f, ref.AWSJSON11, "awsJson1_1", hostileJSON()) }

func FuzzDecodeAWSQuery(f *testing.F) {
	fuzzRPC(f, ref.AWSQuery, "awsQuery", []string{
		"Tags.member.999999999.Key=a", "Tags.member.-1.Key=a", "Tags.member.01.Key=a&Tags.member.1.Key=b", strings.Repeat("a.", 5000) + "=b",
		"Tags.member.1=a&Tags.member.1.Key=b", "Tags=", "Tags.member=", "Tags..Key=x", "%zz=1", "a=%", "&&&", "=", "Attributes.entry.1.key=k", "Attributes.entry.1.value=v",
		strings.Repeat("a&", 5000), "MessageAttributes.entry.1.Name=n&MessageAttributes.entry.1.Value.BinaryValue=!!",
	})
}

func FuzzDecodeEC2Query(f *testing.F) {
	fuzzRPC(f, ref.EC2Query, "ec2Query", []string{
		"Filter.999999999.Name=a", "Filter.-1.Name=a", "Filter.01.Name=a&Filter.1.Name=b", strings.Repeat("Filter.1.", 5000) + "=b",
		"Filter.1=a&Filter.1.Name=b", "Filter=", "Filter.1.Value=", "Filter..Name=x", "%zz=1", "a=%", "&&&", "=", "GroupId.1=sg-0&GroupId.2=",
		strings.Repeat("a&", 5000), "MaxResults=1e999", "IpPermissions.1.FromPort=99999999999999999999", "DryRun=maybe",
	})
}

func FuzzDecodeRPCv2CBOR(f *testing.F) {
	fuzzRPC(f, ref.RPCv2CBOR, "rpcv2Cbor", []string{
		strings.Repeat("\x9f", 20000), strings.Repeat("\x81", 20000), strings.Repeat("\xc1", 20000), "\x9b\xff\xff\xff\xff\xff\xff\xff\xff", "\xbb\x7f\xff\xff\xff\xff\xff\xff\xff",
		"\x7b\x7f\xff\xff\xff\xff\xff\xff\xff", "\x5b\x00\x00\x00\x00\x7f\xff\xff\xff", "\xbf", "\xff", "\xa1\x61", "\xa1\x01\x02", "\xa2\x61a\x01\x61a\x02",
		"\xa1\x69StartTime\xc1\xfb\x7f\xf0\x00\x00\x00\x00\x00\x00", "\xa1\x69StartTime\xc1\x1b\xff\xff\xff\xff\xff\xff\xff\xff",
	})
}

// restSeed is a REST request to try on one operation: the escaped text of
// every path label, the query string, one header and the body.
type restSeed struct{ operation, label, query, header, value, body string }

// hostilePath is op's path with label, as escaped text, for every label.
func hostilePath(op *registry.Operation, label string) string {
	var b strings.Builder
	for _, s := range op.HTTP.Path {
		b.WriteByte('/')
		if literal, ok := s.(registry.Literal); ok {
			b.WriteString(url.PathEscape(literal.Value))
			continue
		}
		b.WriteString(label)
	}
	return cmp.Or(b.String(), "/")
}

// addCorpus seeds a REST target with the compliance corpus.
func addCorpus(f *testing.F, ops []fuzzOperation, corpus string) {
	f.Helper()
	for i, c := range fuzzseed.CorpusRequests(f, corpus) {
		header, value := "", ""
		if names := slices.Sorted(maps.Keys(c.Header)); len(names) > 0 {
			header, value = names[len(names)-1], c.Header.Get(names[len(names)-1])
		}
		_, query, _ := strings.Cut(c.Target, "?")
		f.Add(uint16(i*7%len(ops)), "label", query, header, value, c.Body) //nolint:gosec // below the operation count
	}
}

// fuzzREST fuzzes the decoder of a REST protocol, with the seeds of fuzzRPC.
func fuzzREST(f *testing.F, p ref.ProtocolID, corpus string, svc ref.ServiceID, seeds []restSeed) {
	f.Helper()
	ops := fuzzOperations(f, p)
	codec := server.Codecs()[p]
	for _, s := range seeds {
		i, ok := indexOf(ops, svc, s.operation)
		if !ok {
			f.Fatalf("%s has no operation %s", svc, s.operation)
		}
		f.Add(i, s.label, s.query, s.header, s.value, []byte(s.body))
	}
	if fuzzseed.Fuzzing() {
		addCorpus(f, ops, corpus)
	}
	f.Fuzz(func(t *testing.T, i uint16, label, query, header, value string, body []byte) {
		o := ops[int(i)%len(ops)]
		target := hostilePath(o.op, label) + "?" + query
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Skip()
		}
		r := httptest.NewRequestWithContext(context.Background(), o.op.HTTP.Method, "/", bytes.NewReader(body))
		r.URL, r.RequestURI = u, target
		r.Header.Set(header, value)
		// The route table sends an operation only paths its pattern matches,
		// so a path of another shape is not a request the codec sees.
		routes := registry.RouteTable{Routes: []*registry.Route{{Method: o.op.HTTP.Method, Path: o.op.HTTP.Path}}}
		if _, ok := routes.Match(r.Method, u.EscapedPath(), u.Query(), r.Header); !ok {
			t.Skip()
		}
		decodeHostile(t, codec, o, r, body)
	})
}

func FuzzDecodeRESTJSON(f *testing.F) {
	hostile := hostileJSON()
	seeds := make([]restSeed, 0, 8+len(hostile))
	seeds = append(seeds,
		restSeed{operation: "GetFunction", label: "f", query: "Qualifier=%24LATEST"},
		restSeed{operation: "GetFunction", label: "%2F%00", query: "Qualifier=a&Qualifier=b"},
		restSeed{operation: "ListFunctions", query: "MaxItems=1e3&Marker=%zz"},
		restSeed{operation: "Invoke", label: "f", header: "X-Amz-Log-Type", value: "Tail", body: "\x00\xff"},
		restSeed{operation: "CreateEventSourceMapping", body: `{"StartingPositionTimestamp":1.5e9,"BatchSize":1}`},
		restSeed{operation: "CreateEventSourceMapping", body: `{"StartingPositionTimestamp":1e999999}`},
		restSeed{operation: "CreateEventSourceMapping", body: `{"StartingPositionTimestamp":-9223372036854775808.999}`},
		restSeed{operation: "CreateFunction", body: `{"Code":{"ZipFile":"AA=="},"Environment":{"Variables":{"a":null}}}`},
	)
	for _, body := range hostile {
		seeds = append(seeds, restSeed{operation: "CreateEventSourceMapping", body: body})
	}
	fuzzREST(f, ref.RESTJSON1, "restJson1", "lambda", seeds)
}

func FuzzDecodeRESTXML(f *testing.F) {
	const ns = ` xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`
	seeds := []restSeed{
		{"CompleteMultipartUpload", "l", "uploadId=u", "", "", "<CompleteMultipartUpload" + ns + "><Part><PartNumber>1</PartNumber><ETag>&quot;e&quot;</ETag></Part><Part/></CompleteMultipartUpload>"},
		{"CompleteMultipartUpload", "l", "uploadId=u", "", "", "<CompleteMultipartUpload><Part><PartNumber>" + strings.Repeat("9", 4000) + "</PartNumber></Part></CompleteMultipartUpload>"},
		{"DeleteObjects", "l", "delete", "Content-Md5", "x", "<Delete><Quiet>true</Quiet><Object><Key>a&#x0;</Key><Size>1</Size></Object></Delete>"},
		{"DeleteObjects", "l", "delete", "", "", "<Delete><Object><Key><![CDATA[a<b]]></Key><LastModifiedTime>Tue, 29 Apr 2014 18:30:38 GMT</LastModifiedTime></Object></Delete>"},
		{"DeleteObjects", "l", "delete", "", "", `<!DOCTYPE a [<!ENTITY x "x"><!ENTITY y "&x;&x;&x;">]><Delete><Object><Key>&y;</Key></Object></Delete>`},
		{"DeleteObjects", "l", "delete", "", "", `<!DOCTYPE a [<!ENTITY x SYSTEM "file:///etc/passwd">]><Delete><Object><Key>&x;</Key></Object></Delete>`},
		{"DeleteObjects", "l", "delete", "", "", strings.Repeat("<Delete>", 5000)},
		{"DeleteObjects", "l", "delete", "", "", "<Delete>" + strings.Repeat("<Object/>", 3000) + "</Delete>"},
		{"PutBucketLifecycleConfiguration", "l", "lifecycle", "", "", "<LifecycleConfiguration><Rule><ID>i</ID><Filter><And><Prefix>p</Prefix><Tag><Key>k</Key><Value>v</Value></Tag></And></Filter><Status>Enabled</Status><Expiration><Days>1</Days><Date>2030-01-01T00:00:00Z</Date></Expiration></Rule></LifecycleConfiguration>"},
		{"PutBucketNotificationConfiguration", "l", "notification", "", "", "<NotificationConfiguration><QueueConfiguration><Queue>arn:aws:sqs:us-east-1:000000000000:q</Queue><Event>s3:ObjectCreated:*</Event><Filter><S3Key><FilterRule><Name>prefix</Name><Value>a</Value></FilterRule></S3Key></Filter></QueueConfiguration><EventBridgeConfiguration/></NotificationConfiguration>"},
		{"PutBucketAcl", "l", "acl", "", "", `<AccessControlPolicy><AccessControlList><Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="Group"><URI>u</URI></Grantee></Grant></AccessControlList></AccessControlPolicy>`},
		{"PutObject", "%2e%2e%2F", "x-id=PutObject", "X-Amz-Meta-A", "\xe9", "body"},
		{"GetObject", "l", "versionId=&partNumber=1", "If-Modified-Since", "Tue, 29 Apr 2014 18:30:38 GMT", ""},
	}
	if fuzzseed.Fuzzing() {
		seeds = append(seeds, recordedXML(f)...)
	}
	fuzzREST(f, ref.RESTXML, "restXml", "s3", seeds)
}

// recordedXML are the XML bodies recorded from S3 clients.
func recordedXML(f *testing.F) []restSeed {
	f.Helper()
	operations := map[string]string{
		"lifecycle": "PutBucketLifecycleConfiguration", "notification": "PutBucketNotificationConfiguration",
		"delete": "DeleteObjects", "uploadId": "CompleteMultipartUpload",
	}
	var out []restSeed
	for _, x := range fuzzseed.RecordedRequests(f, "s3") {
		body, _ := fuzzseed.Bytes(x.Request.Body)
		if !bytes.HasPrefix(body, []byte("<")) {
			continue
		}
		_, query, _ := strings.Cut(x.Request.URL, "?")
		key, _, _ := strings.Cut(query, "=")
		if op, ok := operations[key]; ok {
			out = append(out, restSeed{operation: op, label: "l", query: query, body: string(body)})
		}
	}
	return out
}
