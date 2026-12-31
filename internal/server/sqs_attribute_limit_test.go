package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// A message takes up to 100 message attributes since 2026-12-21, sent to a
// queue or delivered raw by SNS (sqs.md 6.1, sns.md 5.2). These tests send
// n String attributes a0 to a<n-1> valued v<i>.

// The digests of 11 and of 100 such attributes under the algorithm AWS
// publishes for MD5OfMessageAttributes (sqs.md 6.3), computed outside the
// repo by a Python script that reproduces sqs.md 6.3's AWS-recorded
// vectors; names are digested in byte order, a10 before a2.
const (
	md5Of11StringAttributes  = "e7ad30e0d643925bcc9f83af37017807"
	md5Of100StringAttributes = "8a02ce2a2c566b7df3590bbc43ef3738"
)

// jsonAttributes renders the n attributes as a JSON-protocol
// MessageAttributes value.
func jsonAttributes(t *testing.T, n int) string {
	t.Helper()
	attrs := map[string]map[string]string{}
	for i := range n {
		attrs["a"+strconv.Itoa(i)] = map[string]string{"DataType": "String", "StringValue": "v" + strconv.Itoa(i)}
	}
	out, err := json.Marshal(attrs)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// addQueryAttributes adds the n attributes to an awsQuery form as the
// entries of the map named prefix: "MessageAttribute" with "Name" keys for
// SQS, "MessageAttributes.entry" with "Name" keys for SNS.
func addQueryAttributes(form url.Values, prefix string, n int) {
	for i := range n {
		entry := prefix + "." + strconv.Itoa(i+1)
		form.Set(entry+".Name", "a"+strconv.Itoa(i))
		form.Set(entry+".Value.DataType", "String")
		form.Set(entry+".Value.StringValue", "v"+strconv.Itoa(i))
	}
}

// receivedMessage is a message a JSON-protocol ReceiveMessage returned.
type receivedMessage struct {
	Body                   string
	MD5OfMessageAttributes string
	MessageAttributes      map[string]struct{ DataType, StringValue string }
}

// receiveWithAttributes returns up to ten messages of the default
// account's queue with all their message attributes.
func receiveWithAttributes(t *testing.T, endpoint, queue string) []receivedMessage {
	t.Helper()
	got := mustSQS(t, endpoint, "ReceiveMessage", `{"QueueUrl":"`+endpoint+`/000000000000/`+queue+`","MaxNumberOfMessages":10,"MessageAttributeNames":["All"]}`)
	var out struct{ Messages []receivedMessage }
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("ReceiveMessage = %s: %v", got, err)
	}
	return out.Messages
}

// Over awsJson1_0 and over awsQuery a send of 100 message attributes is
// accepted with the published digest and a receive returns all 100. The
// 101st is refused on both; AWS's answer to it is unrecorded, and the code
// is the one recorded for the 11th under the old limit (inferred, switch
// sqs.message-attributes.over-limit).
func TestSQSTakes100MessageAttributesOnBothProtocols(t *testing.T) {
	_, endpoint := adminServer(t, server.Config{})
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"json"}`)
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"query"}`)

	jsonQueue := endpoint + "/000000000000/json"
	sent := mustSQS(t, endpoint, "SendMessage", `{"QueueUrl":"`+jsonQueue+`","MessageBody":"hundred","MessageAttributes":`+jsonAttributes(t, 100)+`}`)
	if !strings.Contains(sent, `"MD5OfMessageAttributes":"`+md5Of100StringAttributes+`"`) {
		t.Errorf("JSON SendMessage with 100 attributes = %s, want MD5OfMessageAttributes %s", sent, md5Of100StringAttributes)
	}
	msgs := receiveWithAttributes(t, endpoint, "json")
	if len(msgs) != 1 || len(msgs[0].MessageAttributes) != 100 || msgs[0].MD5OfMessageAttributes != md5Of100StringAttributes ||
		msgs[0].MessageAttributes["a99"].StringValue != "v99" {
		t.Errorf("JSON ReceiveMessage = %+v, want one message with the 100 attributes", msgs)
	}
	status, _, over := sqsCall(t, endpoint, "SendMessage", `{"QueueUrl":"`+jsonQueue+`","MessageBody":"over","MessageAttributes":`+jsonAttributes(t, 101)+`}`)
	if status != http.StatusBadRequest || !strings.Contains(over, "InvalidParameterValue") {
		t.Errorf("JSON SendMessage with 101 attributes = %d %s, want 400 InvalidParameterValue", status, over)
	}

	queryQueue := endpoint + "/000000000000/query"
	form := url.Values{"Action": {"SendMessage"}, "Version": {"2012-11-05"}, "QueueUrl": {queryQueue}, "MessageBody": {"hundred"}}
	addQueryAttributes(form, "MessageAttribute", 100)
	if w := queryCall(t, dummy, endpoint, "sqs", form); w.status != http.StatusOK || xmlElement(t, w.body, "MD5OfMessageAttributes") != md5Of100StringAttributes {
		t.Errorf("Query SendMessage with 100 attributes = %d %s, want MD5OfMessageAttributes %s", w.status, w.body, md5Of100StringAttributes)
	}
	w := queryCall(t, dummy, endpoint, "sqs", url.Values{
		"Action": {"ReceiveMessage"}, "Version": {"2012-11-05"}, "QueueUrl": {queryQueue}, "MessageAttributeName.1": {"All"},
	})
	if w.status != http.StatusOK || strings.Count(w.body, "<MessageAttribute>") != 100 ||
		xmlElement(t, w.body, "MD5OfMessageAttributes") != md5Of100StringAttributes {
		t.Errorf("Query ReceiveMessage = %d with %d attributes: %s", w.status, strings.Count(w.body, "<MessageAttribute>"), w.body)
	}
	form = url.Values{"Action": {"SendMessage"}, "Version": {"2012-11-05"}, "QueueUrl": {queryQueue}, "MessageBody": {"over"}}
	addQueryAttributes(form, "MessageAttribute", 101)
	if w := queryCall(t, dummy, endpoint, "sqs", form); w.status != http.StatusBadRequest || parseXMLError(t, w).Code != "InvalidParameterValue" {
		t.Errorf("Query SendMessage with 101 attributes = %d %s, want 400 InvalidParameterValue", w.status, w.body)
	}
}

