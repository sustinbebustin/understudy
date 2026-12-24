package server_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/server"
)

func kinesisOp(op, body string) benchCall {
	return jsonOp(dummy, "kinesis", "1.1", "Kinesis_20131202."+op, []byte(body))
}

// putRecords is a PutRecords of n records of 1 KiB to the stream s.
func putRecords(n int) benchCall {
	records := make([]string, n)
	for i := range records {
		records[i] = `{"PartitionKey":"k` + strconv.Itoa(i) + `","Data":"` + b64(benchText(1024)) + `"}`
	}
	return kinesisOp("PutRecords", `{"StreamName":"s","Records":[`+strings.Join(records, ",")+`]}`)
}

// BenchmarkKinesisPutRecords is one PutRecords of 100 records of 1 KiB to a
// stream of four shards.
func BenchmarkKinesisPutRecords(b *testing.B) {
	c := newBenchEnv(b, server.Config{}).client(b)
	c.must(kinesisOp("CreateStream", `{"StreamName":"s","ShardCount":4}`))
	call := putRecords(100)
	b.ReportAllocs()
	for b.Loop() {
		c.must(call)
	}
}

// BenchmarkKinesisGetRecords is one GetRecords of 100 records at the end of
// a shard that holds many.
func BenchmarkKinesisGetRecords(b *testing.B) {
	for _, depth := range []int{100, 10_000, 100_000} {
		b.Run(fmt.Sprintf("records=%d", depth), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			c.must(kinesisOp("CreateStream", `{"StreamName":"s","ShardCount":1}`))
			put, start := putRecords(100), ""
			for range depth / 100 {
				c.must(put)
				start = c.member("SequenceNumber")
			}
			c.must(kinesisOp("GetShardIterator", `{"StreamName":"s","ShardId":"shardId-000000000000","ShardIteratorType":"AT_SEQUENCE_NUMBER","StartingSequenceNumber":"`+start+`"}`))
			get := kinesisOp("GetRecords", `{"ShardIterator":"`+c.member("ShardIterator")+`","Limit":100}`)
			b.ReportAllocs()
			for b.Loop() {
				c.must(get)
			}
			if n := strings.Count(c.body.String(), `"PartitionKey"`); n != 100 {
				b.Fatalf("GetRecords returned %d records, want 100", n)
			}
		})
	}
}

func kmsOp(op, body string) benchCall {
	return jsonOp(dummy, "kms", "1.1", "TrentService."+op, []byte(body))
}

// BenchmarkKMS is one Encrypt or Decrypt of 1 KiB under a symmetric key.
func BenchmarkKMS(b *testing.B) {
	c := newBenchEnv(b, server.Config{}).client(b)
	c.must(kmsOp("CreateKey", "{}"))
	encrypt := kmsOp("Encrypt", `{"KeyId":"`+c.member("KeyId")+`","Plaintext":"`+b64(benchText(1024))+`"}`)
	c.must(encrypt)
	decrypt := kmsOp("Decrypt", `{"CiphertextBlob":"`+c.member("CiphertextBlob")+`"}`)
	for _, op := range []struct {
		name string
		call benchCall
	}{{"Encrypt", encrypt}, {"Decrypt", decrypt}} {
		b.Run(op.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c.must(op.call)
			}
		})
	}
}

// benchStored are how many parameters and secrets the read benchmarks
// store beside the one they read.
var benchStored = []int{1, 10_000}

// BenchmarkSecretsManagerGet is one GetSecretValue.
func BenchmarkSecretsManagerGet(b *testing.B) {
	for _, n := range benchStored {
		b.Run(fmt.Sprintf("secrets=%d", n), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			for i := range n {
				c.must(jsonOp(dummy, "secretsmanager", "1.1", "secretsmanager.CreateSecret",
					fmt.Appendf(nil, `{"Name":"app/%d","SecretString":"{\"password\":\"hunter2\"}","ClientRequestToken":"token-%032d"}`, i, i)))
			}
			call := jsonOp(dummy, "secretsmanager", "1.1", "secretsmanager.GetSecretValue", []byte(`{"SecretId":"app/0"}`))
			b.ReportAllocs()
			for b.Loop() {
				c.must(call)
			}
		})
	}
}

// fillParameters puts n parameters under /app/, a SecureString first.
func fillParameters(c *benchClient, n int) {
	for i := range n {
		kind := "String"
		if i == 0 {
			kind = "SecureString"
		}
		c.must(jsonOp(dummy, "ssm", "1.1", "AmazonSSM.PutParameter", fmt.Appendf(nil, `{"Name":"/app/p%d","Value":"value-%d","Type":%q}`, i, i, kind)))
	}
}

// BenchmarkSSMGetParameter is one GetParameter of a SecureString, encrypted
// and decrypted.
func BenchmarkSSMGetParameter(b *testing.B) {
	for _, n := range benchStored {
		b.Run(fmt.Sprintf("parameters=%d", n), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			fillParameters(c, n)
			for _, decrypt := range []string{"false", "true"} {
				call := jsonOp(dummy, "ssm", "1.1", "AmazonSSM.GetParameter", []byte(`{"Name":"/app/p0","WithDecryption":`+decrypt+`}`))
				b.Run("decrypt="+decrypt, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						c.must(call)
					}
				})
			}
		})
	}
}

