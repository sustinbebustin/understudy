package gosdk_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// s3BusDetail is the detail of an event S3 puts on EventBridge, as far as
// AWS's event message structure page documents it (docs/research/s3.md
// 13.3).
type s3BusDetail struct {
	Version string `json:"version"`
	Bucket  struct {
		Name string `json:"name"`
	} `json:"bucket"`
	Object struct {
		Key       string `json:"key"`
		Size      *int64 `json:"size"`
		ETag      string `json:"etag"`
		Sequencer string `json:"sequencer"`
	} `json:"object"`
	RequestID    string `json:"request-id"`
	Requester    string `json:"requester"`
	Reason       string `json:"reason"`
	DeletionType string `json:"deletion-type"`
}

// TestS3EventBridge: a bucket whose notification configuration has an
// EventBridgeConfiguration sends its object events to the default bus,
// where a rule on source aws.s3 routes them (docs/research/s3.md 13.3).
// It asserts the members AWS documents, not the forms understudy infers.
// AWS starts sending about five minutes after the configuration is
// stored, so against AWS the first wait would have to be that long.
func TestS3EventBridge(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client := s3Client()
	bucket := createBucket(t, client)
	queueURL := createQueue(t, name(t, "s3-bus"), nil)
	ruleName := name(t, "s3-objects")
	ruleArn := putRule(t, &eventbridge.PutRuleInput{
		Name:         aws.String(ruleName),
		EventPattern: aws.String(`{"source":["aws.s3"],"detail":{"bucket":{"name":["` + bucket + `"]}}}`),
	})
	// EventBridge delivers as events.amazonaws.com with aws:SourceArn the
	// rule's ARN (iam-enforcement-surfaces.md 8.1, 8.4); S3 itself needs no
	// permission to reach the bus.
	allowQueueDelivery(t, queueURL, "events.amazonaws.com", ruleArn)
	putTargets(t, ruleName, ebtypes.Target{Id: aws.String("q"), Arn: aws.String(queueArn(t, queueURL))})

	putObject(t, client, bucket, "before", "x")
	_, err := client.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket:                    aws.String(bucket),
		NotificationConfiguration: &types.NotificationConfiguration{EventBridgeConfiguration: &types.EventBridgeConfiguration{}},
	})
	ok(t, err, "PutBucketNotificationConfiguration with an EventBridgeConfiguration")
	got, err := client.GetBucketNotificationConfiguration(ctx, &s3.GetBucketNotificationConfigurationInput{Bucket: aws.String(bucket)})
	ok(t, err, "GetBucketNotificationConfiguration")
	if got.EventBridgeConfiguration == nil {
		t.Errorf("GetBucketNotificationConfiguration has no EventBridgeConfiguration")
	}

	// The key encodes to itself: whether AWS sends a key as stored or
	// form-encoded is inferred, so it is not asserted here.
	const key = "in/report.txt"
	put := putObject(t, client, bucket, key, "hello")
	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	ok(t, err, "DeleteObject")

	msgs := receive(t, queueURL, 2, 20*time.Second)
	if len(msgs) != 2 {
		t.Fatalf("received %d events after a PutObject and a DeleteObject, want 2 (none for the object put before EventBridge was enabled)", len(msgs))
	}
	events := map[string]s3BusDetail{}
	for i := range msgs {
		var ev ebEvent
		ok(t, json.Unmarshal([]byte(aws.ToString(msgs[i].Body)), &ev), "decoding the event")
		if ev.Version != "0" || ev.Source != "aws.s3" || ev.Account != account(t) || ev.Region != region() ||
			len(ev.Resources) != 1 || ev.Resources[0] != "arn:aws:s3:::"+bucket {
			t.Errorf("event = %+v; want version 0 from aws.s3 in this account and Region, naming the bucket's ARN", ev)
		}
		var detail s3BusDetail
		ok(t, json.Unmarshal(ev.Detail, &detail), "decoding the "+ev.DetailType+" detail")
		if detail.Version != "0" || detail.Bucket.Name != bucket || detail.Object.Key != key ||
			detail.Object.Sequencer == "" || detail.RequestID == "" || detail.Requester != account(t) {
			t.Errorf("%s detail = %+v; want version 0, the bucket, the key, a sequencer, a request id and this account as requester", ev.DetailType, detail)
		}
		events[ev.DetailType] = detail
	}
	created, isCreated := events["Object Created"]
	if !isCreated || created.Reason != "PutObject" || created.Object.Size == nil || *created.Object.Size != 5 ||
		created.Object.ETag != strings.Trim(aws.ToString(put.ETag), `"`) {
		t.Errorf("Object Created detail = %+v (present %t); want reason PutObject, size 5 and the unquoted ETag", created, isCreated)
	}
	deleted, isDeleted := events["Object Deleted"]
	if !isDeleted || deleted.Reason != "DeleteObject" || deleted.DeletionType != "Permanently Deleted" || deleted.Object.Size != nil {
		t.Errorf("Object Deleted detail = %+v (present %t); want reason DeleteObject, deletion-type Permanently Deleted and no size", deleted, isDeleted)
	}
}
