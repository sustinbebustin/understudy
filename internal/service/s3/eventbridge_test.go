package s3_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/blob"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/s3"
)

// busEvent is one PutServiceEventInternal call the EventBridge stub took.
type busEvent struct {
	in        eventbridgeapi.PutServiceEventInternalInput
	principal identity.Principal
	scope     aws.Scope
	origin    ref.Origin
	// at is the instant the event was admitted at, its envelope's time.
	at clock.Instant
}

// bus is EventBridge as S3 reaches it: a stub of PutServiceEventInternal
// that records its calls.
type bus struct {
	mu  sync.Mutex
	got []busEvent
}

// take returns the events put since the last take.
func (b *bus) take() []busEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.got
	b.got = nil
	return out
}

// runBus runs fn against an S3 service whose kernel has an EventBridge
// stub, a blob store and a sink for the deliveries to SQS, SNS and Lambda.
func runBus(t *testing.T, fn func(h *harness, b *bus, sink *recordingSink)) {
	t.Helper()
	b, sink := &bus{}, &recordingSink{}
	kerneltest.Run(t, func(k *kerneltest.K) {
		k.Stub(eventbridgeapi.OpPutServiceEventInternal, func(_ context.Context, c *kernel.Call, in *eventbridgeapi.PutServiceEventInternalInput) (*eventbridgeapi.PutServiceEventInternalOutput, *awserr.Error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.got = append(b.got, busEvent{in: *in, principal: c.Principal(), scope: c.Scope(), origin: c.Origin(), at: c.Admitted()})
			return &eventbridgeapi.PutServiceEventInternalOutput{}, nil
		})
		blobs, err := blob.NewMemory(k.TempDir(), 0)
		if err != nil {
			k.Fatal(err)
		}
		defer func() {
			if err := blobs.Close(); err != nil {
				k.Error(err)
			}
		}()
		logs := &bytes.Buffer{}
		d := k.Deps(s3api.Service())
		d.Blob, d.Log = blobs, slog.New(slog.NewTextHandler(logs, nil))
		fn(&harness{K: k, svc: s3.New(d, s3.Options{}), logs: logs}, b, sink)
	}, kerneltest.Services(s3api.Service(), eventbridgeapi.Service()), kerneltest.Deliver(sink))
}

// enableEventBridge puts, as w, a notification configuration on the
// bucket "uploads" that enables EventBridge, beside cfg's destinations.
func (h *harness) enableEventBridge(w who, cfg s3api.NotificationConfiguration) {
	h.Helper()
	cfg.EventBridgeConfiguration = &s3api.EventBridgeConfiguration{}
	ok(h, w, s3api.OpPutBucketNotificationConfiguration, &s3api.PutBucketNotificationConfigurationInput{
		Bucket: "uploads", NotificationConfiguration: cfg, SkipDestinationValidation: new(true),
	})
}

// sent runs op with in for w and returns its output and the request id it
// answered with.
func sent[In, Out any](h *harness, w who, op kernel.Op[In, Out], in *In) (out *Out, requestID string) {
	h.Helper()
	c := h.call(op.Descriptor(), w)
	out, err := kerneltest.Dispatch[In, Out](h.Context(), h.K, c, in)
	if err != nil {
		h.Fatalf("%s: unexpected error %s: %s", op.Descriptor().ID, err.ID.Shape, err.Message)
	}
	return out, string(c.ID())
}

var busSequencer = regexp.MustCompile(`"sequencer":"([0-9A-F]{18})"`)

