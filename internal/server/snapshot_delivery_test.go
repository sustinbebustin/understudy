package server_test

import (
	"bytes"
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// A delivery still pending when a snapshot is saved is state in the archive
// (ARCHITECTURE.md 16). A load answers, lists the delivery as pending and
// attempts it once it falls due, and the queue receives it once.
func TestAdminSnapshotLoadRestoresAPendingDelivery(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	const queueARN = "arn:aws:sqs:us-east-1:000000000000:work"
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"work"}`)
	topic := element(t, mustSNS(t, endpoint, url.Values{"Action": {"CreateTopic"}, "Name": {"orders"}}), "TopicArn")
	mustSNS(t, endpoint, url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {queueARN}})
	// Every attempt is throttled, so on the frozen clock the delivery stays
	// pending once its retries without a delay are spent (sns.md 7.2).
	if _, err := c.PutFault(t.Context(), admin.FaultRule{
		ID: "throttle-deliveries", Phase: admin.RequestPhase,
		Match:   admin.FaultMatch{Operations: []string{"sqs.SendMessage"}, Origin: admin.InternalOrigin},
		Action:  admin.Throttle{},
		Trigger: admin.Always{},
	}); err != nil {
		t.Fatal(err)
	}
	mustSNS(t, endpoint, url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"pending at the save"}})
	pending := func(when string) {
		t.Helper()
		if settled, err := c.Settle(t.Context(), waitTimeout); err != nil || !settled.Settled {
			t.Fatalf("settle %s = %+v, %v", when, settled, err)
		}
		res, err := c.Resources(t.Context(), admin.ResourceQuery{Services: []string{"outbox"}})
		if err != nil || len(res) != 1 || res[0].ARN != queueARN {
			t.Fatalf("outbox resources %s = %+v, %v; want the one delivery pending into %s", when, res, err, queueARN)
		}
	}
	pending("before the save")
	var archive bytes.Buffer
	if _, err := c.SaveSnapshot(t.Context(), &archive, admin.SaveOptions{}); err != nil {
		t.Fatal(err)
	}

	// Bounded, so a load that never answers fails here.
	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	defer cancel()
	if _, err := c.LoadSnapshot(ctx, &archive); err != nil {
		t.Fatalf("loading an archive that holds a pending delivery: %v", err)
	}
	pending("after the load")
	if err := c.ClearFaults(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ChangeClock(t.Context(), admin.Advance{By: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if settled, err := c.Settle(t.Context(), waitTimeout); err != nil || !settled.Settled {
		t.Fatalf("settle after the retry fell due = %+v, %v", settled, err)
	}
	attrs := mustSQS(t, endpoint, "GetQueueAttributes", `{"QueueUrl":"`+endpoint+`/000000000000/work","AttributeNames":["ApproximateNumberOfMessages"]}`)
	if !strings.Contains(attrs, `"ApproximateNumberOfMessages":"1"`) {
		t.Fatalf("queue attributes after the load and the retry = %s, want the loaded delivery made once", attrs)
	}
}
