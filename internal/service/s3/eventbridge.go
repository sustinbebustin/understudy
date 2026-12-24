package s3

import (
	"context"
	"log/slog"
	"strings"

	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/service/s3/notify"
	"github.com/sustinbebustin/understudy/internal/serviceevent"
)

// busEvent is the event S3 puts on EventBridge for change: on the default
// bus of the bucket owner's account in the bucket's Region, as
// s3.amazonaws.com, with the bucket's ARN as its one resource (s3.md 13.3,
// aws-doc). No key filter applies to it, and no policy is asked: "Amazon
// S3 does not require any additional permissions to deliver events to
// Amazon EventBridge". It goes through PutServiceEventInternal, not the
// outbox: one attempt after the commit, not retried (internal/serviceevent,
// ADR 0015). AWS starts sending about five minutes after EventBridge is
// enabled; understudy sends from the next change.
func busEvent(b *Bucket, change notify.Event) (serviceevent.Event, error) {
	e, err := notify.EventBridge(change)
	if err != nil {
		return serviceevent.Event{}, err
	}
	return serviceevent.Event{
		Scope: b.Home.scope(), Principal: s3Principal, Via: ref.S3Notification,
		Source: notify.EventSource, DetailType: e.DetailType, Detail: string(e.Detail),
		Resources: []string{change.Bucket.ARN.String()},
	}, nil
}

// requester is an EventBridge event's requester: "AWS account ID or AWS
// service principal of requester" (s3.md 13.3, aws-doc). An anonymous
// caller has neither, and its event carries none
// (s3.eventbridge.anonymous-requester).
func requester(p identity.Principal) string {
	if account, ok := identity.AccountOf(p); ok {
		return account.String()
	}
	if service, ok := p.(identity.ServicePrincipal); ok {
		return service.Name
	}
	return ""
}

// lostEvent warns of an object event that did not reach the default bus,
// for a kernel without EventBridge or a failed send; it is not retried.
// The event's detail names the object, its version and the request that
// changed it.
func (s *Service) lostEvent(ctx context.Context, e *serviceevent.Event, why string) {
	s.log.LogAttrs(ctx, slog.LevelWarn, "an S3 object event did not reach the default event bus and is not sent again; the object change it reports stands, and so do its notifications to SQS, SNS and Lambda",
		slog.String("bucket", strings.Join(e.Resources, ",")), slog.String("detail_type", e.DetailType), slog.String("detail", e.Detail), slog.String("error", why))
}

// eventBridgeSwitches are the choices in the events S3 puts on EventBridge
// (notify.EventBridge), none of which a recording of the project's covers:
// S3-05 in the recording queue would settle them (s3.md 13.3, 15.5).
func eventBridgeSwitches() []fidelity.Entry {
	sw := func(name, value string, label evidence.Label) fidelity.Entry {
		return fidelity.Switch[string]{
			Name:    name,
			Value:   value,
			Label:   label,
			Ref:     "docs/research/s3.md#133-eventbridge",
			Record:  "S3-05",
			Ops:     []string{"s3.PutBucketNotificationConfiguration"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: S3-05 waits in the recording queue (s3.md 15)"},
		}.Entry()
	}
	return []fidelity.Entry{
		// The members and their order for Object Created, Object Deleted
		// and Object Retention Updated, and event-version 1.3, are the
		// documentation's examples.
		sw("s3.eventbridge.detail", "documented-examples", evidence.AWSDoc),
		// Object Tags Added and Deleted have no documented example.
		sw("s3.eventbridge.tagging-detail", "etag-without-size-sequencer-reason", evidence.Inferred),
		sw("s3.eventbridge.key", "as-stored", evidence.Inferred),
		sw("s3.eventbridge.sequencer", "notification-record-form", evidence.Inferred),
		sw("s3.eventbridge.copy-annotation", "false-after-sequencer", evidence.Inferred),
		sw("s3.eventbridge.retain-until-fraction", "milliseconds-when-present", evidence.Inferred),
		sw("s3.eventbridge.anonymous-requester", "absent", evidence.Inferred),
		// The null version of a bucket whose versioning is suspended, and
		// its null delete marker: the source covers only the bucket never
		// versioned.
		sw("s3.eventbridge.null-version", "no-version-id", evidence.Inferred),
	}
}