// one returns the single event the bus took since the last take, after
// checking how S3 put it: as s3.amazonaws.com through the S3Notification
// mechanism, in the default account and us-east-1, from source aws.s3 with
// the ARN of the bucket "uploads" as its one resource (s3.md 13.3).
func (b *bus) one(h *harness) busEvent {
	h.Helper()
	got := b.take()
	if len(got) != 1 {
		h.Fatalf("the change put %d events on the bus, want 1", len(got))
	}
	e := got[0]
	if e.principal != (identity.ServicePrincipal{Name: "s3.amazonaws.com"}) || e.origin != (ref.Internal{Via: ref.S3Notification}) {
		h.Errorf("event put as %#v from %#v, want s3.amazonaws.com through s3-notification", e.principal, e.origin)
	}
	if want := (aws.Scope{Partition: aws.PartitionAWS(), Account: aws.DefaultAccount(), Region: aws.DefaultRegion()}); e.scope != want {
		h.Errorf("event put in %v, want %v", e.scope, want)
	}
	if e.in.Source != "aws.s3" || !slices.Equal(e.in.Resources, []string{"arn:aws:s3:::uploads"}) {
		h.Errorf("source, resources = %q, %v; want aws.s3 and the bucket's ARN", e.in.Source, e.in.Resources)
	}
	return e
}

// wantEvent checks e's detail-type and detail. In want, <request> stands
// for the request id of the call that made the change and <sequencer> for
// the event's sequencer, which is returned.
func wantEvent(h *harness, e busEvent, requestID, detailType, want string) string {
	h.Helper()
	if e.in.DetailType != detailType {
		h.Errorf("detail-type = %q, want %q", e.in.DetailType, detailType)
	}
	sequencer := ""
	if m := busSequencer.FindStringSubmatch(*e.in.Detail); m != nil {
		sequencer = m[1]
	}
	want = strings.NewReplacer("<request>", requestID, "<sequencer>", sequencer).Replace(want)
	if *e.in.Detail != want {
		h.Errorf("%s detail =\n%s\nwant\n%s", detailType, *e.in.Detail, want)
	}
	return sequencer
}

// The detail every event of bucket "uploads" opens with and, after its
// object, goes on with, for a call of the default account's root.
const (
	busHead = `{"version":"0","event-version":"1.3","bucket":{"name":"uploads"},"object":`
	busTail = `,"request-id":"<request>","requester":"000000000000","source-ip-address":"127.0.0.1"`
	abcETag = "900150983cd24fb0d6963f7d28e17f72"
)