// BenchmarkSSMGetParametersByPath is one page of ten parameters.
func BenchmarkSSMGetParametersByPath(b *testing.B) {
	for _, n := range []int{10, 10_000} {
		b.Run(fmt.Sprintf("parameters=%d", n), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			fillParameters(c, n)
			call := jsonOp(dummy, "ssm", "1.1", "AmazonSSM.GetParametersByPath", []byte(`{"Path":"/app","Recursive":true}`))
			b.ReportAllocs()
			for b.Loop() {
				c.must(call)
			}
		})
	}
}

func logsOp(tb testing.TB, op string, in any) benchCall {
	tb.Helper()
	return jsonOp(dummy, "logs", "1.1", "Logs_20140328."+op, jsonBody(tb, in))
}

// logBatch is a PutLogEvents of n lines to the stream s of the group g, all
// stamped with the one instant it is built at. A batch put again then sorts
// after its earlier copy, as an agent's next batch does; one that spanned
// two milliseconds would sort into it, and each put would merge the stream.
func logBatch(tb testing.TB, n int) benchCall {
	tb.Helper()
	now := time.Now().UnixMilli()
	events := make([]map[string]any, n)
	for i := range events {
		events[i] = map[string]any{"timestamp": now, "message": "line " + strconv.Itoa(i) + " " + benchText(100)}
	}
	return logsOp(tb, "PutLogEvents", map[string]any{"logGroupName": "g", "logStreamName": "s", "logEvents": events})
}

// renewStream is after how many puts BenchmarkLogsPutLogEvents replaces a
// stream that starts empty.
const renewStream = 100

// BenchmarkLogsPutLogEvents is one PutLogEvents of ten lines to a stream
// that holds many, as a function that logs ten lines makes on each
// invocation of one environment.
func BenchmarkLogsPutLogEvents(b *testing.B) {
	for _, depth := range []int{0, 10_000, 100_000} {
		b.Run(fmt.Sprintf("events=%d", depth), func(b *testing.B) {
			c := newBenchEnv(b, server.Config{}).client(b)
			c.must(logsOp(b, "CreateLogGroup", map[string]any{"logGroupName": "g"}))
			stream := map[string]any{"logGroupName": "g", "logStreamName": "s"}
			create, drop := logsOp(b, "CreateLogStream", stream), logsOp(b, "DeleteLogStream", stream)
			c.must(create)
			const batch = 5_000
			for range depth / batch {
				c.must(logBatch(b, batch))
			}
			put := logBatch(b, 10)
			b.ReportAllocs()
			for n := 1; b.Loop(); n++ {
				c.must(put)
				// The puts would otherwise grow the stream that starts empty
				// with the iteration count.
				if depth == 0 && n%renewStream == 0 {
					c.must(drop)
					c.must(create)
				}
			}
		})
	}
}

// xmlMember is the text of the first <name> element of the last answer.
func (c *benchClient) xmlMember(name string) string {
	_, rest, _ := strings.Cut(c.body.String(), "<"+name+">")
	v, _, _ := strings.Cut(rest, "<")
	return v
}

// BenchmarkIAMEnforce is one GetQueueUrl by an IAM user, with iam.enforce
// off and on; the user's grant is an inline policy of n statements, the
// last of which allows the call, or the AWS managed ReadOnlyAccess.
func BenchmarkIAMEnforce(b *testing.B) {
	inline := func(n int) url.Values {
		sts := make([]string, 0, n)
		for i := range n - 1 {
			sts = append(sts, fmt.Sprintf(`{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::b-%d/*"}`, i))
		}
		sts = append(sts, `{"Effect":"Allow","Action":"sqs:*","Resource":"arn:aws:sqs:*:*:work*"}`)
		return url.Values{"Action": {"PutUserPolicy"}, "UserName": {"u"}, "PolicyName": {"p"}, "PolicyDocument": {`{"Version":"2012-10-17","Statement":[` + strings.Join(sts, ",") + `]}`}}
	}
	managed := url.Values{"Action": {"AttachUserPolicy"}, "UserName": {"u"}, "PolicyArn": {"arn:aws:iam::aws:policy/ReadOnlyAccess"}}
	for _, v := range []struct {
		name  string
		mode  server.IAMEnforce
		grant url.Values
	}{
		{"off", server.IAMEnforceOff, inline(1)},
		{"enforce/statements=1", server.IAMEnforceEnforce, inline(1)},
		{"enforce/statements=20", server.IAMEnforceEnforce, inline(20)},
		{"enforce/managed", server.IAMEnforceEnforce, managed},
	} {
		b.Run(v.name, func(b *testing.B) {
			c := newBenchEnv(b, server.Config{IAMEnforce: v.mode}).client(b)
			iam := func(form url.Values) {
				form.Set("Version", "2010-05-08")
				c.must(queryOp(dummy, "iam", form))
			}
			newBenchQueue(b, c, "work", nil)
			iam(url.Values{"Action": {"CreateUser"}, "UserName": {"u"}})
			iam(v.grant)
			iam(url.Values{"Action": {"CreateAccessKey"}, "UserName": {"u"}})
			u := signer{key: c.xmlMember("AccessKeyId"), secret: c.xmlMember("SecretAccessKey")}
			call := jsonOp(u, "sqs", "1.0", "AmazonSQS.GetQueueUrl", []byte(`{"QueueName":"work"}`))
			b.ReportAllocs()
			for b.Loop() {
				c.must(call)
			}
			if c.status != http.StatusOK {
				b.Fatalf("GetQueueUrl = %d %s", c.status, c.body.Bytes())
			}
		})
	}
}
