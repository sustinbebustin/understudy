package notify

import "time"

// EventSource is the source of every event S3 puts on EventBridge
// (s3.md 13.3).
const EventSource = "aws.s3"

// The detail-types of the changes this package reports (s3.md 13.3,
// aws-doc: the "Amazon EventBridge mapping" table).
const (
	detailTypeCreated          = "Object Created"
	detailTypeDeleted          = "Object Deleted"
	detailTypeTagsAdded        = "Object Tags Added"
	detailTypeTagsDeleted      = "Object Tags Deleted"
	detailTypeRetentionUpdated = "Object Retention Updated"
)

// busEventVersion is detail.event-version: the value of every example on
// the documentation page as fetched 2026-12-24 (s3.md 13.3, aws-doc). The
// third-party recording of 2025 predates the member.
const busEventVersion = "1.3"

// BusEvent is an object change as S3 puts it on EventBridge's default
// bus: the envelope's detail-type and its detail, a JSON object. The
// envelope's other members are EventBridge's to write.
type BusEvent struct {
	DetailType string
	Detail     []byte
}

// EventBridge returns the event S3 sends EventBridge for ev, with the
// detail's members in the order AWS's examples write them (s3.md 13.3).
// Unlike Record it carries the key as stored. A change that is nil or
// names no event S3 reports is a *ChangeError.
//
// What no documented example or recording shows is inferred: the tagging
// events carry the etag without size, sequencer or reason, as the recorded
// Object ACL Updated event does; a copy's has-object-annotation follows
// the sequencer, as in the record; the sequencer has the record's form;
// an anonymous caller's event has no requester; and a retain-until date
// keeps its milliseconds when it has any.
func EventBridge(ev Event) (BusEvent, error) {
	if err := checkChange(ev.Change); err != nil {
		return BusEvent{}, err
	}
	d := busDetail{
		Version:      "0",
		EventVersion: busEventVersion,
		Bucket:       busBucket{Name: ev.Bucket.Name},
		Object:       busObject{Key: ev.Key, VersionID: ev.VersionID},
		RequestID:    ev.Request.ID,
		Requester:    ev.Request.Requester,
		SourceIP:     ev.Request.SourceIP,
	}
	var detailType string
	switch c := ev.Change.(type) {
	case Created:
		detailType = detailTypeCreated
		d.Object.Size, d.Object.ETag, d.Object.Sequencer = &c.Size, c.ETag, c.Sequencer.String()
		d.Reason = c.Action.reason()
		switch c.Action {
		case CreatedCopy:
			d.Object.HasObjectAnnotation = new(false)
		case CreatedCompleteMultipartUpload:
			d.Multipart = &busMultipart{UploadID: c.UploadID}
		case CreatedPut, CreatedPost:
		}
	case Removed:
		detailType = detailTypeDeleted
		d.Object.Sequencer = c.Sequencer.String()
		d.Reason = "DeleteObject"
		d.DeletionType = "Permanently Deleted"
		if c.Action == RemovedDeleteMarkerCreated {
			d.Object.ETag = emptyETag
			d.DeletionType = "Delete Marker Created"
		}
	case Tagged:
		detailType = detailTypeTagsAdded
		if c.Action == TaggingDelete {
			detailType = detailTypeTagsDeleted
		}
		d.Object.ETag = c.ETag
	case Retained:
		detailType = detailTypeRetentionUpdated
		d.Object.ETag, d.Object.Sequencer = c.ETag, c.Sequencer.String()
		d.Retention = &busRetention{Mode: string(c.Mode), RetainUntilDate: busTime(c.RetainUntil)}
	}
	detail, err := encode(d)
	if err != nil {
		return BusEvent{}, err
	}
	return BusEvent{DetailType: detailType, Detail: detail}, nil
}

// reason is detail.reason of an Object Created event: "the S3 API used to
// create the object" (s3.md 13.3, aws-doc). checkChange has refused any
// other action.
func (a CreatedAction) reason() string {
	switch a {
	case CreatedPut:
		return "PutObject"
	case CreatedPost:
		return "POST Object"
	case CreatedCopy:
		return "CopyObject"
	case CreatedCompleteMultipartUpload:
		return "CompleteMultipartUpload"
	}
	return ""
}

// busTime is ISO 8601 UTC to the second, as the documented
// retain-until-date reads, with milliseconds when t has a fraction of a
// second (inferred).
func busTime(t time.Time) string {
	if t.Nanosecond() == 0 {
		return t.UTC().Format("2006-01-02T15:04:05Z")
	}
	return wireTime(t)
}

// busDetail is the detail of an event, its members in the order the
// documented examples write them.
type busDetail struct {
	Version      string        `json:"version"`
	EventVersion string        `json:"event-version"`
	Bucket       busBucket     `json:"bucket"`
	Object       busObject     `json:"object"`
	Multipart    *busMultipart `json:"multipart-upload-event-data,omitempty"`
	RequestID    string        `json:"request-id"`
	Requester    string        `json:"requester,omitempty"`
	SourceIP     string        `json:"source-ip-address"`
	Reason       string        `json:"reason,omitempty"`
	DeletionType string        `json:"deletion-type,omitempty"`
	Retention    *busRetention `json:"object-retention-event-data,omitempty"`
}

// busBucket leaves out aws-generated-tags, "Only present when AWS
// generated tags exist on the bucket": no AWS service tags a bucket here.
type busBucket struct {
	Name string `json:"name"`
}

type busObject struct {
	Key       string `json:"key"`
	Size      *int64 `json:"size,omitempty"`
	ETag      string `json:"etag,omitempty"`
	VersionID string `json:"version-id,omitempty"`
	Sequencer string `json:"sequencer,omitempty"`
	// HasObjectAnnotation is set on a copy's event only, false: object
	// annotations answer 501.
	HasObjectAnnotation *bool `json:"has-object-annotation,omitempty"`
}

type busMultipart struct {
	UploadID string `json:"upload-id"`
}

// busRetention holds the members every Object Retention Updated event
// carries; event-hold and event-hold-duration belong to event-hold
// operations, which answer 501.
type busRetention struct {
	Mode            string `json:"mode"`
	RetainUntilDate string `json:"retain-until-date"`
}