// On a bucket with EventBridge enabled every object change puts one event
// on the default bus (s3.md 13.3): Object Created with the reason naming
// the API, Object Tags Added and Deleted, and Object Deleted, each
// carrying the request id the call answered with and the key as stored.
// The bucket was never versioned, so no event has a version-id, and the
// sequencers increase across the changes.
func TestEventBridgeBucketSendsEveryObjectChange(t *testing.T) {
	runBus(t, func(h *harness, b *bus, sink *recordingSink) {
		h.createBucket("uploads")
		h.put("uploads", "before", "abc")
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})
		if got := b.take(); len(got) != 0 {
			h.Fatalf("a put before EventBridge was enabled, and enabling it, put %d events on the bus", len(got))
		}
		sequencers := make([]string, 0, 4)

		_, id := sent(h, who{}, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: "in/a b@c.txt", Body: bytesBody("abc")})
		sequencers = append(sequencers, wantEvent(h, b.one(h), id, "Object Created",
			busHead+`{"key":"in/a b@c.txt","size":3,"etag":"`+abcETag+`","sequencer":"<sequencer>"}`+busTail+`,"reason":"PutObject"}`))

		_, id = sent(h, who{}, s3api.OpCopyObject, &s3api.CopyObjectInput{Bucket: "uploads", Key: "copy", CopySource: "uploads/before"})
		sequencers = append(sequencers, wantEvent(h, b.one(h), id, "Object Created",
			busHead+`{"key":"copy","size":3,"etag":"`+abcETag+`","sequencer":"<sequencer>","has-object-annotation":false}`+busTail+`,"reason":"CopyObject"}`))

		upload := h.startUpload("uploads", "big", s3api.CreateMultipartUploadInput{})
		part := h.sendPart("uploads", "big", upload, 1, []byte("abc"), s3api.UploadPartInput{})
		if got := b.take(); len(got) != 0 {
			h.Fatalf("CreateMultipartUpload and UploadPart put %d events on the bus; understudy sends none for them", len(got))
		}
		done, id := sent(h, who{}, s3api.OpCompleteMultipartUpload, &s3api.CompleteMultipartUploadInput{
			Bucket: "uploads", Key: "big", UploadId: upload, MultipartUpload: &s3api.CompletedMultipartUpload{Parts: []s3api.CompletedPart{listed(1, part)}},
		})
		sequencers = append(sequencers, wantEvent(h, b.one(h), id, "Object Created",
			busHead+`{"key":"big","size":3,"etag":"`+strings.Trim(*done.ETag, `"`)+`","sequencer":"<sequencer>"},"multipart-upload-event-data":{"upload-id":"`+upload+`"}`+busTail+`,"reason":"CompleteMultipartUpload"}`))

		_, id = sent(h, who{}, s3api.OpPutObjectTagging, &s3api.PutObjectTaggingInput{Bucket: "uploads", Key: "copy", Tagging: s3api.Tagging{TagSet: []s3api.Tag{{Key: "k", Value: "v"}}}})
		wantEvent(h, b.one(h), id, "Object Tags Added", busHead+`{"key":"copy","etag":"`+abcETag+`"}`+busTail+`}`)

		_, id = sent(h, who{}, s3api.OpDeleteObjectTagging, &s3api.DeleteObjectTaggingInput{Bucket: "uploads", Key: "copy"})
		wantEvent(h, b.one(h), id, "Object Tags Deleted", busHead+`{"key":"copy","etag":"`+abcETag+`"}`+busTail+`}`)

		_, id = sent(h, who{}, s3api.OpDeleteObject, &s3api.DeleteObjectInput{Bucket: "uploads", Key: "copy"})
		sequencers = append(sequencers, wantEvent(h, b.one(h), id, "Object Deleted",
			busHead+`{"key":"copy","sequencer":"<sequencer>"}`+busTail+`,"reason":"DeleteObject","deletion-type":"Permanently Deleted"}`))

		if !slices.IsSorted(sequencers) || len(slices.Compact(slices.Clone(sequencers))) != len(sequencers) || slices.Contains(sequencers, "") {
			h.Errorf("sequencers = %v, want 18 hex digits each, strictly increasing", sequencers)
		}
		if got := sink.take(); len(got) != 0 {
			h.Errorf("a bucket with no destination raised %d deliveries", len(got))
		}
	})
}

// DeleteObjects puts one Object Deleted event per key it deletes, in the
// request's order, all under the one request id (s3.md 13.3; one event
// per key as for the notification record, s3.md 13.2).
func TestEventBridgeDeleteObjectsSendsOneEventPerKey(t *testing.T) {
	runBus(t, func(h *harness, b *bus, _ *recordingSink) {
		h.createBucket("uploads")
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})
		h.put("uploads", "a", "abc")
		h.put("uploads", "b", "abc")
		b.take()
		_, id := sent(h, who{}, s3api.OpDeleteObjects, &s3api.DeleteObjectsInput{Bucket: "uploads", Delete: s3api.Delete{Objects: []s3api.ObjectIdentifier{{Key: "b"}, {Key: "a"}}}})
		got := b.take()
		if len(got) != 2 {
			h.Fatalf("DeleteObjects of two keys put %d events on the bus, want 2", len(got))
		}
		for i, key := range []string{"b", "a"} {
			wantEvent(h, got[i], id, "Object Deleted", busHead+`{"key":"`+key+`","sequencer":"<sequencer>"}`+busTail+`,"reason":"DeleteObject","deletion-type":"Permanently Deleted"}`)
		}
	})
}

