package notify_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/service/s3/notify"
)

// busDocumented is the object event of the "EventBridge event message
// structure" examples (s3.md 13.3) with its change left to each case: the
// bucket, key, request and requester the examples show.
func busDocumented(version string, change notify.Change) notify.Event {
	return notify.Event{
		Time:   time.Date(2021, time.November, 12, 0, 0, 0, 0, time.UTC),
		Region: "ca-central-1",
		Bucket: notify.Bucket{
			Name:    "amzn-s3-demo-bucket1",
			ARN:     aws.ARN{Partition: "aws", Service: "s3", Resource: "amzn-s3-demo-bucket1"},
			Account: aws.DefaultAccount(),
		},
		Key:       "example-key",
		VersionID: version,
		Change:    change,
		Request:   notify.Request{ID: "N4N7GDK58NMKJ12R", Requester: "123456789012", SourceIP: "192.0.2.1"},
	}
}

// Each detail is the documented example's, member for member in AWS's
// order (s3.md 13.3). The sequencer is in the notification record's form,
// 18 upper-case hex digits, where the older examples show 16 lower-case
// ones (inferred). The tagging details have no documented example: they
// carry the etag without size, sequencer or reason, as the recorded Object
// ACL Updated event does (inferred).
func TestEventBridgeDetailsMatchTheDocumentedExamples(t *testing.T) {
	const (
		etag    = "b1946ac92492d2347c6235b4d2611184"
		version = "IYV3p45BT0ac8hjHg1houSdS1a.Mro8e"
		head    = `{"version":"0","event-version":"1.3","bucket":{"name":"amzn-s3-demo-bucket1"},"object":{"key":"example-key",`
		tail    = `"request-id":"N4N7GDK58NMKJ12R","requester":"123456789012","source-ip-address":"192.0.2.1"`
	)
	const sequencer notify.Sequencer = 0x617f08299329d189
	for name, tc := range map[string]struct {
		ev         notify.Event
		detailType string
		detail     string
	}{
		// "Object created"
		"PutObject": {
			ev:         busDocumented(version, notify.Created{Action: notify.CreatedPut, Size: 5, ETag: etag, Sequencer: sequencer}),
			detailType: "Object Created",
			detail:     head + `"size":5,"etag":"` + etag + `","version-id":"` + version + `","sequencer":"00617F08299329D189"},` + tail + `,"reason":"PutObject"}`,
		},
		// A bucket never versioned: no version-id (third-party-recorded).
		"PutObject, unversioned": {
			ev:         busDocumented("", notify.Created{Action: notify.CreatedPut, Size: 5, ETag: etag, Sequencer: sequencer}),
			detailType: "Object Created",
			detail:     head + `"size":5,"etag":"` + etag + `","sequencer":"00617F08299329D189"},` + tail + `,"reason":"PutObject"}`,
		},
		"POST Object": {
			ev:         busDocumented("", notify.Created{Action: notify.CreatedPost, Size: 5, ETag: etag, Sequencer: sequencer}),
			detailType: "Object Created",
			detail:     head + `"size":5,"etag":"` + etag + `","sequencer":"00617F08299329D189"},` + tail + `,"reason":"POST Object"}`,
		},
		// The object block of a copy carries has-object-annotation; after
		// the sequencer is inferred from the notification record.
		"CopyObject": {
			ev:         busDocumented("", notify.Created{Action: notify.CreatedCopy, Size: 5, ETag: etag, Sequencer: sequencer}),
			detailType: "Object Created",
			detail:     head + `"size":5,"etag":"` + etag + `","sequencer":"00617F08299329D189","has-object-annotation":false},` + tail + `,"reason":"CopyObject"}`,
		},
		// "Object created (CompleteMultipartUpload)"
		"CompleteMultipartUpload": {
			ev: busDocumented(version, notify.Created{
				Action: notify.CreatedCompleteMultipartUpload, Size: 47185920, ETag: "3858f62230ac3c915f300c664312c11f-9", Sequencer: sequencer,
				UploadID: "VXBsb2FkIElEIGZvciA2aWWpbmcncyBteS1tb3ZpZS5tMnRzIHVwbG9hZA",
			}),
			detailType: "Object Created",
			detail: head + `"size":47185920,"etag":"3858f62230ac3c915f300c664312c11f-9","version-id":"` + version + `","sequencer":"00617F08299329D189"},` +
				`"multipart-upload-event-data":{"upload-id":"VXBsb2FkIElEIGZvciA2aWWpbmcncyBteS1tb3ZpZS5tMnRzIHVwbG9hZA"},` + tail + `,"reason":"CompleteMultipartUpload"}`,
		},
		// "Object deleted (using DeleteObject)"
		"DeleteObject, delete marker": {
			ev:         busDocumented(version, notify.Removed{Action: notify.RemovedDeleteMarkerCreated, Sequencer: sequencer}),
			detailType: "Object Deleted",
			detail: head + `"etag":"d41d8cd98f00b204e9800998ecf8427e","version-id":"` + version + `","sequencer":"00617F08299329D189"},` + tail +
				`,"reason":"DeleteObject","deletion-type":"Delete Marker Created"}`,
		},
		// An unversioned object: key and sequencer only
		// (third-party-recorded).
		"DeleteObject, unversioned": {
			ev:         busDocumented("", notify.Removed{Action: notify.RemovedDelete, Sequencer: sequencer}),
			detailType: "Object Deleted",
			detail:     head + `"sequencer":"00617F08299329D189"},` + tail + `,"reason":"DeleteObject","deletion-type":"Permanently Deleted"}`,
		},
		"DeleteObject, a version": {
			ev:         busDocumented(version, notify.Removed{Action: notify.RemovedDelete, Sequencer: sequencer}),
			detailType: "Object Deleted",
			detail:     head + `"version-id":"` + version + `","sequencer":"00617F08299329D189"},` + tail + `,"reason":"DeleteObject","deletion-type":"Permanently Deleted"}`,
		},
		"PutObjectTagging": {
			ev:         busDocumented(version, notify.Tagged{Action: notify.TaggingPut, ETag: etag}),
			detailType: "Object Tags Added",
			detail:     head + `"etag":"` + etag + `","version-id":"` + version + `"},` + tail + `}`,
		},
		"DeleteObjectTagging": {
			ev:         busDocumented("", notify.Tagged{Action: notify.TaggingDelete, ETag: etag}),
			detailType: "Object Tags Deleted",
			detail:     head + `"etag":"` + etag + `"},` + tail + `}`,
		},
		// "Object retention updated", without the event-hold members,
		// which belong to event-hold operations.
		"PutObjectRetention": {
			ev: busDocumented("abc123", notify.Retained{
				Action: notify.RetentionPut, ETag: "d41d8cd98f00b204e9800998ecf8427e", Sequencer: 0x55AED6DCD90281E5,
				Mode: s3api.ObjectLockRetentionModeCompliance, RetainUntil: time.Date(2026, time.July, 6, 14, 30, 0, 0, time.UTC),
			}),
			detailType: "Object Retention Updated",
			detail: head + `"etag":"d41d8cd98f00b204e9800998ecf8427e","version-id":"abc123","sequencer":"0055AED6DCD90281E5"},` + tail +
				`,"object-retention-event-data":{"mode":"COMPLIANCE","retain-until-date":"2026-07-06T14:30:00Z"}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := notify.EventBridge(tc.ev)
			if err != nil {
				t.Fatal(err)
			}
			if got.DetailType != tc.detailType {
				t.Errorf("detail-type = %q, want %q", got.DetailType, tc.detailType)
			}
			if string(got.Detail) != tc.detail {
				t.Errorf("detail =\n%s\nwant\n%s", got.Detail, tc.detail)
			}
		})
	}
}

// The key is the key as stored, not form-encoded as the notification
// record's is; an anonymous request has no requester, and the member is
// left out; a retain-until date with a fraction of a second keeps its
// milliseconds (s3.md 13.3, all three inferred).
func TestEventBridgeDetailInferredForms(t *testing.T) {
	ev := busDocumented("", notify.Retained{
		Action: notify.RetentionPut, ETag: "e", Sequencer: 1,
		Mode: s3api.ObjectLockRetentionModeGovernance, RetainUntil: time.Date(2026, time.July, 6, 14, 30, 0, 250_000_000, time.UTC),
	})
	ev.Key, ev.Request.Requester = "a b/ü+<1>&.txt", ""
	got, err := notify.EventBridge(ev)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"version":"0","event-version":"1.3","bucket":{"name":"amzn-s3-demo-bucket1"},"object":{"key":"a b/ü+<1>&.txt","etag":"e","sequencer":"000000000000000001"},` +
		`"request-id":"N4N7GDK58NMKJ12R","source-ip-address":"192.0.2.1","object-retention-event-data":{"mode":"GOVERNANCE","retain-until-date":"2026-07-06T14:30:00.250Z"}}`
	if string(got.Detail) != want {
		t.Errorf("detail =\n%s\nwant\n%s", got.Detail, want)
	}
}

// A change that names no event S3 reports sends nothing to EventBridge
// either: it is the *ChangeError Record answers with.
func TestEventBridgeRefusesAnUnknownChange(t *testing.T) {
	for name, change := range map[string]notify.Change{
		"no change":      nil,
		"unknown action": notify.Created{Action: notify.CreatedAction(99)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := notify.EventBridge(busDocumented("", change))
			if _, ok := errors.AsType[*notify.ChangeError](err); !ok {
				t.Fatalf("EventBridge = %v, want a *notify.ChangeError", err)
			}
		})
	}
}

// Every detail is one JSON object, which PutServiceEventInternal requires,
// whatever the key holds, and carries the key unchanged.
func TestEventBridgeDetailIsAnObjectForAnyKey(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		key := rapid.String().Draw(t, "key")
		ev := busDocumented("", notify.Created{Action: notify.CreatedPut, ETag: "e", Sequencer: 1})
		ev.Key = key
		got, err := notify.EventBridge(ev)
		if err != nil {
			t.Fatal(err)
		}
		var detail struct {
			Object struct {
				Key string `json:"key"`
			} `json:"object"`
		}
		if err := json.Unmarshal(got.Detail, &detail); err != nil {
			t.Fatalf("detail %s: %v", got.Detail, err)
		}
		if want := string([]rune(key)); detail.Object.Key != want {
			t.Fatalf("object.key = %q, want %q", detail.Object.Key, want)
		}
	})
}