// sns.md 5.2: a raw delivery to SQS carries up to 100 message attributes
// ("For Amazon SQS subscriptions with Raw Message Delivery enabled, a
// maximum of 100 message attributes can be sent", AWS's raw delivery page,
// read 2026-12-30). A publish with more is accepted and reaches a
// subscription without raw delivery ("To send more than 100 message
// attributes, you must disable Raw Message Delivery"), and SNS discards the
// raw one. Whether AWS dead-letters the discarded message is unrecorded, so
// the subscription's dead-letter queue is not looked at.
func TestSNSRawDeliveryCarriesUpTo100MessageAttributes(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	for _, name := range []string{"raw", "enveloped", "letters"} {
		mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"`+name+`"}`)
	}
	const arn = "arn:aws:sqs:us-east-1:000000000000:"
	topic := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}), "TopicArn")
	mustSNS(t, endpoint, url.Values{
		"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {arn + "raw"},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"},
		"Attributes.entry.2.key": {"RedrivePolicy"}, "Attributes.entry.2.value": {`{"deadLetterTargetArn":"` + arn + `letters"}`},
	})
	mustSNS(t, endpoint, url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {arn + "enveloped"}})
	for _, n := range []int{11, 100, 101} {
		form := url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"published with " + strconv.Itoa(n)}}
		addQueryAttributes(form, "MessageAttributes.entry", n)
		mustSNS(t, endpoint, form)
	}
	settleServer(t, c)

	raw := map[string]receivedMessage{}
	for _, m := range receiveWithAttributes(t, endpoint, "raw") {
		raw[m.Body] = m
	}
	for body, want := range map[string]struct {
		count  int
		digest string
	}{
		"published with 11":  {11, md5Of11StringAttributes},
		"published with 100": {100, md5Of100StringAttributes},
	} {
		m, ok := raw[body]
		if !ok || len(m.MessageAttributes) != want.count || m.MD5OfMessageAttributes != want.digest {
			t.Errorf("raw queue: %q arrived %v with %d attributes and digest %q, want %d and %s",
				body, ok, len(m.MessageAttributes), m.MD5OfMessageAttributes, want.count, want.digest)
		}
	}
	if _, ok := raw["published with 101"]; ok {
		t.Error("raw queue holds the message published with 101 attributes, which SNS discards")
	}

	enveloped := receiveWithAttributes(t, endpoint, "enveloped")
	counts := make([]int, 0, len(enveloped))
	for _, m := range enveloped {
		var envelope struct{ MessageAttributes map[string]json.RawMessage }
		if err := json.Unmarshal([]byte(m.Body), &envelope); err != nil {
			t.Fatalf("envelope %s: %v", m.Body, err)
		}
		counts = append(counts, len(envelope.MessageAttributes))
	}
	slices.Sort(counts)
	if !slices.Equal(counts, []int{11, 100, 101}) {
		t.Errorf("enveloped queue: attribute counts %v, want 11, 100 and 101", counts)
	}
}