// On a versioned bucket an event carries the version-id: a simple delete
// is "Delete Marker Created" with the marker's version id and the empty
// object's etag, and deleting a version is "Permanently Deleted" with
// that version's id (s3.md 13.3).
func TestEventBridgeVersionedBucketEvents(t *testing.T) {
	runBus(t, func(h *harness, b *bus, _ *recordingSink) {
		h.createBucket("uploads")
		h.enableVersioning("uploads")
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})

		put, id := sent(h, who{}, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: "k", Body: bytesBody("abc")})
		wantEvent(h, b.one(h), id, "Object Created",
			busHead+`{"key":"k","size":3,"etag":"`+abcETag+`","version-id":"`+*put.VersionId+`","sequencer":"<sequencer>"}`+busTail+`,"reason":"PutObject"}`)

		marker, id := sent(h, who{}, s3api.OpDeleteObject, &s3api.DeleteObjectInput{Bucket: "uploads", Key: "k"})
		wantEvent(h, b.one(h), id, "Object Deleted",
			busHead+`{"key":"k","etag":"d41d8cd98f00b204e9800998ecf8427e","version-id":"`+*marker.VersionId+`","sequencer":"<sequencer>"}`+busTail+`,"reason":"DeleteObject","deletion-type":"Delete Marker Created"}`)

		_, id = sent(h, who{}, s3api.OpDeleteObject, &s3api.DeleteObjectInput{Bucket: "uploads", Key: "k", VersionId: put.VersionId})
		wantEvent(h, b.one(h), id, "Object Deleted",
			busHead+`{"key":"k","version-id":"`+*put.VersionId+`","sequencer":"<sequencer>"}`+busTail+`,"reason":"DeleteObject","deletion-type":"Permanently Deleted"}`)
	})
}

// On a bucket whose versioning is suspended a put writes the null version
// and a delete leaves a null delete marker; their events carry no
// version-id, as on a bucket never versioned (inferred,
// s3.eventbridge.null-version: s3.md 13.3 has a source only for the bucket
// never versioned).
func TestEventBridgeSuspendedBucketEventsCarryNoVersionID(t *testing.T) {
	runBus(t, func(h *harness, b *bus, _ *recordingSink) {
		h.createBucket("uploads")
		h.enableVersioning("uploads")
		ok(h, who{}, s3api.OpPutBucketVersioning, &s3api.PutBucketVersioningInput{
			Bucket: "uploads", VersioningConfiguration: s3api.VersioningConfiguration{Status: new(s3api.BucketVersioningStatusSuspended)},
		})
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})

		_, id := sent(h, who{}, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: "k", Body: bytesBody("abc")})
		wantEvent(h, b.one(h), id, "Object Created",
			busHead+`{"key":"k","size":3,"etag":"`+abcETag+`","sequencer":"<sequencer>"}`+busTail+`,"reason":"PutObject"}`)

		_, id = sent(h, who{}, s3api.OpDeleteObject, &s3api.DeleteObjectInput{Bucket: "uploads", Key: "k"})
		wantEvent(h, b.one(h), id, "Object Deleted",
			busHead+`{"key":"k","etag":"d41d8cd98f00b204e9800998ecf8427e","sequencer":"<sequencer>"}`+busTail+`,"reason":"DeleteObject","deletion-type":"Delete Marker Created"}`)

		_, id = sent(h, who{}, s3api.OpDeleteObject, &s3api.DeleteObjectInput{Bucket: "uploads", Key: "k", VersionId: new("null")})
		wantEvent(h, b.one(h), id, "Object Deleted",
			busHead+`{"key":"k","sequencer":"<sequencer>"}`+busTail+`,"reason":"DeleteObject","deletion-type":"Permanently Deleted"}`)
	})
}

// slowBody is the body of an upload that takes a while to arrive: its
// first read moves the clock on by took.
type slowBody struct {
	io.Reader
	h    *harness
	took time.Duration
}

func (s *slowBody) Read(p []byte) (int, error) {
	if s.took > 0 {
		if _, err := s.h.Clock.Advance(s.took); err != nil {
			return 0, err
		}
		s.took = 0
	}
	return s.Reader.Read(p)
}

