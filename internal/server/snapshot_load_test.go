package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// saveAndLoad saves c's server to an archive and loads it back. The load
// has waitTimeout to answer: one that reads a cell the way a request does
// waits for the gate it holds itself, and would never answer.
func saveAndLoad(t *testing.T, c *admin.Client) {
	t.Helper()
	var archive bytes.Buffer
	if _, err := c.SaveSnapshot(t.Context(), &archive, admin.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	defer cancel()
	if _, err := c.LoadSnapshot(ctx, &archive); err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
}

// The deliveries of a FIFO topic still pending when a snapshot is saved are
// pending after its load, and reach their queue once each, in the order of
// their message group (sns.md 4.3, ARCHITECTURE.md 16).
func TestSnapshotLoadKeepsPendingFIFODeliveriesInOrder(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	sns := func(form url.Values) string {
		t.Helper()
		status, body := snsCall(t, endpoint, form)
		if status != http.StatusOK {
			t.Fatalf("%s = %d %s", form.Get("Action"), status, body)
		}
		return body
	}
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"orders.fifo","Attributes":{"FifoQueue":"true"}}`)
	topic := element(t, sns(url.Values{
		"Action": {"CreateTopic"}, "Name": {"orders.fifo"},
		"Attributes.entry.1.key": {"FifoTopic"}, "Attributes.entry.1.value": {"true"},
	}), "TopicArn")
	sns(url.Values{
		"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-east-1:000000000000:orders.fifo"},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"},
	})
	// A throttled delivery stays pending on the frozen clock once its
	// retries without a delay are spent (sns.md 7.2).
	if _, err := c.PutFault(t.Context(), admin.FaultRule{
		ID: "throttle-deliveries", Phase: admin.RequestPhase,
		Match:   admin.FaultMatch{Operations: []string{"sqs.SendMessage"}, Origin: admin.InternalOrigin},
		Action:  admin.Throttle{},
		Trigger: admin.Always{},
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"m1", "m2", "m3", "m4", "m5"}
	for _, body := range want {
		sns(url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {body}, "MessageGroupId": {"g"}, "MessageDeduplicationId": {body}})
	}
	settleServer(t, c)

	saveAndLoad(t, c)
	pending, err := c.Resources(t.Context(), admin.ResourceQuery{Services: []string{"outbox"}})
	if err != nil || len(pending) != len(want) {
		t.Fatalf("outbox resources after the load = %+v, %v; want the %d pending deliveries", pending, err, len(want))
	}
	if err := c.ClearFaults(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ChangeClock(t.Context(), admin.Advance{By: time.Minute}); err != nil {
		t.Fatal(err)
	}
	settleServer(t, c)

	var received struct{ Messages []struct{ Body string } }
	answer := mustSQS(t, endpoint, "ReceiveMessage", `{"QueueUrl":"`+endpoint+`/000000000000/orders.fifo","MaxNumberOfMessages":10}`)
	if err := json.Unmarshal([]byte(answer), &received); err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(received.Messages))
	for i, m := range received.Messages {
		got[i] = m.Body
	}
	if !slices.Equal(got, want) {
		t.Errorf("the queue received %q, want %q", got, want)
	}
}

// A snapshot that holds SES state loads, and a message recorded after the
// load lists after the loaded ones.
func TestSnapshotLoadKeepsSESMessagesInOrder(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	verify := func(addr string) {
		t.Helper()
		if status, body := sesCall(t, endpoint, url.Values{"Action": {"VerifyEmailIdentity"}, "EmailAddress": {addr}}); status != http.StatusOK {
			t.Fatalf("VerifyEmailIdentity(%s) = %d %s", addr, status, body)
		}
	}
	verify("a@example.com")
	verify("b@example.com")
	saveAndLoad(t, c)
	verify("c@example.com")

	page, err := c.SESMessages(t.Context(), admin.SESMessageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(page.Messages))
	for i := range page.Messages {
		got[i] = page.Messages[i].To[0]
	}
	if want := []string{"a@example.com", "b@example.com", "c@example.com"}; !slices.Equal(got, want) {
		t.Errorf("messages after the load are to %q, want %q", got, want)
	}
}
