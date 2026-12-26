// Package notify builds S3 event notifications and routes them to SQS, SNS and
// Lambda targets: it parses a bucket's notification configuration, selects
// the configurations an object change matches, and builds the record
// (eventVersion 2.6, URL-encoded key, unquoted eTag, sequencer) and the
// s3:TestEvent message as delivery requests under the S3Notification retry
// policy (s3.md 13, lambda-events.md 6). For a configuration that enables
// EventBridge it also builds the event S3 puts on the default bus, a
// detail-type and a detail (EventBridge; s3.md 13.3). The builders are
// pure; the s3 package stores the configuration, raises the deliveries
// and sends the EventBridge events.
//
// Decisions the research leaves open:
//
//   - object.key keeps letters, digits, "-_.*" and '/' and encodes a space
//     as '+' and every other byte as %XX: the recordings show a@b as a%40b
//     and a key with slashes unchanged, and the documentation shows a space
//     as '+'. '*' and '~' follow Java's form encoder (inferred).
//   - Prefix and suffix filters match the URL-encoded key, in EncodeKey's
//     form, not the raw key: notification-how-to-filtering.html requires a
//     space in a filter value written as '+' and other special characters
//     URL-encoded, and LocalStack's AWS-validated notifier matches
//     quote(key) (notifications.py L148, L229). The recording
//     test_notifications_with_filter uses keys that encode to themselves, so
//     it cannot tell the two apart.
//   - The sequencer is 18 uppercase hex digits, AWS's width: the change's
//     Unix nanoseconds, or one more than the last sequencer when that is not
//     later, so it strictly increases for a caller that keeps the last one.
//   - A configuration without an Id gets the base64 of a UUID-shaped SHA-256
//     of the bucket, its position and its destination, the shape of AWS's
//     generated ids, without drawing from the seeded id streams.
//   - An unknown event type is InvalidArgument "The event is not supported
//     for notifications" naming Event (inferred; no recording shows it), and
//     two prefix or two suffix rules are InvalidArgument "Cannot specify more
//     than one prefix rule in a filter." naming FilterRule.Name.
//   - Two rules that one change of one key would select both of (their event
//     types share a change, a wildcard covering its family; one prefix
//     starts the other and one suffix ends the other, an absent rule
//     counting as empty) are refused, as notification-how-to-filtering.html
//     documents. Two rules with the same prefix and suffix answer
//     InvalidArgument "Configurations overlap. Configurations on the same
//     bucket cannot share a common event type."; any other overlap
//     "Configuration is ambiguously defined. Cannot have overlapping suffixes
//     in two rules if the prefixes are overlapping for the same event
//     type.". R17 recorded both: the first with ArgumentName Event and the
//     two rules' event types as ArgumentValue ("s3:ObjectCreated:*,
//     s3:ObjectCreated:Put"), the second with ArgumentName FilterRule and no
//     value. Which pair is refused follows the change types in the model's
//     order, which R17's one shared-event refusal agrees with; the pair
//     order beyond it, and the event types in configuration order, are
//     inferred.
//   - A destination outside the bucket's region is InvalidArgument "The
//     notification destination service region is not valid for the bucket
//     location constraint", checked even when destination validation is
//     skipped (moto's wording and placement, inferred).
//   - A FIFO queue or topic (name ending .fifo) fails destination
//     validation as "The destination queue is a FIFO queue, which S3 event
//     notifications do not support" (topic: "...topic..."); the documentation
//     forbids them, the wording is inferred.
//   - userIdentity.principalId is "AWS:" and the caller's unique id: the
//     account id for root, the AIDA id for a user, and the AROA id, ':' and
//     the session name for a role session. The content-structure
//     documentation example shows a bare AIDA id and the Lambda with-s3
//     example shows "AWS:AIDA..."; the prefix follows the latter, and the
//     root and role-session shapes are inferred. sourceIPAddress is
//     127.0.0.1, the loopback address understudy listens on, since a call
//     carries no peer address (inferred).
//   - Every record is eventVersion 2.6: R17 recorded it for Put, Copy,
//     CompleteMultipartUpload and DeleteMarkerCreated, and the documentation
//     gives one version to every event type since 2.4, which covers the rest
//     (aws-doc). Tagging events carry the eTag without size or sequencer, as
//     recorded. A removal carries no size, and no eTag except a delete
//     marker's, which is the empty object's (recorded). Only a copy's record
//     carries hasObjectAnnotation, false, after the sequencer (recorded).
//   - Fan-out order is document order: topics, then queues, then functions.
//   - The EventBridge event of a change is built for Created, Removed,
//     Tagged and Retained changes, with the detail members in the order of
//     AWS's examples and event-version 1.3 (aws-doc, no recording). What
//     the examples do not show is inferred and listed on EventBridge: the
//     tagging details, the key as stored, the record's sequencer form, a
//     copy's has-object-annotation, a retain-until date's fraction and an
//     anonymous caller's missing requester. The envelope is EventBridge's.
package notify