// The event's time is "The time the event occurred" (s3.md 13.3): the
// commit of the change, which is the object's LastModified and the
// notification record's eventTime, not the instant S3 received the
// request, which an upload that takes five seconds precedes by as much.
func TestEventBridgeEventIsTimedAtTheCommit(t *testing.T) {
	runBus(t, func(h *harness, b *bus, _ *recordingSink) {
		h.createBucket("uploads")
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})
		received := h.Clock.Now()
		sent(h, who{}, s3api.OpPutObject, &s3api.PutObjectInput{
			Bucket: "uploads", Key: "slow", Body: &body{r: &slowBody{Reader: strings.NewReader("abc"), h: h, took: 5 * time.Second}, n: 3},
		})
		e := b.one(h)
		head := ok(h, who{}, s3api.OpHeadObject, &s3api.HeadObjectInput{Bucket: "uploads", Key: "slow"})
		committed := received.Add(5 * time.Second)
		if !head.LastModified.Equal(committed.Wire().Truncate(time.Second)) {
			h.Fatalf("LastModified = %v, want the commit at %v", head.LastModified, committed)
		}
		if e.at != committed {
			h.Errorf("the event is admitted at %v, want the commit at %v; S3 received the request at %v", e.at, committed, received)
		}
	})
}

// Writes to one bucket at once lose no event: each call's event waits for
// its own call to leave its write, whichever call's drainer sends it
// (serviceevent). Without that wait, 1024 puts from 32 goroutines lose an
// event in some runs.
func TestEventBridgeConcurrentWritesLoseNoEvent(t *testing.T) {
	runBus(t, func(h *harness, b *bus, _ *recordingSink) {
		h.createBucket("uploads")
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})
		const writers, each = 32, 32
		var wg sync.WaitGroup
		for w := range writers {
			wg.Go(func() {
				for i := range each {
					if _, err := as(h, who{}, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: fmt.Sprintf("k%d-%d", w, i), Body: bytesBody("abc")}); err != nil {
						h.Errorf("PutObject: %s: %s", err.ID.Shape, err.Message)
					}
				}
			})
		}
		wg.Wait()
		got := b.take()
		if len(got) != writers*each {
			h.Errorf("%d puts put %d events on the bus; %d lost-event warnings:\n%.2000s", writers*each, len(got), strings.Count(h.logs.String(), "did not reach"), h.logs.String())
		}
		// Commit order: the sequencers increase along the bus.
		sequencers := make([]string, len(got))
		for i, e := range got {
			if m := busSequencer.FindStringSubmatch(*e.in.Detail); m != nil {
				sequencers[i] = m[1]
			}
		}
		if !slices.IsSorted(sequencers) {
			h.Errorf("the events are not on the bus in the order of their commits: sequencers %v", sequencers)
		}
	})
}

// A PutObjectRetention that places a retention puts Object Retention
// Updated with the version's retention after the change and a sequencer
// (s3.md 13.3, the documented example); the date keeps its milliseconds
// when it has any (inferred).
func TestEventBridgeRetentionUpdated(t *testing.T) {
	runBus(t, func(h *harness, b *bus, _ *recordingSink) {
		ok(h, who{}, s3api.OpCreateBucket, &s3api.CreateBucketInput{Bucket: "uploads", ObjectLockEnabledForBucket: new(true)})
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})
		version := h.mustPutLocked("uploads", "k", "abc", s3api.PutObjectInput{})
		b.take()
		until := h.Clock.Now().Wire().Add(24 * time.Hour).Truncate(time.Second)
		for _, tc := range []struct {
			until time.Time
			form  string
		}{
			{until, "2006-01-02T15:04:05Z"},
			{until.Add(time.Hour + 250*time.Millisecond), "2006-01-02T15:04:05.000Z"},
		} {
			_, id := sent(h, who{}, s3api.OpPutObjectRetention, &s3api.PutObjectRetentionInput{Bucket: "uploads", Key: "k", VersionId: version, Retention: &s3api.ObjectLockRetention{
				Mode: new(s3api.ObjectLockRetentionModeGovernance), RetainUntilDate: &tc.until,
			}})
			wantEvent(h, b.one(h), id, "Object Retention Updated",
				busHead+`{"key":"k","etag":"`+abcETag+`","version-id":"`+*version+`","sequencer":"<sequencer>"}`+busTail+
					`,"object-retention-event-data":{"mode":"GOVERNANCE","retain-until-date":"`+tc.until.UTC().Format(tc.form)+`"}}`)
		}
	})
}

