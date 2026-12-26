package server_test

import (
	"fmt"
	"net/http"
	"regexp"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sustinbebustin/understudy/internal/server"
)

// s3Root signs S3 requests as the default account's root.
var s3Root = signer{key: "test", secret: "test"}

// mustS3 sends a header-signed S3 request and fails the test unless it
// answers want.
func mustS3(t *testing.T, method, target, body string, want int) {
	t.Helper()
	if got := s3Call(t, s3Root, method, target, body); got.status != want {
		t.Fatalf("%s %s = %d %s, want %d", method, target, got.status, got.body, want)
	}
}

// eventBridgeEnabled is the notification configuration that turns
// EventBridge on, as the documentation's REST example writes it (s3.md
// 13.3).
const eventBridgeEnabled = `<NotificationConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><EventBridgeConfiguration></EventBridgeConfiguration></NotificationConfiguration>`

// sequencerForm is a sequencer as S3 writes it: 18 upper-case hex digits
// (s3.md 13.3, inferred to be the notification record's form).
var sequencerForm = regexp.MustCompile(`^[0-9A-F]{18}$`)

// s3Detail returns the detail of an aws.s3 event with its request-id and
// sequencer replaced by placeholders after checking their form, and the
// sequencer it carried.
func s3Detail(t *testing.T, ev map[string]any) (detail map[string]any, sequencer string) {
	t.Helper()
	detail, ok := ev["detail"].(map[string]any)
	if !ok {
		t.Fatalf("event %v has no detail object", ev)
	}
	if id, ok := detail["request-id"].(string); !ok || id == "" {
		t.Errorf("detail %v has no request-id", detail)
	}
	detail["request-id"] = "<request-id>"
	object, ok := detail["object"].(map[string]any)
	if !ok {
		t.Fatalf("detail %v has no object", detail)
	}
	sequencer, ok = object["sequencer"].(string)
	if !ok || !sequencerForm.MatchString(sequencer) {
		t.Errorf("object.sequencer = %v, want 18 upper-case hex digits", object["sequencer"])
	}
	object["sequencer"] = "<sequencer>"
	return detail, sequencer
}

// A bucket whose notification configuration enables EventBridge puts an
// Object Created event for a PutObject and an Object Deleted event for a
// DeleteObject on the default bus of the bucket owner's account and the
// bucket's Region, where a rule on source aws.s3 sends them to its target
// (s3.md 13.3). The envelope and the detail are the documented ones: the
// bucket's ARN in resources, the key as stored, the unquoted ETag, the
// requester's account, and for the removal of an unversioned object
// "Permanently Deleted" with an object of key and sequencer only. The
// sequencers of the key's two events increase.
func TestS3EventBridgeBucketPutsObjectEventsOnTheDefaultBus(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	queueURL := ssmEventQueue(t, endpoint, "s3-ev", `{"source":["aws.s3"],"detail":{"bucket":{"name":["eb-bkt"]}}}`)
	mustS3(t, http.MethodPut, endpoint+"/eb-bkt", "", http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/eb-bkt?notification", eventBridgeEnabled, http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/eb-bkt/in/a%20b@c.txt", "abc", http.StatusOK)
	mustS3(t, http.MethodDelete, endpoint+"/eb-bkt/in/a%20b@c.txt", "", http.StatusNoContent)

	got := map[string]map[string]any{}
	sequencers := map[string]string{}
	for _, ev := range receivedEvents(t, c, endpoint, queueURL) {
		kind, ok := ev["detail-type"].(string)
		if !ok {
			t.Fatalf("event %v has no detail-type", ev)
		}
		ev["detail"], sequencers[kind] = s3Detail(t, ev)
		got[kind] = ev
	}
	envelope := func(detailType string, detail map[string]any) map[string]any {
		return map[string]any{
			"version": "0", "id": "<id>", "time": "<time>",
			"source": "aws.s3", "detail-type": detailType,
			"account": "000000000000", "region": "us-east-1",
			"resources": []any{"arn:aws:s3:::eb-bkt"},
			"detail":    detail,
		}
	}
	common := func(object map[string]any) map[string]any {
		return map[string]any{
			"version": "0", "event-version": "1.3",
			"bucket": map[string]any{"name": "eb-bkt"}, "object": object,
			"request-id": "<request-id>", "requester": "000000000000", "source-ip-address": "127.0.0.1",
		}
	}
	created := common(map[string]any{"key": "in/a b@c.txt", "size": float64(3), "etag": "900150983cd24fb0d6963f7d28e17f72", "sequencer": "<sequencer>"})
	created["reason"] = "PutObject"
	deleted := common(map[string]any{"key": "in/a b@c.txt", "sequencer": "<sequencer>"})
	deleted["reason"], deleted["deletion-type"] = "DeleteObject", "Permanently Deleted"
	want := map[string]map[string]any{
		"Object Created": envelope("Object Created", created),
		"Object Deleted": envelope("Object Deleted", deleted),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("aws.s3 events the rule's queue received (-want +got):\n%s", diff)
	}
	if sequencers["Object Created"] >= sequencers["Object Deleted"] {
		t.Errorf("sequencers of the key: created %s, deleted %s; want them to increase", sequencers["Object Created"], sequencers["Object Deleted"])
	}
}

// A bucket without an EventBridgeConfiguration sends nothing to
// EventBridge, and one whose configuration is cleared stops sending
// (s3.md 13.3): the rule's queue holds only the event of the object
// written while it was enabled.
func TestS3EventBridgeOnlyWhileEnabled(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{})
	queueURL := ssmEventQueue(t, endpoint, "s3-ev-off", `{"source":["aws.s3"]}`)
	mustS3(t, http.MethodPut, endpoint+"/eb-off", "", http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/eb-off/before", "abc", http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/eb-off?notification", eventBridgeEnabled, http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/eb-off/during", "abc", http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/eb-off?notification", `<NotificationConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"/>`, http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/eb-off/after", "abc", http.StatusOK)

	events := receivedEvents(t, c, endpoint, queueURL)
	keys := make([]string, 0, len(events))
	for _, ev := range events {
		detail, _ := s3Detail(t, ev)
		object, ok := detail["object"].(map[string]any)
		if !ok {
			t.Fatalf("detail %v has no object", detail)
		}
		keys = append(keys, fmt.Sprint(object["key"]))
	}
	if diff := cmp.Diff([]string{"during"}, keys); diff != "" {
		t.Errorf("keys of the events received (-want +got):\n%s", diff)
	}
}