// The event goes to the default bus of the bucket owner's account in the
// bucket's Region, whoever wrote the object and wherever from, and its
// requester is the caller's account (s3.md 13.3). No key filter applies
// to EventBridge, and a destination configured beside it still gets its
// own notification.
func TestEventBridgeEventGoesToTheBucketOwnersBus(t *testing.T) {
	runBus(t, func(h *harness, b *bus, sink *recordingSink) {
		home := signed("eu-west-1")
		ok(h, home, s3api.OpCreateBucket, &s3api.CreateBucketInput{
			Bucket: "uploads", CreateBucketConfiguration: &s3api.CreateBucketConfiguration{LocationConstraint: new(s3api.BucketLocationConstraint("eu-west-1"))},
		})
		h.enableEventBridge(home, s3api.NotificationConfiguration{QueueConfigurations: []s3api.QueueConfiguration{{
			Id: new("in"), QueueArn: "arn:aws:sqs:eu-west-1:000000000000:uploads", Events: []s3api.Event{s3api.EventS3Objectcreated},
			Filter: keyFilter(filterRule("prefix", "in/")),
		}}})
		sink.take()

		other := who{account: "111111111111", region: "eu-west-1"}
		_, id := sent(h, other, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: "out/a", Body: bytesBody("abc")})
		got := b.take()
		if len(got) != 1 {
			h.Fatalf("a put outside the queue's prefix put %d events on the bus, want 1: no filter applies to EventBridge", len(got))
		}
		region, rerr := aws.KnownRegions().Parse("eu-west-1")
		if rerr != nil {
			h.Fatal(rerr)
		}
		if want := (aws.Scope{Partition: aws.PartitionAWS(), Account: aws.DefaultAccount(), Region: region}); got[0].scope != want {
			h.Errorf("event put in %v, want the bucket owner's account and the bucket's Region %v", got[0].scope, want)
		}
		wantEvent(h, got[0], id, "Object Created",
			busHead+`{"key":"out/a","size":3,"etag":"`+abcETag+`","sequencer":"<sequencer>"},"request-id":"<request>","requester":"111111111111","source-ip-address":"127.0.0.1","reason":"PutObject"}`)
		if n := len(sink.take()); n != 0 {
			h.Errorf("a put outside the queue's prefix raised %d deliveries, want 0", n)
		}

		sent(h, home, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: "in/a", Body: bytesBody("abc")})
		if events, deliveries := len(b.take()), len(sink.take()); events != 1 || deliveries != 1 {
			h.Errorf("a put under the queue's prefix put %d events on the bus and raised %d deliveries, want 1 and 1", events, deliveries)
		}
	})
}

// Nothing is put on the bus for a bucket without an
// EventBridgeConfiguration, for one that has only destinations, for a
// request S3 refuses, or once the configuration is cleared (s3.md 13.3).
func TestEventBridgeSendsNothingUnlessEnabledAndCommitted(t *testing.T) {
	runBus(t, func(h *harness, b *bus, _ *recordingSink) {
		h.createBucket("uploads")
		h.put("uploads", "k", "abc")
		ok(h, who{}, s3api.OpPutBucketNotificationConfiguration, &s3api.PutBucketNotificationConfigurationInput{
			Bucket: "uploads", SkipDestinationValidation: new(true),
			NotificationConfiguration: s3api.NotificationConfiguration{QueueConfigurations: []s3api.QueueConfiguration{{QueueArn: notifyQueue, Events: created()}}},
		})
		h.put("uploads", "k", "abc")
		if got := b.take(); len(got) != 0 {
			h.Fatalf("a bucket without an EventBridgeConfiguration put %d events on the bus", len(got))
		}

		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})
		_, err := as(h, who{}, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: "k", Body: bytesBody("abc"), IfNoneMatch: new("*")})
		if err == nil || err.ID.Status != 412 {
			h.Fatalf("PutObject If-None-Match on an existing key = %v, want 412", err)
		}
		if got := b.take(); len(got) != 0 {
			h.Fatalf("a refused PutObject put %d events on the bus", len(got))
		}

		ok(h, who{}, s3api.OpPutBucketNotificationConfiguration, &s3api.PutBucketNotificationConfigurationInput{Bucket: "uploads"})
		h.put("uploads", "k", "abc")
		if got := b.take(); len(got) != 0 {
			h.Fatalf("a bucket whose configuration was cleared put %d events on the bus", len(got))
		}
	})
}

// On a kernel without EventBridge the object change stands and its event
// is lost with a warning that says so, which object and request it was for
// and why (serviceevent: one attempt, not retried).
func TestEventBridgeLostEventIsLoggedAndTheChangeStands(t *testing.T) {
	runObjects(t, func(h *harness) {
		h.createBucket("uploads")
		h.enableEventBridge(who{}, s3api.NotificationConfiguration{})
		_, id := sent(h, who{}, s3api.OpPutObject, &s3api.PutObjectInput{Bucket: "uploads", Key: "in/k", Body: bytesBody("abc")})
		if got, _ := h.read(&s3api.GetObjectInput{Bucket: "uploads", Key: "in/k"}); got != "abc" {
			h.Fatalf("the object reads %q, want abc", got)
		}
		logged := h.logs.String()
		for _, want := range []string{
			"level=WARN", "did not reach the default event bus", "bucket=arn:aws:s3:::uploads", `detail_type="Object Created"`, "PutServiceEventInternal",
			`\"key\":\"in/k\"`, `\"request-id\":\"` + id + `\"`,
		} {
			if !strings.Contains(logged, want) {
				h.Errorf("log lacks %q:\n%s", want, logged)
			}
		}
	})
}

// The service lists, last, a switch for each choice in the EventBridge
// event that no recording of the project's covers, each pointing at
// s3.md 13.3 and the recording-queue item S3-05 that would settle it: the
// documented examples are aws-doc, the rest inferred.
func TestEventBridgeSwitches(t *testing.T) {
	want := []struct {
		name, value string
		label       evidence.Label
	}{
		{"s3.eventbridge.detail", "documented-examples", evidence.AWSDoc},
		{"s3.eventbridge.tagging-detail", "etag-without-size-sequencer-reason", evidence.Inferred},
		{"s3.eventbridge.key", "as-stored", evidence.Inferred},
		{"s3.eventbridge.sequencer", "notification-record-form", evidence.Inferred},
		{"s3.eventbridge.copy-annotation", "false-after-sequencer", evidence.Inferred},
		{"s3.eventbridge.retain-until-fraction", "milliseconds-when-present", evidence.Inferred},
		{"s3.eventbridge.anonymous-requester", "absent", evidence.Inferred},
		{"s3.eventbridge.null-version", "no-version-id", evidence.Inferred},
	}
	run(t, s3.Options{}, func(h *harness) {
		entries := h.svc.Switches()
		if len(entries) < len(want) {
			h.Fatalf("Switches lists %d switches, want at least EventBridge's %d", len(entries), len(want))
		}
		for i, e := range entries[len(entries)-len(want):] {
			w := want[i]
			if e.Name != w.name || e.Value != w.value || e.Label != w.label {
				h.Errorf("switch %d = %s %q %s, want %s %q %s", i, e.Name, e.Value, e.Label, w.name, w.value, w.label)
			}
			if e.Ref != "docs/research/s3.md#133-eventbridge" || e.Record != "S3-05" || !slices.Equal(e.Ops, []string{"s3.PutBucketNotificationConfiguration"}) {
				h.Errorf("switch %s = ref %s record %q ops %v; want s3.md 13.3, S3-05 and PutBucketNotificationConfiguration", e.Name, e.Ref, e.Record, e.Ops)
			}
			if e.Settles != (fidelity.NoScenario{Reason: "unrecorded: S3-05 waits in the recording queue (s3.md 15)"}) {
				h.Errorf("switch %s settles %#v, want no scenario until S3-05 is recorded", e.Name, e.Settles)
			}
		}
	})
}
