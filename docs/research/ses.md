# Amazon SES (API v1 and v2): primary-source research

Scope: what the roadmap needs for SES "in a journal-only form for notification paths": the send operations of both SES APIs, the identity operations and verification states, the sandbox rules as they apply to each send, the mailbox simulator, quotas, stored templates, the scope of configuration sets, the Terraform resources that create sender identities, and how an emulator that never sends mail should complete verification and expose sent messages to tests. Sources, all retrieved 2026-10-25: the Smithy models at the `aws/api-models-aws` pin, the SES Developer Guide and the SES API References v1 and v2 (docs.aws.amazon.com, Markdown versions), LocalStack's AWS-validated SES snapshots, `hashicorp/terraform-provider-aws` v6.68.0, `aws-sdk-go-v2`, boto (v2) SDK source, the AWS SDK code examples, and third-party captures of real SES output where named. Amended 2026-11-03: the section 12 queue was recorded that day in us-east-2, from an account in the SES sandbox with no verified identity and no readable mailbox, so every case that sends from a verified address is n/a; the results are recorded in place, cited by case id (12.3 lists them).

## 1. Sources and evidence labels

| Label | Meaning |
|---|---|
| model | Smithy JSON AST at commit `1cfdfb4bb9ea858e65623e66d73af04bec353201`: [ses-2010-12-01.json][m1] (v1) and [sesv2-2019-09-27.json][m2] (v2). Shapes are cited as Smithy ids, such as `com.amazonaws.ses#SendEmailRequest`. Both models are vendored at this commit under `third_party/api-models-aws/models/ses/` and `.../sesv2/`. |
| aws-doc | AWS documentation on docs.aws.amazon.com or aws.amazon.com, linked per claim. |
| third-party-recorded | LocalStack snapshot entry recorded against real AWS, counted only when [test_ses.validation.json][lsv] gives the test a `last_validated_date` (localstack@8b9a79f, Apache-2.0). Of the 33 entries in [test_ses.snapshot.json][lss], 23 are validated; the 10 `SetIdentityHeadersInNotificationsEnabled` entries are not, and this note does not rely on them. Three validated tests carry no snapshot and only assert an error code (`test_special_tags_send_email` x2, `test_send_email_raises_message_rejected`). |
| provider | Terraform provider source or acceptance test at tag v6.68.0. The acceptance tests run against real AWS, so an asserted attribute value is evidence of what AWS returned, in Terraform's flattened form. |
| sdk-source | AWS SDK or AWS code-example source at a pinned commit. |
| capture | Real SES output captured by an unrelated project (email corpora, test fixtures copied from responses). Weaker than third-party-recorded: provenance is the project's, not stated as a recording. |
| inferred | Reasoned from the above. |
| aws-recorded | Recorded against AWS by this project on 2026-11-03 (section 12), distilled under `testdata/parity/ses/<case>/` with the account masked to `123456789012`, and cited as the case id, for example (SES-01, recorded 2026-11-03). |

UNVERIFIED marks behavior no source fixes; each names its recording case in section 12. LocalStack and moto implementation code are references only; neither is evidence of AWS behavior.

## 2. Which API: v1, v2 or both

### 2.1 Service identity from the models

| | v1 | v2 |
|---|---|---|
| Service shape | `com.amazonaws.ses#SimpleEmailService` | `com.amazonaws.sesv2#SimpleEmailService_v2` |
| Protocol | `aws.protocols#awsQuery`, Version `2010-12-01`, `smithy.api#xmlNamespace` `http://ses.amazonaws.com/doc/2010-12-01/` | `aws.protocols#restJson1` |
| `aws.auth#sigv4` name | `ses` ([m1 L6495][m1-sig]) | `ses` ([m2 L13539][m2-sig]) |
| `aws.api#service` | sdkId `SES`, endpointPrefix `email`, arnNamespace `ses`, cloudTrailEventSource `ses.amazonaws.com` | sdkId `SESv2`, endpointPrefix `email`, arnNamespace `ses`, cloudTrailEventSource `sesv2.amazonaws.com` |
| Operations | 71 | 116 |
| Regional endpoint | `https://email.{Region}.{dnsSuffix}` (FIPS `email-fips.`) | the same hosts |

Both APIs sign with the same name and resolve to the same host, so one emulator endpoint receives both; they differ in protocol and operation set (model). The v2 endpoint rules add one path the v1 rules lack: when an operation binds the `EndpointId` context parameter (only `SendEmail` and `SendBulkEmail` carry it), the resolved endpoint is `https://{EndpointId}.endpoints.email.{dnsSuffix}` with auth scheme `sigv4a`, signingName `ses`, signingRegionSet `["*"]` (model, `smithy.rules#endpointBdd` of `SimpleEmailService_v2`). The result list also holds a custom-`Endpoint` result carrying the same `sigv4a` scheme, beside the plain custom-`Endpoint` result, so a client that sets both `Endpoint` and `EndpointId` signs SigV4A (inferred from the result list; the BDD nodes were not decoded).

Neither model carries `aws.iam` traits. The service reference settles the prefix: both SDKs' operations are listed under prefix `ses` (`third_party/aws-service-reference/actions.json`, retrieved 2026-10-26; `SendEmail` lists sdk `ses` and `sesv2`). `SendEmail` and `SendRawEmail` have empty `authorized` rows there, so their primary actions `ses:SendEmail` and `ses:SendRawEmail` come from the same-name rule (`primaryFirst` in `internal/codegen/iam.go`; smithy-models.md 8).

### 2.2 What clients call

- AWS's own JavaScript v3 examples use the v1 client for sending and identities: `SendEmailCommand` from `@aws-sdk/client-ses` with `Source`, `Destination.ToAddresses`, `Message.Subject`/`Body.Text`/`Body.Html` and `Charset: "UTF-8"`, and separate examples for `VerifyEmailIdentity`, `VerifyDomainIdentity`, `ListIdentities`, `DeleteIdentity`, templates and `SendTemplatedEmail` (sdk-source, [ses_sendemail.js L17-L64][ex-js], [directory listing][ex-js-dir]). The attachment example notes that "nodemailer wraps the SES SDK and calls SendRawEmail" ([send-with-attachments.js L7-L14][ex-js-att]); what current nodemailer releases call was not checked. The Python examples ship both `ses` and `sesv2` directories ([python/example_code][ex-py]).
- The Developer Guide's raw-sending page is "Sending raw email using the Amazon SES API v2" and uses v2 `SendEmail` with `Content.Raw` ([send-email-raw][d-raw]). Message size is 10 MB on v1 and 40 MB on v2 or SMTP ([quotas][d-quotas]).
- Terraform's `aws_ses_*` resources use the v1 client and `aws_sesv2_*` resources the v2 client (provider, section 9).
- v2 `SendEmail` takes one of `Content.Simple`, `Content.Raw` or `Content.Template` (model, `com.amazonaws.sesv2#EmailContent`).

### 2.3 Decision

Implement both, over one state model. AWS's own examples send with v1 `SendEmail` and its guide sends raw mail with v2 `SendEmail`, and Terraform creates identities through either API (2.2), so a stack that verifies its sender with one API (`aws_ses_email_identity`, v1) and sends with the other (a Lambda on the v2 SDK) is to be expected (inferred). Terraform derives the same ARN `arn:aws:ses:<region>:<account>:identity/<name>` for the v1 and the v2 identity resource ([v1 L146-L148][tf-ei-arn], [v2 L358-L360][tf-v2-arn]), which is consistent with one identity store behind both APIs. Recorded: one store. v2 `GetEmailIdentity` reads an address verified through v1, v1 `GetIdentityVerificationAttributes` reads an address created through v2 as `Pending`, and each API's template read returns the template the other created (SES-12, recorded 2026-11-03). Configuration sets were not part of the case; that they share the store is inferred.

## 3. Wire protocols

### 3.1 v1: awsQuery

- `POST /` with `Content-Type: application/x-www-form-urlencoded`, `Action=<Op>&Version=2010-12-01`; lists as `Name.member.N`, maps as `Name.entry.N.key`/`.value`, nested members dotted ([Smithy awsQuery](https://smithy.io/2.0/aws/protocols/aws-query-protocol.html)). The model carries no `xmlName` or `xmlFlattened` trait anywhere (model, searched), so every list and map uses the default names: `Destination.ToAddresses.member.1`, `Tags.member.1.Name`, `Identities.member.1`, and `GetIdentityVerificationAttributes` answers `<VerificationAttributes><entry><key>..</key><value>..</value></entry></VerificationAttributes>`.
- Blobs travel base64: `RawMessage.Data` "needs to base64-encoded if you are accessing Amazon SES directly through the HTTPS interface. If you are accessing Amazon SES using an Amazon Web Services SDK, the SDK takes care of the base 64-encoding for you" (model, `com.amazonaws.ses#RawMessage`).
- Success: `<{Op}Response xmlns="http://ses.amazonaws.com/doc/2010-12-01/"><{Op}Result>..</{Op}Result><ResponseMetadata><RequestId>..</RequestId></ResponseMetadata></{Op}Response>` (Smithy awsQuery, model namespace).
- Error envelope: a fixture copied from an SES response shows `<ErrorResponse xmlns="http://ses.amazonaws.com/doc/2010-12-01/">`, then `<Error><Type>Sender</Type><Code>MessageRejected</Code><Message>..</Message></Error>`, then `<RequestId>`, with no `<Detail/>`, status 400 (capture, [ymirapp/wordpress-plugin SesClientTest.php L100][c-ymir]). That matches the namespace-on-envelope pattern recorded for SNS, IAM, STS and CloudWatch ([error-matrix.md](error-matrix.md) section 3). Recorded: status 400, `Content-Type: text/xml`, `<ErrorResponse xmlns="http://ses.amazonaws.com/doc/2010-12-01/">` with `<Error>` holding `Type` `Sender`, `Code` and `Message`, then `<RequestId>`, and no `Detail` (SES-01, recorded 2026-11-03). An unknown `Action` is answered as SNS answers one: 400, `Content-Type: text/xml`, `<ErrorResponse xmlns="http://webservices.amazon.com/AWSFault/2005-15-09">`, `Type` `Sender`, `Code` `InvalidAction`, `Message` `Could not find operation FooBar for version 2010-12-01` (SES-24, recorded 2026-11-03). understudy answers the same, from the overlay's `unknownOperationAnswer` `awsFault` (11.6).

### 3.2 v2: restJson1

- Paths under `/v2/email/`, JSON bodies, `httpLabel` members in the path (model). The operations this note needs:

| Operation | Method and path (pinned model) |
|---|---|
| `SendEmail` | `POST /v2/email/outbound-emails` |
| `CreateEmailIdentity` | `POST /v2/email/identities` |
| `GetEmailIdentity` | `GET /v2/email/identities/{EmailIdentity}` |
| `ListEmailIdentities` | `POST /v2/email/list-identities` |
| `DeleteEmailIdentity` | `DELETE /v2/email/identities/{EmailIdentity}` |
| `GetAccount` | `GET /v2/email/account` |
| `CreateEmailTemplate` | `POST /v2/email/templates` |
| `GetEmailTemplate` | `GET /v2/email/templates/{TemplateName}` |
| `ListConfigurationSets` | `POST /v2/email/list-configuration-sets` |
| `TagResource`, `UntagResource`, `ListTagsForResource` | `POST /v2/email/tags`, `DELETE /v2/email/tags`, `GET /v2/email/tags` with `ResourceArn` |

- Two bindings changed on 2026-09-29, in the last commit to touch the sesv2 model before the pin (the pin, dated 2026-10-06, is seven commits later): `ListEmailIdentities` moved from `GET /v2/email/identities` (with `NextToken` and `PageSize` as `httpQuery`) to `POST /v2/email/list-identities` with a new `Filter` member, and `ListConfigurationSets` from `GET /v2/email/configuration-sets` to `POST /v2/email/list-configuration-sets` (model history: [a877f97][m2-old] has the GET forms, [430b75c][m2-new] the POST forms; no other binding differs between the two). aws-sdk-go-v2 `service/sesv2` v1.77.0 (2026-09-29) is the first Go release with the POST form, "Added Filter support for ListTenants, ListEmailIdentities, and ListConfigurationSets APIs" ([CHANGELOG][go-cl], [schemas.go L459-L464][go-schema]); v1.76.0 still binds `GET /v2/email/identities` ([v1.76.0 schemas.go L459-L463][go-schema-76]). SDK and CLI releases generated from a model older than that commit send the GET form (inferred). Terraform v6.68.0 pins sesv2 v1.77.0 ([go.mod L262][tf-gomod]) but never calls `ListEmailIdentities` (no match in the provider at that tag); only its sesv2 sweeper calls v2 `ListConfigurationSets` ([sweep.go L26-L29][tf-v2-sweep]).
- Errors: the restJson1 protocol puts the error shape name in `x-amzn-ErrorType` and the members in the body ([Smithy restJson1](https://smithy.io/2.0/aws/protocols/aws-restjson1-protocol.html)); every SES v2 error shape has a single member `message` (model). Recorded: `x-amzn-ErrorType: MessageRejected`, `Content-Type: application/json`, body `{"message":"<text>"}` (SES-02, recorded 2026-11-03). A `BadRequestException` can carry `{"message":null}` (SES-23 step 03, 4.4), and the denial's key is `Message` (SES-28, 11.4).
- Response `Content-Type`: `application/x-amz-json-1.1` on the recorded GET responses (`GetEmailIdentity`, the GET binding of `ListEmailIdentities`), `application/json` on the POST ones (SES-13, SES-14, recorded 2026-11-03). Unset output members are sent as explicit `null` (SES-13, SES-15). understudy sends `application/json` and omits unset members; SDKs read both forms the same (inferred).
- An unknown v2 path: 404 with no `Content-Type` and no `x-amzn-ErrorType`, body `<UnknownOperationException/>` (29 bytes, with a trailing newline), Coral's answer (SES-24, recorded 2026-11-03; [error-matrix.md](error-matrix.md) 5.5 T7). understudy answers the same, from the `sesv2` overlay's `unknownOperationAnswer` `notFound` (11.6).

### 3.3 Error tables

v1 errors in this note's scope (model; `awsQueryError` code and status; every shape is `client`):

| Shape | Wire Code | HTTP | Members |
|---|---|---|---|
| `MessageRejected` | `MessageRejected` | 400 | message |
| `MailFromDomainNotVerifiedException` | `MailFromDomainNotVerifiedException` | 400 | message |
| `AccountSendingPausedException` | `AccountSendingPausedException` | 400 | message |
| `ConfigurationSetDoesNotExistException` | `ConfigurationSetDoesNotExist` | 400 | ConfigurationSetName, message |
| `ConfigurationSetSendingPausedException` | `ConfigurationSetSendingPausedException` | 400 | ConfigurationSetName, message |
| `TemplateDoesNotExistException` | `TemplateDoesNotExist` | 400 | TemplateName, message |
| `AlreadyExistsException` | `AlreadyExists` | 400 | Name, message |
| `InvalidTemplateException` | `InvalidTemplate` | 400 | TemplateName, message |
| `LimitExceededException` | `LimitExceeded` | 400 | message |
| `ConfigurationSetAlreadyExistsException` | `ConfigurationSetAlreadyExists` | 400 | ConfigurationSetName, message |
| `InvalidConfigurationSetException` | `InvalidConfigurationSet` | 400 | message |

The send operations declare `AccountSendingPausedException`, `ConfigurationSetDoesNotExistException`, `ConfigurationSetSendingPausedException`, `MailFromDomainNotVerifiedException` and `MessageRejected`; `SendTemplatedEmail` adds `TemplateDoesNotExistException`. The identity operations declare no errors at all (model). Unmodeled errors come from the common set: `InvalidParameterValue` 400, `MissingParameter` 400, `ValidationError` 400, `ThrottlingException` 400, `MalformedQueryString` 404 and others ([CommonErrors v1][d-ce1]). Sending-rate throttling arrives as Code `Throttling` with message `Maximum sending rate exceeded.` (aws-doc, [AWS blog, 2013-02-01][d-blog]); its status is UNVERIFIED (SES-21).

v2 errors (model; `smithy.api#httpError`):

| Shape | HTTP | Fault |
|---|---|---|
| `AccountSuspendedException` | 400 | client |
| `AlreadyExistsException` | 400 | client |
| `BadRequestException` | 400 | client |
| `ConcurrentModificationException` | 500 | server |
| `ConflictException` | 409 | client |
| `InternalServiceErrorException` | 500 | server |
| `InvalidNextTokenException` | 400 | client |
| `LimitExceededException` | 400 | client |
| `MailFromDomainNotVerifiedException` | 400 | client |
| `MessageRejected` | 400 | client |
| `NotFoundException` | 404 | client |
| `SendingPausedException` | 400 | client |
| `TooManyRequestsException` | 429 | client |

v2 `SendEmail` declares `AccountSuspendedException`, `BadRequestException`, `LimitExceededException`, `MailFromDomainNotVerifiedException`, `MessageRejected`, `NotFoundException`, `SendingPausedException`, `TooManyRequestsException` ([API_SendEmail v2][d2-send]).

### 3.4 One signing name, two services: what understudy must change

- Settled by [ADR 0019](../adr/0019-shared-signing-names.md): `registry.Registry.BySigningName` returns every service of a name in registration order, and an awsQuery service and a REST service with a route table share a name with no special rule, since they have no protocol family in common.
- Edge rule 7 claims form-encoded requests by `(Action, Version)` and confirms the signing name ([ARCHITECTURE.md](../ARCHITECTURE.md) 4.1 rule 7), so `ses` claims v1 by `(Action, 2010-12-01)`. Rule 8 tries the route tables of the name's REST services in registration order (ADR 0019), so a REST request signed for `ses` goes to `sesv2`'s table, and a request it does not match is `sesv2`'s unknown operation.
- SigV4A is refused at parse with "SigV4A (AWS4-ECDSA-P256-SHA256) is not supported" ([internal/auth/parse.go L243](../../internal/auth/parse.go)), so a v2 `SendEmail` carrying `EndpointId` (section 2.1) fails before reaching SES.

## 4. Send operations

### 4.1 v1 SendEmail

- Input `com.amazonaws.ses#SendEmailRequest`: `Source` (required, `Address`), `Destination` (required: `ToAddresses`, `CcAddresses`, `BccAddresses`, each a list of `Address`), `Message` (required: `Subject` `Content` required, `Body` required with optional `Text` and `Html`, each `Content` = `Data` required + optional `Charset`), `ReplyToAddresses`, `ReturnPath`, `SourceArn`, `ReturnPathArn`, `Tags` (`MessageTag` list of `Name`/`Value`, both required), `ConfigurationSetName`. Output `MessageId` (required). No length or pattern traits on any of these strings (model).
- Rules (model documentation of `SendEmail`): the sender must be "a verified email address or domain", otherwise "an 'Email address not verified' error"; in the sandbox only verified recipients or mailbox simulator addresses; maximum message size 10 MB; at least one recipient across To, CC and BCC; "If a recipient email address is invalid (that is, it is not in the format UserName@[SubDomain.]Domain.TopLevelDomain), the entire message is rejected, even if the message contains other recipients that are valid"; at most 50 recipients; every recipient counts against the 24-hour quota.
- `Source`, `ReturnPath` and the destination addresses must be 7-bit ASCII, domains in Punycode, no Punycode in the local part or friendly name; a Unicode friendly name uses MIME encoded-word (model, `SendEmailRequest.Source`, `Destination`). `ReturnPath` must itself be verified (model, `SendEmailRequest.ReturnPath`).
- UNVERIFIED: the answer to a `Body` with neither `Text` nor `Html` (SES-05).

### 4.2 v1 SendRawEmail

- Input `com.amazonaws.ses#SendRawEmailRequest`: `RawMessage.Data` (required, blob), optional `Source`, `Destinations` (list of `Address`), `FromArn`, `SourceArn`, `ReturnPathArn`, `Tags`, `ConfigurationSetName`. Without `Source`, "you must specify a 'From' address in the raw text of the message"; a given `Source` takes precedence over a `Return-Path` header for feedback (model).
- The raw message must have a header and body separated by a blank line, all required header fields, well-formed MIME parts, supported attachment types, lines of at most 1,000 characters (RFC 5321) (model, `SendRawEmailRequest.RawMessage`); at most 500 MIME parts ([send-email-raw][d-raw]). SES "automatically applies its own Message-ID and Date headers", overwriting any given; the headers `X-SES-SOURCE-ARN`, `X-SES-FROM-ARN`, `X-SES-RETURN-PATH-ARN` stand in for the ARN parameters and are removed before sending (model, `SendRawEmail`). `X-SES-CONFIGURATION-SET` and `X-SES-MESSAGE-TAGS: name1=value1, name2=value2` carry the configuration set and tags ([event-publishing-send-email][d-xses]).
- The addresses in `Source` and `Destinations` "define the envelope sender and recipients, respectively" ([send-email-raw][d-raw]). That sentence says "the Amazon SES API v2 `SendEmail` operation", whose model has no `Source` or `Destinations` member; the names are v1 `SendRawEmail`'s, so this note reads it as a statement about v1 (inferred). UNVERIFIED: which recipients the sandbox check uses when `Destinations` is empty (the `To`, `Cc`, `Bcc` headers, plausibly) and when both are present (plausibly `Destinations` alone) (SES-20 steps 01, 02 and 04, n/a, 12.3). Recorded: neither `Source` nor a `From` header is `InvalidParameterValue`, `Sender`, 400, `Missing required header 'From'.` (SES-20 step 03, recorded 2026-11-03). Recorded: `SendRawEmail` with `Destinations=["invalid@example.com"]` and a raw `From: origin@example.com` (unverified) fails with Code `MessageRejected` (third-party-recorded 2025-09-11, [test_ses.py L1162-L1170][ls-raw-test], [validation L89-L97][ls-raw-val]; message text not captured).

### 4.3 v1 SendTemplatedEmail

- Input `com.amazonaws.ses#SendTemplatedEmailRequest`: `Source`, `Destination`, `Template` (template name) and `TemplateData` (string, length 0 to 262,144) required; optional `TemplateArn`, `ReplyToAddresses`, `ReturnPath`, `SourceArn`, `ReturnPathArn`, `Tags`, `ConfigurationSetName` (model).
- "If your call to the SendTemplatedEmail operation includes all of the required parameters, Amazon SES accepts it and returns a Message ID. However, if Amazon SES can't render the email because the template contains errors, it doesn't send the email. Additionally, because it already accepted the message, Amazon SES doesn't return a message stating that it was unable to send the email" (model, `SendTemplatedEmail`). Rendering failures surface only as Rendering Failure events ([send-personalized-email-api][d-tmpl]).

### 4.4 v2 SendEmail

- Input `com.amazonaws.sesv2#SendEmailRequest`: `Content` (required) and, all optional in the model, `FromEmailAddress`, `FromEmailAddressIdentityArn`, `Destination`, `ReplyToAddresses`, `FeedbackForwardingEmailAddress` (+`IdentityArn`), `EmailTags`, `ConfigurationSetName`, `EndpointId`, `TenantName` (length min 1), `ListManagementOptions` (`ContactListName` required, `TopicName`), `ConfigurationOverrides.Tracking`. Output `MessageId` (`OutboundMessageId`, not marked required) (model).
- `Content` (`EmailContent`) members `Simple`, `Raw`, `Template`, none required in the model. `Simple` (`Message`): `Subject` and `Body` required, `Headers` (0 to 15 `MessageHeader`; `Name` 1 to 126 characters matching `^[!-9;-@A-~]+$`, `Value` 1 to 995 matching `^[ -~]*$`), `Attachments` (`RawContent` blob and `FileName` 0 to 255 required; `ContentType` 1 to 78; `ContentDisposition`, `ContentDescription`, `ContentId`, `ContentTransferEncoding`). `Template`: `TemplateName` (length min 1), `TemplateArn`, `TemplateContent` (inline `Subject`/`Text`/`Html`), `TemplateData` (0 to 262,144), `Headers`, `Attachments`. Inline template content supports "only simple substitions" (model).
- `FromEmailAddress` "has to be verified"; `FromEmailAddressIdentityArn` overrides the raw `X-SES-SOURCE-ARN` and `X-SES-FROM-ARN` headers; `TenantName` makes the send succeed "only if all referenced resources (identities, configuration sets, and templates) are associated with this tenant" (model).
- The response member may be returned for a message SES never sends: "It's possible for Amazon SES to accept a message without sending it", for example a virus attachment or invalid personalization content (model, `SendEmailResponse.MessageId`).
- UNVERIFIED: the error when `Content` holds none or more than one of `Simple`/`Raw`/`Template` (SES-23 steps 01 and 02, n/a, 12.3). Recorded: a `Simple` send without `FromEmailAddress` is 400, `x-amzn-ErrorType: BadRequestException`, body `{"message":null}` (SES-23 step 03, recorded 2026-11-03); understudy sends a message text, since its restJson1 error writer has no null message.

### 4.5 Message tags

- Model documentation (v1 `com.amazonaws.ses#MessageTag`, v2 `com.amazonaws.sesv2#MessageTag`): name and value "Contain only ASCII letters (a-z, A-Z), numbers (0-9), underscores (_), or dashes (-)" and "Contain 256 characters or fewer".
- Recorded texts, all Code `InvalidParameterValue`, Type `Sender`, status 400, from v1 `SendEmail` (third-party-recorded 2024-07-30, [snapshot L592-L735][ls-tags], [validation L35-L61][ls-tags-val]). The doubled space after `'_',` is in every recording:

| Tag | Message |
|---|---|
| name `test_invalid_name:123`, value `test` | `Invalid tag name <test_invalid_name:123>: only alphanumeric ASCII characters, '_',  '-' are allowed.` |
| name `test`, value `test_invalid_value:123` | `Invalid tag value <test_invalid_value:123>: only alphanumeric ASCII characters, '_',  '-' , '.', '@' are allowed.` |
| both invalid | the name message |
| name of 2,100 valid characters | `Tag name cannot exceed 255 characters.` |
| value of 2,200 valid characters | `Tag value cannot exceed 255 characters.` |
| name `test_invalid_name@123`, value of 2,200 characters | the name charset message (name checked before value) |
| name `""`, value `""` | `The tag name must be specified.` |
| name `""`, value `test` | `The tag name must be specified.` |
| name `test`, value `""` | `The tag value must be specified.` |

- The value message admits `.` and `@`, which the documentation does not. Names `ses:feedback-id-a` and `ses:feedback-id-b` pass validation (the call then fails `MessageRejected` on the unverified sender) (third-party-recorded 2024-07-30, [test_ses.py L925-L953][ls-special], [validation L80-L85][ls-tags-val]); these are the documented "up to two" `ses:feedback-id-<a or b>` tags ([monitor-using-event-publishing][d-tags]). The auto-tags `ses:caller-identity`, `ses:configuration-set`, `ses:from-domain`, `ses:outgoing-ip`, `ses:source-ip`, `ses:source-tls-version`, `ses:outgoing-tls-version` are SES-applied (same page). The recorded `Send` event also carries `ses:operation` (`SendEmail`), which that list omits (third-party-recorded 2023-08-25, [snapshot L66-L85][ls-event]).
- Recorded: a name of 256 characters and a value of 256 characters pass the tag check on v1, and a name of 256 on v2, each call then failing `MessageRejected` on its unverified sender; so does the value `a.b@c`. `ses:feedback-id-c` and `ses:custom` fail the name charset rule with the text above, doubled space included (SES-16, recorded 2026-11-03). The model's "256 or fewer" holds, and the "cannot exceed 255" text misstates the boundary. UNVERIFIED: that 257 characters are refused (no case sent 257).
- The recordings used an unverified `Source` (`user-<uid>@example.com`) and recipient `success@example.com` ([test_ses.py L886-L923][ls-tags-test]): tag validation runs before the identity check.

### 4.6 Address validation

- Documented: the `UserName@[SubDomain.]Domain.TopLevelDomain` rule, whole-message rejection on one invalid recipient (4.1), 7-bit ASCII only, Punycode domains, no SMTPUTF8 (model). Documented error categories without codes: "There are no recipients specified", "There are non-ASCII characters in the email address" ([troubleshoot-error-messages][d-err]).
- Historical wording the boto (v2) SDK matched in SES error bodies, codes not stated: `Address blacklisted.`, `Email address is not verified.`, `Daily message quota exceeded.`, `Maximum sending rate exceeded.`, `Domain ends with dot.`, `Local address contains control or whitespace`, `Illegal address`, `Identity.*is not verified`, `ownership not confirmed` (sdk-source, [boto/ses/connection.py L130-L170 at 5506aba][boto2]). `Domain ends with dot.` and `Missing final '@domain'` are also Jakarta Mail `InternetAddress` validation messages ([InternetAddress.java](https://github.com/jakartaee/mail-api/blob/master/api/src/main/java/jakarta/mail/internet/InternetAddress.java)), which suggests SES validates with that parser (inferred).
- Recorded: an empty v1 `SendEmail` `Source` is `InvalidParameterValue`, `Sender`, 400, `Invalid email address .` (a space, then the period); `VerifyEmailIdentity` of `not-an-email` is the same Code with `Invalid email address<not-an-email>.` (no space before the bracket) (SES-04, recorded 2026-11-03). The two shapes differ, so neither predicts the other operation's text.
- UNVERIFIED: a send's Code and Message for an address without `@`, with whitespace, with `..` in the domain, with a trailing dot, and for v2 (SES-04's address loop, n/a, 12.3); no recipients (SES-05, n/a); 51 recipients (SES-06, n/a).

### 4.7 MessageId

- Documented examples: `EXAMPLE78603177f-7a5433e7-8edb-42ae-af10-f0181f34d6ee-000000` (v1 `SendEmail`), `EXAMPLEf3f73d99b-c63fb06f-d263-41f8-a0fb-d0dc67d56c07-000000` (v1 `SendRawEmail`) (model examples), `0000014644fe5ef6-9a483358-9170-4cb4-a269-f5dcdf415321-000000` ([notification-examples][d-notif]). The shape is 16 hex characters, `-`, a UUID, `-000000`: 60 characters.
- Real IDs captured by third parties decode as `01` + a 2-hex code + 12 hex characters of Unix epoch milliseconds at acceptance, then a version-4 UUID and `-000000` (capture, inferred):

| MessageId prefix | Region (from `sourceArn`) | Hex ms decodes to | `mail.timestamp` | Source |
|---|---|---|---|---|
| `0100017e4bccb684` | us-east-1 | 2022-01-12T01:00:14Z | 2022-01-12T01:00:14.340Z | [laravel-ses-event-manager L95-L99][c-iad] |
| `01010158992bd11e` | us-west-2 | 2016-11-25T01:48:55Z | 2016-11-25T01:48:55.454Z | [sisimai lhost-amazonses-13.eml L40][c-pdx] |
| `0102016498525570` | eu-west-1 | 2018-07-14T10:24:50Z | 2018-07-14T10:24:48.000Z | [bundle-aws-ses-monitor L47-L48][c-dub] |

- The `MessageId` is the identifier events and the `Message-ID` header refer to: event `mail.messageId` equals `commonHeaders.messageId` for a `SendEmail` (third-party-recorded 2023-08-25, [snapshot L28-L63][ls-event]).
- UNVERIFIED: the region code for any other region, whether v2 `SendEmail` IDs have the same shape, and whether the 12 hex characters are exactly acceptance time (SES-07).

## 5. Identities and verification

### 5.1 The identity model

All from [creating-identities][d-ident] unless noted:

- An identity is an email address or a domain; both kinds can coexist. Verifying a domain lets every subdomain and every address in it send, without separate identities ("Subdomains and email addresses inherit verification from the parent domain"); such an inheriting address is "limited to straightforward email sending" and must be verified itself for configuration sets, delegate sending and per-address settings. With only the domain verified, the API shows the domain as verified and the address as unverified.
- Identities are per Region: "To send email from the same domain or email address in more than one AWS Region, you must create and verify a separate identity for each Region." At most 10,000 identities per Region, domains and addresses combined (also [quotas][d-quotas]).
- "Domain names are case-insensitive. If you verify example.com, you can send from EXAMPLE.com also." "Email addresses *are* case sensitive. If you verify sender@EXAMPLE.com, you can't send email from sender@example.com unless you verify sender@example.com as well."
- Labels: with `sender@example.com` verified, `sender+myLabel@example.com` may be the "From" or "Return-Path" address without more verification.
- DNS labels up to 63 characters, whole domain up to 255 (RFC 1034).
- ARN: `arn:aws:ses:<region>:<account>:identity/<identity>` (provider, 2.3).

### 5.2 Verification states

- v1 `com.amazonaws.ses#VerificationStatus`: `Pending`, `Success`, `Failed`, `TemporaryFailure`, `NotStarted`. v2 `com.amazonaws.sesv2#VerificationStatus`: `PENDING`, `SUCCESS`, `FAILED`, `TEMPORARY_FAILURE`, `NOT_STARTED` ("The verification process hasn't been initiated for the identity") (model). v2 `DkimStatus` has the same five values (model).
- Email address: "Pending" until the owner clicks the link in the verification email; clicked within 24 hours, it becomes "Success"; otherwise "Failed", and verification restarts from the beginning (model, `GetIdentityVerificationAttributes`). The email comes from `no-reply-aws@amazon.com` within five minutes, subject "Amazon Web Services - Email Address Verification Request in region {RegionName}", and its link expires 24 hours after sending ([creating-identities, verify email][d-ident-email]).
- Domain (v1): "Pending" while SES searches for the TXT record; "Success" when found; "Failed" if not found within 72 hours; "The domain's verification status also changes to 'Success' when it is DKIM verified" (model, `VerifyDomainIdentityResponse.VerificationToken`). Domain (v2): verified when SES detects the DKIM CNAME records; "it can take 72 hours or more" (model, `CreateEmailIdentity`).
- UNVERIFIED: whether the change to `Failed` happens exactly 24 hours (address) or 72 hours (domain) after the start, or at a later periodic check (SES-27).
- The v1 waiter `IdentityExists` polls `GetIdentityVerificationAttributes` every 3 s minimum until every `VerificationAttributes.*.VerificationStatus` is `Success` (model, `smithy.waiters#waitable`).

### 5.3 v1 identity operations

| Operation | Input | Output | Notes |
|---|---|---|---|
| `VerifyEmailIdentity` | `EmailAddress` (required) | empty | sends the verification email; at most one call per second |
| `VerifyDomainIdentity` | `Domain` (required) | `VerificationToken` (required) | token example `eoEmxw+YaYhb3h3iVJHuXMJXqeu1q1/wwmvjuEXAMPLE`: 44 base64 characters, the encoding of 32 bytes (inferred) |
| `GetIdentityVerificationAttributes` | `Identities` (required list) | `VerificationAttributes` (required map identity -> {`VerificationStatus` required, `VerificationToken`}) | at most 100 identities per call, one call per second; example `{"example.com":{"VerificationToken":"EXAMPLE3VYb9EDI2nTOQRi/Tf6MI/6bD6THIGiP1MVY=","VerificationStatus":"Success"}}` |
| `ListIdentities` | `IdentityType` (`EmailAddress` or `Domain`), `NextToken`, `MaxItems` (1 to 1000 per docs) | `Identities` (required), `NextToken` | "regardless of verification status"; keep the same `IdentityType` across pages |
| `DeleteIdentity` | `Identity` (required) | empty | |
| `VerifyEmailAddress`, `ListVerifiedEmailAddresses`, `DeleteVerifiedEmailAddress` | | | "Deprecated", replaced by the three above |

Sources: model shapes and documentation; [API_ListIdentities][d1-list] for the `MaxItems` range. The model sets no constraints on `Address`, `Domain`, `Identity` (all plain `string`).

Recorded (SES-08, recorded 2026-11-03): an identity unknown to SES, address or domain, is omitted from `VerificationAttributes`, which is what Terraform relies on (9.1); a `Pending` email identity's entry has no `VerificationToken`; more than 100 identities is `InvalidParameterValue`, `Sender`, 400, `Can only get verification attributes for up to 100 identities at a time.`. The error for `VerifyEmailIdentity` with a malformed address is recorded in 4.6 (SES-04). UNVERIFIED: whether calling `VerifyEmailIdentity` again on a `Pending` or `Success` identity changes its status, and what `ListVerifiedEmailAddresses` lists (SES-09, n/a, 12.3). Recorded: a second `VerifyDomainIdentity` returns the same 44-character token, and the domain reads `Pending` with that token (SES-10, recorded 2026-11-03). Recorded: `DeleteIdentity` of an unknown identity succeeds, 200 with an empty result (SES-11, recorded 2026-11-03).

`ListIdentities` (SES-14, recorded 2026-11-03): `MaxItems=2` over the six identities the session had created (in order `us1103-me@`, `us1103.example.com`, `us1103-dup@`, `us1103-v1@`, `us1103-v2@`, `us1103.example.org`) returned `us1103.example.org`, then `us1103.example.com`. That is descending byte order of name; it is not creation order, and not newest first either, which would put `us1103-v2@example.com` second (inferred from this one page; the case's `notes.md` reads it as newest first). The `NextToken` is opaque base64 of about 600 characters, wrapped every 76 characters with newlines inside the XML element.

Paging while the listing changes is UNVERIFIED for all six paged listings (v1 `ListIdentities`, `ListTemplates`, `ListConfigurationSets`; v2 `ListEmailIdentities`, `ListEmailTemplates`, `ListConfigurationSets`): no recording, model text or documentation says what a later page holds when an identity, a template or a configuration set is created or deleted after the page before it, what order templates and configuration sets list in, or what a `NextToken` the listing did not issue answers (SES-35, 12.2). The models say only that the token indicates "the position in the list" (model, `com.amazonaws.ses#ListTemplatesRequest$NextToken`). It matters to the ordinary teardown loop, which walks a paginator and deletes each page as it reads it: botocore ships `NextToken` paginators for the three v1 listings (sdk-source, [ses paginators-1.json][bc-pag1]) and for none of the three v2 ones, where a client follows `NextToken` by hand (sdk-source, [sesv2 paginators-1.json][bc-pag2]). What understudy does is in 11.4 (`ses.list.paging`).

### 5.4 v2 identity operations

- `CreateEmailIdentity`: `EmailIdentity` (required, `Identity`, length min 1), `Tags`, `DkimSigningAttributes` (domains only: Bring Your Own DKIM selector and private key, or the Easy DKIM key length), `ConfigurationSetName` (the identity's default set). Output `IdentityType`, `VerifiedForSendingStatus` (default false), `DkimAttributes`; the response shape's documentation says "If the email identity is an email address, this object is empty", which means `null`: an address answers `{"DkimAttributes":null,"IdentityType":"EMAIL_ADDRESS","VerifiedForSendingStatus":false}` (SES-11 step 04, recorded 2026-11-03). A domain's create response carries DKIM `Status` `NOT_STARTED`, `SigningEnabled` true, `SigningHostedZone` `dkim.amazonses.com` and three tokens, and its first `GetEmailIdentity` a second later reads `PENDING` (SES-13, recorded 2026-11-03). Errors `AlreadyExistsException`, `BadRequestException`, `ConcurrentModificationException`, `LimitExceededException`, `NotFoundException`, `TooManyRequestsException` (model).
- `GetEmailIdentity` output: `IdentityType` (`EMAIL_ADDRESS`, `DOMAIN`; `MANAGED_DOMAIN` "is not supported"), `FeedbackForwardingStatus`, `VerifiedForSendingStatus`, `DkimAttributes` (`SigningEnabled`, `Status`, `Tokens`, `SigningHostedZone`, `SigningAttributesOrigin`, `NextSigningKeyLength`, `CurrentSigningKeyLength`, `LastKeyGenerationTimestamp`), `MailFromAttributes`, `Policies`, `Tags`, `ConfigurationSetName`, `VerificationStatus`, `VerificationInfo` (`LastCheckedTimestamp`, `LastSuccessTimestamp`, `ErrorType`, `SOARecord`) (model).
- What AWS returned right after `CreateEmailIdentity`, as Terraform's acceptance tests assert (provider, [email_identity_test.go L23-L59, L61-L89][tf-v2-test]):

| Attribute | Email address | Domain |
|---|---|---|
| `identity_type` | `EMAIL_ADDRESS` | `DOMAIN` |
| `verification_status` | `PENDING` | `PENDING` |
| `verified_for_sending_status` | false | false |
| DKIM block present | yes (1) | yes (1) |
| `current_signing_key_length` | empty | `RSA_2048_BIT` |
| `last_key_generation_timestamp` | empty | an RFC 3339 time |
| `next_signing_key_length` | `RSA_1024_BIT` | `RSA_2048_BIT` |
| `signing_attributes_origin` | `AWS_SES` | `AWS_SES` |
| DKIM `status` | `NOT_STARTED` | `PENDING` |
| DKIM `tokens` | 0 | 3 |

  So `GetEmailIdentity` returns a non-null `DkimAttributes` for an email address too. Recorded raw JSON of a `PENDING` address (SES-13 step 01, recorded 2026-11-03): every member is present, unset ones as explicit `null`: `ConfigurationSetName` null; `DkimAttributes` `{CurrentSigningKeyLength: null, LastKeyGenerationTimestamp: null, NextSigningKeyLength: "RSA_1024_BIT", SigningAttributesOrigin: "AWS_SES", SigningEnabled: false, SigningHostedZone: null, Status: "NOT_STARTED", Tokens: null}`; `FeedbackForwardingStatus` true; `MailFromAttributes` `{BehaviorOnMxFailure: "USE_DEFAULT_VALUE", MailFromDomain: null, MailFromDomainStatus: null}`; `Policies` `{}`; `Tags` `[]`; `VdmAttributes` null; `VerificationInfo` with its four members null; `VerificationStatus` `PENDING`; `VerifiedForSendingStatus` false. This agrees with the table above. A domain's tokens are identical across two reads, and `LastKeyGenerationTimestamp` is epoch seconds written in exponent form (`1.79...E9`) (steps 03, 04). Its `MailFromAttributes`, `Policies`, `Tags`, `VdmAttributes` and `VerificationInfo` are those of the address. understudy omits the null members, `MailFromDomain` and `MailFromDomainStatus` included although the model marks them required, and so sends `VerificationInfo` as `{}`: AWS sends the structure itself, and an SDK reads it as present; it writes timestamps as plain numbers. SDKs read both the same (inferred). UNVERIFIED (SES-33): what `VerificationInfo` holds for a verified or failed identity, every recorded one being `PENDING` (SES-12 step 02, SES-13); understudy sends it empty.
- Easy DKIM key length. "When you create a new identity, it will be created with DKIM 2048 by default unless you specify 1024" ([DKIM key length][d-dkim]). `NextSigningKeyLength` is "The key length of the future DKIM key pair to be generated. This can be changed at most once per day", `CurrentSigningKeyLength` that "of the DKIM key pair in use", and `LastKeyGenerationTimestamp` "The last time a key pair was generated for this identity" (model, `DkimAttributes`). `PutEmailIdentityDkimSigningAttributes` changes the next length; Terraform's acceptance test reads `next_signing_key_length` `RSA_2048_BIT` from AWS after a create that asked for it and `RSA_1024_BIT` after the update that follows (provider, [email_identity_test.go][tf-v2-test-key]). The developer guide names two refusals: "Not being able to switch to the same key length as is already configured", and "Not being able to switch to different key length more than once in a 24 hour period (unless it's the first downgrade to 1024 in that period)" ([DKIM key length][d-dkim]).
- UNVERIFIED (SES-32): both lengths after a create with `RSA_1024_BIT` (understudy answers 1024 for both); `CurrentSigningKeyLength`, the tokens and `LastKeyGenerationTimestamp` after a change (understudy generates no key and leaves them); whether a put that names no length keeps the last one (understudy keeps it); and the error of the two refusals, which understudy therefore accepts.
- `SigningHostedZone`: "The hosted zone where Amazon SES publishes the DKIM public key TXT records for this email identity" (model): each token's CNAME record points to `<token>.<zone>`. The AWS General Reference lists a DKIM domain per Region (aws-doc, [DKIM domains][d-gr-dkim], retrieved 2026-12-26): `dkim.<region>.amazonses.com` in af-south-1, ap-east-2, ap-northeast-3, ap-south-2, ap-southeast-3, ap-southeast-4, ap-southeast-5, ap-southeast-6, ap-southeast-7, ca-west-1, eu-central-2, eu-south-1, eu-south-2, il-central-1, me-central-1, mx-central-1 and us-gov-east-1, and `dkim.amazonses.com` in "All other regions". us-east-2 agrees (SES-13 steps 02 to 04). The developer guide says the zone "varies by AWS Region and can differ between identities", and its example shows `dkim.us-west-2.amazonses.com`, a Region the table puts under `dkim.amazonses.com` ([Easy DKIM][d-dkim-easy]). understudy answers the table. UNVERIFIED (SES-32): any other Region, and the zone of a Bring Your Own DKIM domain and of a domain v1 created, for which understudy names none.
- `PutEmailIdentityDkimSigningAttributes` output: `DkimStatus`, `DkimTokens` and `SigningHostedZone` (model); no response is recorded (SES-32).
- `ListEmailIdentities` (3.2 for both bindings): `Filter` map with keys `IDENTITY_NAME_CONTAINS`, `IDENTITY_TYPE`, `VERIFICATION_STATUS` (values length min 1), `NextToken`, `PageSize` ("at least 0, and can be no more than 1000"); output `EmailIdentities` of `IdentityInfo` {`IdentityType`, `IdentityName`, `SendingEnabled`, `VerificationStatus`} and `NextToken`; it lists verified and unverified identities "associated with Amazon SES and Amazon Pinpoint" (model). Recorded (SES-14, recorded 2026-11-03): the `POST /v2/email/list-identities` binding and the old `GET /v2/email/identities?PageSize=2` binding both answer 200 with the same first page as v1 (descending names, 5.3) and an opaque base64 `NextToken`; each entry also carries `"VdmAttributes":null`. A `Filter` of `IDENTITY_NAME_CONTAINS` was accepted and returned its matches in ascending name order with `NextToken` null, but only 4 of the 6 matching identities: the two created 1 to 2 seconds earlier were missing (a lagging filter index, inferred).
- `DeleteEmailIdentity`: errors `BadRequestException`, `ConcurrentModificationException`, `NotFoundException`, `TooManyRequestsException` (model). Terraform treats `NotFoundException` on delete as already deleted ([email_identity.go L245-L263][tf-v2-del]).
- Tags on identities go through the generic `TagResource`, `UntagResource` and `ListTagsForResource` with `ResourceArn` (provider, [tags_gen.go L26-L30, L104-L130][tf-v2-tags]).
- Recorded (SES-11, recorded 2026-11-03): `GetEmailIdentity` of an unknown identity is 404 `NotFoundException` `Email identity <us1103-never@example.com> does not exist.`, the name in angle brackets; `DeleteEmailIdentity` is 404 `NotFoundException` `Email identity us1103-never@example.com does not exist.`, without them; `CreateEmailIdentity` of an existing identity is 400 `AlreadyExistsException` `Email identity us1103-dup@example.com already exist.` ("exist" as AWS writes it). The tag operations' text for a missing identity is unrecorded.

### 5.5 What verification needs on AWS

Verification is an act outside the API: a person opens a link in an email SES sent (address), or SES finds DNS records the owner published (domain). No API call completes it. Section 11.3 turns this into an emulator mechanism that keeps the act explicit.

## 6. Sandbox and quotas

### 6.1 Sandbox rules, per send

From [request-production-access][d-sandbox] and [troubleshoot-error-messages][d-err]:

- New accounts are in the sandbox, separately in each Region. In the sandbox: mail only to verified addresses and domains or the mailbox simulator; at most 200 messages per 24-hour period; at most 1 message per second; sending-authorization delegates cannot reach unverified recipients either.
- Out of the sandbox, recipients are unrestricted, but "you still have to verify all identities that you use as 'From', 'Source', 'Sender', or 'Return-Path' addresses".
- The documented failure: "Email address is not verified. The following identities failed the check in region *region*: *identity1*, *identity2*, *identity3*". It "could apply to the 'From', 'Source', 'Sender', or 'Return-Path' address"; in the sandbox it also covers every recipient except mailbox simulator addresses. "If Amazon SES is not able to show all of the failed identities, the error message ends with an ellipsis." Verification status is separate per Region.
- Region spelling: upper case in a fixture copied from an API response, `... in region US-EAST-1: WordPress <wordpress@example.com>`, Code `MessageRejected`, status 400 (capture, [SesClientTest.php L74, L100][c-ymir]), and in a real bounce from the SES SMTP endpoint, `554 Message rejected: Email address is not verified. The following identities failed the check in region AP-NORTHEAST-1: nekochan@example.jp` (capture, 2022-08-05, [sisimai lhost-postfix-77.eml L54-L57][c-smtp]). The fixture also shows the identity printed as written in the request, display name included.
- Recorded: the v1 and v2 text is the documented template with the Region upper case, `Email address is not verified. The following identities failed the check in region US-EAST-2: us1103-nobody@example.com`, and a `Source` with a display name is listed as written, `Nobody <us1103-nobody@example.com>` (SES-01, SES-02, recorded 2026-11-03).
- Recorded: in the sandbox, failing senders and recipients are listed together, each once. v1 with `Source` `nobody`, `ReturnPath` `rp`, To `r1` and Cc `r2` (all `us1103-<x>@example.com`) listed `rp, r1, nobody, r2`; v2 with From `nobody` and To `r1` listed `r1, nobody` (SES-03 steps 02 and 03, recorded 2026-11-03). Neither is request order nor senders first. Both are the iteration order of a `java.util.HashSet<String>` holding the strings: bucket `(h ^ h >>> 16) & 15` of `String.hashCode` `h` is 8 for `rp`, 9 for `r1`, 11 for `nobody` and 13 for `r2` (inferred: an arbitrary order would match both lists with probability 1/24 x 1/2 = 1/48). The rule says nothing about ties within a bucket (insertion order, in Java) or about lists of more than 12, where the set has grown to 32 buckets or more.
- UNVERIFIED: whether an unverified `Reply-To` is checked (SES-03 step 04, n/a, 12.3; section 10).
- Under IAM enforcement, AWS's guide says "In the sandbox, SES also checks permissions for recipient identities"; understudy authorizes a send on its sender's identity and never on a recipient's ([iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 10.6, switch `ses.authorize.configuration-set`, inferred; SES-34).

### 6.2 Mailbox simulator

From [send-an-email-from-console, mailbox simulator][d-sim]:

| Address | Simulated outcome |
|---|---|
| `success@simulator.amazonses.com` | delivered; a Delivery notification if configured |
| `bounce@simulator.amazonses.com` | SMTP 550 5.1.1 hard bounce (RFC 3464); not added to the suppression list |
| `ooto@simulator.amazonses.com` | delivered, then an automatic reply (RFC 3834) |
| `complaint@simulator.amazonses.com` | delivered, then a complaint (RFC 5965) |
| `suppressionlist@simulator.amazonses.com` | hard bounce as if on the global suppression list |

- Usable from the sandbox; limited by the maximum sending rate but not counted against the daily quota; billed like any email; supports labels (`bounce+label1@simulator.amazonses.com`); multiple bounces in one request are combined. It has no Reject address. Simulator sends do not count toward the sending quota or bounce and complaint rates (same page).
- UNVERIFIED: whether other local parts at `simulator.amazonses.com` count as simulator addresses, and whether the local part matches case-insensitively (SES-19).

### 6.3 Quotas and account

- Quotas count recipients, not messages, per Region ([quotas][d-quotas]). Sandbox: 200 per 24 hours and 1 per second; production: "varies based on your specific use case".
- v1 `GetSendQuota` output `Max24HourSend`, `MaxSendRate`, `SentLast24Hours`, all `double` with default 0; "A value of -1 signifies an unlimited quota" (model). A sandbox account recorded `Max24HourSend` `200.0`, `MaxSendRate` `1.0` (third-party-recorded 2024-11-27, [snapshot L905-L918][ls-quota], [validation L68-L70][ls-tags-val]); the same test's attempt to see `SentLast24Hours` rise was not reproducible on AWS ("the Quota would not go up, maybe due to Sandbox account", [test_ses.py L234][ls-quota-test]). The test is marked `needs_fixing`, not `validated`; the `get-quota-0` snapshot is taken before the assertion that failed, and the validation file still dates it, so only those two values count as recorded. They agree with the documented sandbox limits ([quotas][d-quotas]).
- v1 `GetSendStatistics`: 15-minute data points over the last two weeks, each `Timestamp`, `DeliveryAttempts`, `Bounces`, `Complaints`, `Rejects` (model).
- v2 `GetAccount` output: `DedicatedIpAutoWarmupEnabled`, `EnforcementStatus` (a string: `HEALTHY`, `PROBATION`, `SHUTDOWN` per its documentation), `ProductionAccessEnabled` ("If the value is false, then your account is in the sandbox"), `SendQuota` (same three members as v1), `SendingEnabled`, `SuppressionAttributes`, `Details`, `VdmAttributes`, `PricingAttributes` (model).
- Over-quota texts: `Daily message quota exceeded`, `Maximum sending rate exceeded` ([troubleshoot-error-messages][d-err]); the rate case is Code `Throttling` with `Maximum sending rate exceeded.` (3.3), SMTP `454 Throttling failure: Maximum sending rate exceeded` ([AWS blog][d-blog]). UNVERIFIED: the rate limiter's burst behavior and the status code (SES-21, n/a, 12.3); the daily-quota Code and status (SES-22, n/a); production quota values (SES-26, n/a).
- Recorded raw `GetAccount` of a sandbox account (SES-15 step 01, recorded 2026-11-03): `{"DedicatedIpAutoWarmupEnabled":true,"DeliveryAttributes":null,"Details":null,"EnforcementStatus":"HEALTHY","PricingAttributes":{"CurrentPlan":"ESSENTIALS","NextPlan":null},"ProductionAccessEnabled":false,"SendQuota":{"Max24HourSend":200.0,"MaxSendRate":1.0,"SentLast24Hours":0.0},"SendingEnabled":true,"SuppressionAttributes":{"SuppressedReasons":["BOUNCE","COMPLAINT"],"ValidationAttributes":null},"VdmAttributes":null}`. `DeliveryAttributes` is not in the pinned model. `CurrentPlan` is the account's pricing plan, not an SES default. v1 `GetSendQuota` answers `<SentLast24Hours>0.0</SentLast24Hours>`, `<MaxSendRate>1.0</MaxSendRate>`, `<Max24HourSend>200.0</Max24HourSend>`, in that order (step 02): Java's double spelling, in an order other than the model's. understudy writes `200` and the model order, which SDKs parse the same (inferred).
- A failed send is not billed ([troubleshoot-error-messages][d-err]); outbound mail costs USD 0.10 per 1,000 emails, simulator mail included ([pricing][d-price]).

### 6.4 Check order

Recorded: tag validation precedes the sender check (4.5, SES-16). Recorded: configuration-set existence precedes the sender check: v1 `SendEmail` from an unverified sender naming a missing set is `ConfigurationSetDoesNotExist`, `Sender`, 400, `Configuration set <us1103-missing> does not exist.` (SES-17 step 02, recorded 2026-11-03). Inferred: account sending paused follows the configuration-set step and precedes the sender check; the pause text is unrecorded (2), and v2 answers `SendingPausedException`, the only pause error its model declares. Everything else about order is UNVERIFIED: model validation, then address syntax, recipient count, configuration-set existence, account sending enabled, sender and sandbox checks, quotas is the plausible order (SES-17 steps 01, 03 and 04, n/a, 12.3).

## 7. Templates

- v1 `com.amazonaws.ses#Template`: `TemplateName` (required), `SubjectPart`, `TextPart`, `HtmlPart`; no constraint traits (model). `CreateTemplate` errors `AlreadyExists` (member `Name`), `InvalidTemplate` ("may occur when a template refers to a partial that does not exist"), `LimitExceeded`; `GetTemplate` and `UpdateTemplate` raise `TemplateDoesNotExist`; `DeleteTemplate` declares none ([API_CreateTemplate][d1-ct], [API_GetTemplate][d1-gt], model).
- Recorded v1 behavior (third-party-recorded 2023-08-25, [snapshot L736-L807][ls-tmpl]): `CreateTemplate` and `DeleteTemplate` answer with only `ResponseMetadata`; `ListTemplates` returns `TemplatesMetadata` of `{"CreatedTimestamp", "Name"}`, and `[]` when there are none; a template disappears from the list after `DeleteTemplate`.
- v2 `CreateEmailTemplate` (`POST /v2/email/templates`): `TemplateName` (min 1), `TemplateContent` {`Subject`, `Text`, `Html`} required, `Tags`; errors `AlreadyExistsException`, `BadRequestException`, `LimitExceededException`, `TooManyRequestsException`. `GetEmailTemplate` returns `TemplateName`, `TemplateContent`, `Tags`; errors include `NotFoundException` (model).
- Limits: 20,000 templates per Region; 500 KB per template (text and HTML parts together); unlimited replacement values; 50 destinations per templated send ([quotas][d-quotas], [send-personalized-email-api][d-tmpl]). Terraform accepts names of 1 to 64 characters and `html` and `text` of up to 512,000 characters, and does not constrain `subject` ([template.go L44-L63][tf-tmpl]).
- Rendering: tags are `{{tagname}}`; `TemplateData` is an escaped JSON object of replacement values ([send-personalized-email-api][d-tmpl]). Stored templates use Handlebars: nested paths, `{{#each}}`, `{{#if}}`, inline partials, "Handlebars includes additional features beyond those documented in this section" ([send-personalized-email-advanced][d-tmpl-adv]).
- Recorded (SES-18, recorded 2026-11-03): v1 `GetTemplate` of a missing template is `TemplateDoesNotExist`, `Sender`, 400, `Template us1103-none does not exist.`, with no `TemplateName` element; v2 `GetEmailTemplate` is 404 `NotFoundException` with the same text. A template with only a subject is refused before its name is checked: v1 `CreateTemplate` `InvalidParameterValue` 400 and v2 `CreateEmailTemplate` 400 `BadRequestException`, both `Template must specify at least one of the parts.`; so a template needs a text or an HTML part (inferred from the subject-only case). UNVERIFIED: the `AlreadyExists` and v2 `AlreadyExistsException` texts, which the recipe's subject-only duplicates never reached (12.2 SES-18 now gives them a part), and `SendTemplatedEmail`'s answer for a missing template (step 04, n/a, 12.3).
- Recorded: v1 and v2 templates are one store (SES-12, 2.3); v2 `CreateEmailTemplate` answers 200 with body `{}`.
- Recorded: a template of 512,001 bytes is `InvalidTemplate`, `Sender`, 400, `Template us1103-big exceeds maximum allowed size of 500 KB.`, with no `TemplateName` element (SES-29, recorded 2026-11-03). Whether 500 KB is 512,000 or 500,000 bytes stays open: the 500,001-byte rerun runs only when 512,001 is accepted.
- UNVERIFIED: the order `ListTemplates` and `ListEmailTemplates` list in, and what their pages hold while templates are created or deleted (5.3, SES-35). understudy lists in creation order and pages by key (11.4, `ses.list.paging`).

## 8. Configuration sets (scope only)

- Per Region; names "up to 64 alphanumeric characters", plus `-` and `_`; 10,000 per Region; 10 event destinations per set ([quotas][d-quotas]). A set applies rules (event destinations, dedicated IP pools) to the mail sent with it, named in the request, in `X-SES-CONFIGURATION-SET`, or as an identity's default ([using-configuration-sets][d-cs]). A default set "will only be applied if the identity is verified", and an address's default overrides its domain's ([managing-configuration-sets][d-cs-manage]); "any configuration set defined in the email sending request takes precedence" (model, `com.amazonaws.sesv2#CreateEmailIdentityRequest$ConfigurationSetName`).
- Recorded v1 texts, Type `Sender`, 400 (third-party-recorded 2023-08-25, [snapshot L494-L590][ls-cs]): `ConfigurationSetDoesNotExist` `Configuration set <NAME> does not exist.` (from `DeleteConfigurationSet`, `CreateConfigurationSetEventDestination` and `DeleteConfigurationSetEventDestination`); `EventDestinationDoesNotExist` `No EventDestination found for NAME`; `InvalidSNSDestination` `SNS topic <ARN> not found.`. In the first and third, the angle brackets are part of AWS's text: the snapshot shows `<<config-set>>` and `<<arn>>`, where the inner pair is LocalStack's placeholder for the replaced value, and one entry keeps the raw `<non-existent-configuration-set>`. The event-destination text has no brackets, and `NAME` there is the configuration set's name, not the event destination's (snapshot `<config-set>`; [test_ses.py L840-L854][ls-cs-test]).
- Event publishing to SNS produced, for one `SendEmail`, a topic-validation message and then `Send` and `Delivery` events whose `mail` object carries `source`, `sourceArn`, `sendingAccountId`, `messageId`, `destination`, `headers`, `commonHeaders` and the auto-tags (third-party-recorded 2023-08-25, [snapshot L2-L186][ls-event]). Recorded for a later item; journal-only SES publishes no events (11.8).
- Under IAM enforcement a send that names a set is authorized on the set's ARN, `configuration-set/<name>`, after its sender's identity, and a set that does not exist is asked about before it is looked for; an empty name names no set and gets the not-found answer; a default set is not authorized, though AWS's guide says SES checks it, and a send that takes one journals a `check-not-run` advisory naming it ([iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 10.6, switch `ses.authorize.configuration-set`, inferred; SES-34).
- Recorded: v1 `SendEmail` naming a missing configuration set is `ConfigurationSetDoesNotExist` `Configuration set <NAME> does not exist.`, the text above, checked before the sender (SES-17 step 02, 6.4). UNVERIFIED: the v2 text (SES-17 step 03, n/a, 12.3) and how an inheriting address (5.1) fails with a configuration set (SES-25, n/a).

## 9. Terraform

### 9.1 aws_ses_email_identity

- Create: `VerifyEmailIdentity` with the configured `email` minus one trailing `.`, then Read ([email_identity.go L46-L48, L55-L73][tf-ei]).
- Read: `GetIdentityVerificationAttributes` with `Identities=[id]`; the identity is gone when its key is missing from `VerificationAttributes` (`NotFoundError`, removed from state on refresh); `arn` is built client-side as `arn:<partition>:ses:<region>:<account>:identity/<id>` ([L75-L96, L115-L148][tf-ei-find]). The status is not read, so a `Pending` identity is a complete resource.
- Delete: `DeleteIdentity` ([L98-L113][tf-ei-del]).
- The `aws_ses_email_identity` data source calls `GetIdentityNotificationAttributes`, not the verification call, and only checks that the identity's key is in `NotificationAttributes` ([email_identity_data_source.go L48][tf-ei-ds], [identity_notification_topic.go L196-L225][tf-notif]). The model marks `BounceTopic`, `ComplaintTopic`, `DeliveryTopic` and `ForwardingEnabled` required in `com.amazonaws.ses#IdentityNotificationAttributes`. Recorded: an identity with no topics set has no topic elements at all, `ForwardingEnabled` true and the three `HeadersIn*NotificationsEnabled` false, and an unknown identity is omitted from `NotificationAttributes` (SES-08 step 03, recorded 2026-11-03). understudy leaves the three topic elements out too: the ses overlay's `dev.understudy#optionalOutput` makes them optional, so its generated serializer writes a topic only when one is set, and none is while the topic setters are unbound. The overlay's `dev.understudy#memberOrder` writes the other four as AWS lists them, the three `HeadersIn*NotificationsEnabled` (bounce, delivery, complaint) and then `ForwardingEnabled`, where the model lists `ForwardingEnabled` first. Inferred: a set topic is written ahead of the `HeadersIn*` members, in the model's order; SES-08 shows no topic, so where AWS writes one is unrecorded.
- Needs: the map key equal to the request string byte for byte; a stable answer across reads; the key absent after delete.

### 9.2 aws_ses_domain_identity and aws_ses_domain_identity_verification

- `aws_ses_domain_identity`: `VerifyDomainIdentity`, then `GetIdentityVerificationAttributes`, storing `verification_token` from the map; `domain` must not end with a period ([domain_identity.go L41-L98][tf-di]). The token must not change between reads.
- `aws_ses_domain_identity_verification` polls `GetIdentityVerificationAttributes` until `VerificationStatus` is `Success`, default create timeout 45 minutes, and on later reads treats any other status as "not found" ([domain_identity_verification.go L47-L49, L53-L106][tf-div]). Against an emulator whose domains stay `Pending`, apply waits 45 minutes and fails.

### 9.3 aws_sesv2_email_identity

- Create: `CreateEmailIdentity` with `EmailIdentity`, `Tags`, optional `ConfigurationSetName` and `DkimSigningAttributes`; empty output is an error ([email_identity.go L137-L166][tf-v2]).
- Read: `GetEmailIdentity` (`NotFoundException` means gone) and `ListTagsForResource(ResourceArn=arn)` for tags; sets `configuration_set_name`, `dkim_signing_attributes` (only when `DkimAttributes` is non-null, keeping the configured private key and selector), `identity_type`, `verification_status`, `verified_for_sending_status` ([L168-L204, L265-L291][tf-v2-read]).
- Update: `PutEmailIdentityConfigurationSetAttributes`, `PutEmailIdentityDkimSigningAttributes`, `TagResource`/`UntagResource` ([L206-L243][tf-v2-upd]). Delete: `DeleteEmailIdentity`, `NotFoundException` ignored.
- Needs, for an empty second plan: `DkimAttributes` non-null with the values in 5.4 and stable tokens; `ConfigurationSetName` echoed; tags round-tripped through `ListTagsForResource`.

### 9.4 aws_ses_template

`CreateTemplate`, `GetTemplate` (`TemplateDoesNotExistException` means gone), `UpdateTemplate`, `DeleteTemplate`; `html`, `subject`, `text` are Optional and not Computed, so `GetTemplate` must echo each part exactly and omit unset ones; `arn` is client-side `template/<name>` ([template.go L27-L210][tf-tmpl-all]).

### 9.5 aws_ses_configuration_set and aws_sesv2_configuration_set

Traced at v6.68.0 on 2026-11-13, before binding the configuration-set operations (11.1 second slice).

- `aws_ses_configuration_set`: Create is v1 `CreateConfigurationSet` with only `ConfigurationSet.Name` (1 to 64 characters, ForceNew); `PutConfigurationSetDeliveryOptions`, `UpdateConfigurationSetReputationMetricsEnabled`, `UpdateConfigurationSetSendingEnabled` and `CreateConfigurationSetTrackingOptions` follow only when `delivery_options` or `tracking_options` is set, `reputation_metrics_enabled` is true or `sending_enabled` is false ([configuration_set.go L101-L173][tf-cs-create]). Read is `DescribeConfigurationSet` asking for `deliveryOptions`, `reputationOptions` and `trackingOptions`; `ConfigurationSetDoesNotExistException` means gone. It sets `name` from `ConfigurationSet.Name`, `delivery_options` and `tracking_options` from their members (nil clears them), and `last_fresh_start`, `reputation_metrics_enabled` and `sending_enabled` only when `ReputationOptions` is non-null; `arn` is client-side `configuration-set/<name>` ([L175-L217, L389-L391][tf-cs-read]). Delete is `DeleteConfigurationSet`, `ConfigurationSetDoesNotExistException` ignored ([L278-L297][tf-cs-del]).
- `aws_sesv2_configuration_set` (transparent tagging on `arn`): Create is v2 `CreateConfigurationSet` with `ConfigurationSetName`, `Tags` and each configured option block. Read is `GetConfigurationSet` (`NotFoundException` means gone) plus `ListTagsForResource` on the client-side ARN, which carries an empty account under `skip_requesting_account_id`; each option block is set from its member, nil clearing it; `reputation_options` and `sending_options` are Optional and Computed. Update is a `PutConfigurationSet*Options` call per changed block and `TagResource`/`UntagResource`; Delete is `DeleteConfigurationSet`, `NotFoundException` ignored ([configuration_set.go L33-L498][tf-v2-cs]).
- Needs, for an empty second plan with no option configured: the name echoed, no option member answered or the defaults (`SendingEnabled` true, `ReputationMetricsEnabled` false), a missing set answered with each API's not-found error, and the v2 tags round-tripped through `ListTagsForResource` on a `configuration-set/` ARN. Changing anything but the v1 name or the v2 tags needs the unbound `Put*`/`Update*` setters.

## 10. Conflicts between sources

| Topic | Source A | Source B | Resolution |
|---|---|---|---|
| Tag value charset | model docs: letters, digits, `_`, `-` | recorded message admits `.` and `@` | follow the recording; SES-16 step 7 recorded `a.b@c` passing |
| Tag length | model docs: 256 or fewer | third-party-recorded "cannot exceed 255 characters" | 256 passes (SES-16, recorded 2026-11-03): the model's bound, with the recorded text kept for longer values; `ses.tags.max-length` |
| Which addresses need verification | DG: From, Source, Sender, Return-Path | boto (v2) comment: an unverified Reply-To raised "Email address is not verified." | follow the current DG and leave Reply-To unchecked. UNVERIFIED: whether today's SES checks Reply-To (plausible: no, as the DG list omits it; alternative: the boto-era check remains) (SES-03) |
| Unverified-sender text | DG template (6.1) | moto: `Email address not verified <source>` | the DG template, recorded (SES-01) |
| `ListEmailIdentities` binding | pinned model: `POST /v2/email/list-identities` | SDKs before 2026-09-29: `GET /v2/email/identities` | accept both (11.6) |

## 11. Implications for understudy

### 11.1 Operations and coverage

Service ids `ses` (v1) and `sesv2` (v2), sharing one state model: identities, templates, account settings and the sent-message store, per account and Region (2.3, switch `ses.store.shared-v1-v2`). Coverage notes below are the exact registry text.

First slice (the notification path):

| Operation | Level | Coverage note |
|---|---|---|
| v1 `SendEmail` | Partial | `journal-only: validates and applies identity and sandbox rules, returns a MessageId and records the message for GET /_understudy/v1/ses/messages; no mail is sent, and no Send, Delivery, Bounce or Complaint event or notification is produced; the sending-authorization ARNs answer NotImplemented; chosen without a recording (docs/research/ses.md 11.4): address answers other than an empty Source, recipient-count, size and daily-quota answers, refusing a 257-character tag, check order, mailbox-simulator and label matching; when iam.enforce is enforce or advise the send is authorized on its sender's identity and on a configuration set it names, not on an identity's default configuration set, which AWS's guide says SES checks too and a send through which journals a check-not-run advisory under every mode, nor in the sandbox on a recipient's identity, which the guide says SES checks there, nor on a template (switch ses.authorize.configuration-set, inferred)`. Amended 2026-11-03 after SES-04 and SES-16; amended 2026-11-13: `ConfigurationSetName` names a stored set (second slice); amended 2026-12-28: the authorization clause, which the three notes below end with too ([iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 10.6) |
| v1 `SendRawEmail` | Partial | `journal-only as SendEmail; the raw MIME is recorded as received, without the Message-ID and Date headers SES would substitute; recipients come from Destinations, else the To, Cc and Bcc headers; X-SES-MESSAGE-TAGS is recorded; the ARN members and the X-SES-*-ARN headers answer NotImplemented; when iam.enforce is enforce or advise the send is authorized on its sender's identity and on a configuration set it names, not on an identity's default configuration set, which AWS's guide says SES checks too and a send through which journals a check-not-run advisory under every mode, nor in the sandbox on a recipient's identity, which the guide says SES checks there, nor on a template (switch ses.authorize.configuration-set, inferred)`. Amended 2026-11-13: `ConfigurationSetName` and `X-SES-CONFIGURATION-SET` name a stored set (second slice) |
| v1 `SendTemplatedEmail` | Partial | `journal-only as SendEmail; the stored template and TemplateData are recorded, and rendered subject and bodies only for {{name}} and dotted-path tags; other Handlebars constructs record a render gap, and the send is still accepted, as SES accepts before rendering; so do a value TemplateData lacks, a string holding a character Handlebars escapes and any value but a string, boolean or integer, whose rendering on SES is unrecorded; TemplateArn answers NotImplemented; when iam.enforce is enforce or advise the send is authorized on its sender's identity and on a configuration set it names, not on an identity's default configuration set, which AWS's guide says SES checks too and a send through which journals a check-not-run advisory under every mode, nor in the sandbox on a recipient's identity, which the guide says SES checks there, nor on a template (switch ses.authorize.configuration-set, inferred)`. Amended 2026-10-30: 7 says neither what SES renders for a missing value nor whether it HTML-escapes values (Handlebars escapes `&`, `<`, `>`, `"`, `'`, `=` and the backtick in `{{x}}`) nor how it prints a non-integer number, so each is a gap rather than a guess (11.8); `TemplateArn` selects a template by ARN, a sending-authorization path the first slice leaves out, as it does the identity ARN members |
| v2 `SendEmail` | Partial | `journal-only as the v1 sends, for Simple (with Headers and Attachments), Raw and Template content; Template content, stored by TemplateName or inline, renders and records as SendTemplatedEmail does; FeedbackForwardingEmailAddress must be verified, as ReturnPath (inferred); ConfigurationOverrides, EndpointId, TenantName, ListManagementOptions, Template.TemplateArn and the identity ARN members answer NotImplemented; the SDKs sign a send with EndpointId SigV4A, which understudy refuses, so it answers sesv2's unknown operation at the edge and only a SigV4-signed one reaches the NotImplemented answer; when iam.enforce is enforce or advise the send is authorized on its sender's identity and on a configuration set it names, not on an identity's default configuration set, which AWS's guide says SES checks too and a send through which journals a check-not-run advisory under every mode, nor in the sandbox on a recipient's identity, which the guide says SES checks there, nor on a template (switch ses.authorize.configuration-set, inferred)`. Amended 2026-10-30, when Template content landed; amended again 2026-10-30: the AWS CLI given `--endpoint-id`, run through `scripts/sealed` against understudy built on 2026-10-30, signed `AWS4-ECDSA-P256-SHA256` with region set `*` (as 2.1 inferred), `internal/auth/parse.go` refuses SigV4A (3.4), and edge rule 8, with no readable credentials, answers the unknown operation, so the NotImplemented naming `EndpointId` is reached only by a SigV4-signed request; amended 2026-11-13: `ConfigurationSetName` names a stored set (second slice) |
| v1 `VerifyEmailIdentity`, `VerifyEmailAddress` | Partial | `the identity stays Pending until its verification link under /_understudy/ses/VerificationLink is opened or understudy.json lists it; the verification email is recorded, never sent; Failed after 24 hours on the emulator clock; chosen without a recording (docs/research/ses.md 11.4): which addresses are invalid, beyond one without @ (SES-04)`. Amended 2026-10-30: the admin verify endpoint was not approved (ADR 0017 amendment, 2026-10-26); amended 2026-11-03: the invalid-address text is recorded (4.6) |
| v1 `VerifyDomainIdentity` | Partial | `the domain stays Pending until understudy.json lists it; DNS is never queried; Failed after 72 hours on the emulator clock`. Amended 2026-10-30, as for `VerifyEmailIdentity` |
| v1 `GetIdentityVerificationAttributes`, `ListIdentities`, `DeleteIdentity`, `ListVerifiedEmailAddresses`, `DeleteVerifiedEmailAddress` | Full | |
| v1 `GetIdentityNotificationAttributes` | Partial | `every identity reports no SNS topics, ForwardingEnabled true and headers disabled; SetIdentityNotificationTopic and the other setters are not implemented` |
| v1 `GetSendQuota` | Partial | `Max24HourSend and MaxSendRate from the sandbox or production setting; SentLast24Hours counts accepted recipients on the emulator clock, mailbox simulator excluded; the send rate is not enforced; production values -1 and 14 are unrecorded (SES-26)` |
| v1 `CreateTemplate`, `GetTemplate`, `UpdateTemplate`, `DeleteTemplate`, `ListTemplates` | Full | |
| v2 `CreateEmailIdentity` | Partial | `email identities start PENDING with DKIM NOT_STARTED; domains get three random Easy DKIM tokens and stay PENDING; the create's own answer has no DkimAttributes for an address and DKIM NOT_STARTED for an Easy DKIM domain, as recorded (SES-12, SES-13), and PENDING without a SigningHostedZone for a BYODKIM domain, as its read has (unrecorded); DkimSigningAttributes: the key length and whether a BYODKIM selector was given are stored and read back, nothing signs, and a DomainSigningAttributesOrigin in another Region (DEED) reads back AWS_SES; verification as VerifyEmailIdentity; ConfigurationSetName must name an existing set and is the identity's default`. Amended 2026-12-26 with the create's own answer (5.4; the BYODKIM one waits for SES-32) and the key length |
| v2 `PutEmailIdentityConfigurationSetAttributes` | Full | Amended 2026-11-13 (second slice). Sets or clears (absent `ConfigurationSetName`) an identity's default set; a send naming none records the default of its sender identity when that identity is verified, an address's default over its domain's (the most specific domain when several match). A missing identity or set is `NotFoundException`, and a default naming a deleted set applies nothing; the answers and that last rule are inferred |
| v2 `PutEmailIdentityDkimSigningAttributes` | StoredOnly | `stored; NextSigningKeyLength reads back, and no key is generated: DKIM status, tokens and CurrentSigningKeyLength never change on their own; the documented refusals, the same key length again and a second change within 24 hours, are not enforced (their error is unrecorded); an origin in another Region (DEED) reads back AWS_SES`. Amended 2026-12-26: the key length is kept, and the answer names the `SigningHostedZone` (5.4). Amended 2026-11-13 (second slice). A BYODKIM selector with origin `EXTERNAL` is stored as `CreateEmailIdentity` stores one, origin `AWS_SES` drops it; the answer carries the unchanged DKIM status and tokens; an address is refused as `CreateEmailIdentity` refuses DKIM on one (inferred) |
| v2 `GetEmailIdentity` | Partial | `MailFromAttributes always the default and Policies always empty, as recorded for a new identity (SES-13): the operations that set them are not implemented; SigningHostedZone from the AWS General Reference, recorded for us-east-2 only and absent for a BYODKIM or v1-created domain (unrecorded); CurrentSigningKeyLength is the length given at creation (inferred); VerificationInfo always empty, as recorded for a PENDING identity (what a verified or failed one holds is unrecorded)`. Amended 2026-12-26; it was Full, and answered neither `MailFromAttributes`, `Policies`, `VerificationInfo` nor the hosted zone |
| v2 `ListEmailIdentities` (both bindings), `DeleteEmailIdentity` | Full | Amended 2026-11-13: the GET binding of `ListEmailIdentities` is routed (11.6 item 4); until then the operation was Partial |
| v2 `GetAccount` | Partial | `ProductionAccessEnabled and SendQuota from understudy state; SendingEnabled from the account sending setting; EnforcementStatus HEALTHY; DedicatedIpAutoWarmupEnabled true and SuppressedReasons BOUNCE and COMPLAINT, the recorded defaults (SES-15), which nothing changes; no VDM, pricing plan or account details`. Amended 2026-11-03 after SES-15 (6.3); amended 2026-11-13: `SendingEnabled` follows `UpdateAccountSendingEnabled` |
| v1 `GetAccountSendingEnabled`, `UpdateAccountSendingEnabled` | Full | Amended 2026-11-13 (second slice). While sending is disabled every v1 and v2 send fails at its place in the check order (6.4, `ses.send.check-order`), v1 with `AccountSendingPausedException` and v2 with `SendingPausedException`; the text is inferred (2) |
| v2 `CreateEmailTemplate`, `GetEmailTemplate`, `UpdateEmailTemplate`, `DeleteEmailTemplate`, `ListEmailTemplates` | Full | |
| v2 `TagResource`, `UntagResource`, `ListTagsForResource` | Partial | `identity, template and configuration-set ARNs; an ARN with an empty account field names the caller's account, as Terraform sends an identity's under skip_requesting_account_id (what AWS answers is unrecorded)`. Amended 2026-10-30, when the v2 template operations landed: template ARNs are tagged, and the empty-account clause keeps the operations Partial. Amended 2026-10-30: `aws_sesv2_email_identity` builds the identity ARN from the provider's account, which is empty under `skip_requesting_account_id`, the setting `conformance/terraform/provider.tf` needs at an IP endpoint (apigateway-http.md 13.6); run against understudy built on 2026-10-30 with provider 6.68.0, every read failed `ListTagsForResource` on `arn:aws:ses:us-east-1::identity/<name>` until the empty account was read as the caller's |

The v2 email templates and `VerifyEmailAddress`, `ListVerifiedEmailAddresses`, `DeleteVerifiedEmailAddress` have landed (amended 2026-10-30; they were unbound (501) until their stage); v2 `Template` content names a stored template of either API (switch `ses.store.shared-v1-v2`). Configuration sets were not in the first slice: `ConfigurationSetName` on a send or on `CreateEmailIdentity`, and the raw `X-SES-CONFIGURATION-SET` header, answered NotImplemented naming the member or header. Since the configuration-set operations landed (amended 2026-11-13, second slice below), a send's `ConfigurationSetName` (v1 Simple, Raw and Templated; v2 every content kind) and the raw header name a stored set: a missing one is refused before the sender (6.4), an existing one is recorded on the message and its ARN touched (11.2); the member wins when both are given (inferred). `CreateEmailIdentity`'s `ConfigurationSetName` is accepted (amended 2026-11-13, identity default set): it must name an existing set and `GetEmailIdentity` returns it. These still answer NotImplemented naming themselves: the sending-authorization members `SourceArn`, `FromArn`, `ReturnPathArn`, `FromEmailAddressIdentityArn`, `FeedbackForwardingEmailAddressIdentityArn` and the raw `X-SES-SOURCE-ARN`, `X-SES-FROM-ARN`, `X-SES-RETURN-PATH-ARN` headers, and v2 `ConfigurationOverrides` and `EndpointId`. A SigV4A-signed request, which is what the SDKs send with `EndpointId`, never reaches SES: it answers sesv2's unknown operation at the edge (amended 2026-10-30; see the v2 `SendEmail` row). v2 `FeedbackForwardingEmailAddress` is sender-checked as `ReturnPath` and recorded as `returnPath` (inferred: both name where bounces and complaints go, and 6.1 names Return-Path).

Second slice. Landed (amended 2026-11-13): v1 `CreateConfigurationSet`, `DeleteConfigurationSet`, `DescribeConfigurationSet`, `ListConfigurationSets` and v2 `CreateConfigurationSet`, `GetConfigurationSet`, `DeleteConfigurationSet`, `ListConfigurationSets` (both bindings) as StoredOnly with `stored and checked by name on sends; no event destinations, tracking, reputation, delivery or suppression options take effect`, over one store per account and Region (switch `ses.store.shared-v1-v2`), at most 10,000 sets. v2 `GetConfigurationSet` echoes the option members `CreateConfigurationSet` was given, and v1 `DescribeConfigurationSet` answers what v1 has of them; whether AWS answers default options for a set created without them is unrecorded. The name rules (8), the duplicate and limit answers, and the v2 not-found text are inferred. Deferred to a later item and unbound (501) until then: v2 `PutEmailIdentityConfigurationSetAttributes` Full (it selects the default set recorded on sends); v2 `PutEmailIdentityDkimSigningAttributes` StoredOnly `stored; DKIM status never changes on its own`. v1 `GetAccountSendingEnabled` and `UpdateAccountSendingEnabled` Full landed afterwards (amended 2026-11-13): they gate sends with `AccountSendingPausedException`. The `aws_sesv2_configuration_set` and `aws_ses_configuration_set` reads are traced in 9.5.

Unbound (501): `GetSendStatistics` (it reports delivery attempts, bounces and complaints that journal-only sending cannot have), `SendBulkTemplatedEmail`, `SendBulkEmail`, `SendCustomVerificationEmail` and custom verification templates, `TestRenderTemplate`/`TestRenderEmailTemplate`, event destinations, the identity notification setters (`SetIdentityNotificationTopic`, `SetIdentityFeedbackForwardingEnabled`, `SetIdentityHeadersInNotificationsEnabled`), receipt rules and filters (inbound mail), DKIM operations (`VerifyDomainDkim`, `GetIdentityDkimAttributes`, `SetIdentityDkimEnabled`), MAIL FROM, identity policies and sending authorization, suppression lists, contact lists, dedicated IPs, VDM, deliverability, export and import jobs, tenants, multi-region endpoints.

### 11.2 Journal-only: what is recorded and how tests read it

- An accepted send records one sent message in SES state, keyed by `MessageId`, per account and Region: operation and API (`ses` or `sesv2`), request id, emulator acceptance time, `Source`/`FromEmailAddress` as given, the parsed sender addresses, `ReplyTo`, `ReturnPath`, To, Cc, Bcc, the envelope recipients the sandbox check used, subject and text and HTML bodies with charsets (Simple), v2 `Headers` and `Attachments` (name, content type, base64 content), the raw MIME bytes (Raw), template name, ARN or inline content plus `TemplateData` and the rendered parts or the render gap (Template), configuration set, tags, and the mailbox simulator scenario per recipient when one applies. Simple content is recorded as fields, not as a MIME message SES never showed: AWS's assembled bytes are not known.
- State, not journal: the journal stores every input as its generated `Redact()` (`internal/kernel/doc.go`; there is no `journal.bodies` key), evicts from a bounded ring, and snapshots omit it unless `--include-journal` ([ARCHITECTURE.md](../ARCHITECTURE.md) 10). The pinned models mark no send content sensitive, so both generated `SendEmailInput.Redact()` would return their input unchanged (`internal/api/sesapi/redact_gen.go`, `internal/api/sesv2api/redact_gen.go`); overlay `smithy.api#sensitive` traits on the content shapes (v1 `SendEmailRequest$Message`, `RawMessage$Data`, `SendTemplatedEmailRequest$TemplateData`; v2 `Message$Subject`, `Message$Body`, `Attachment$RawContent`, `RawMessage$Data`, `Template$TemplateContent`, `Template$TemplateData`) keep subjects, bodies, attachments, raw MIME and template data out of the journal. Tests assert on bodies, so the messages live in SES state, bounded (10,000 per account and Region, oldest evicted, eviction counted in the listing), exported in snapshots and cleared by `understudy reset --service ses`.
- Read path: `GET /_understudy/v1/ses/messages` with filters `account`, `region`, `messageId`, `from`, `to` (any recipient), `since` (emulator time), `limit` and a cursor, oldest first; `DELETE /_understudy/v1/ses/messages` with the same filters; `admin.Client.SESMessages` and `admin.Client.ClearSESMessages`; CLI `understudy ses messages [--to ADDR] [--from ADDR] [--message-id ID] [--follow]`. Correlation: each record carries the request id, so `understudy journal --request-id` finds the call.
- The journal keeps its normal `APICall` event per send, touching the sender identity ARN and, for a send naming one, the configuration set ARN (amended 2026-11-13, when configuration sets were bound); identity verification transitions are `StateChange` events (`Pending` to `Success` or `Failed`) on the identity ARN.
- Message ids, domain verification tokens and DKIM tokens are new `internal/ids` kinds, seeded under `--seed` ([ADR 0018](../adr/0018-ids-and-determinism.md)).

### 11.3 Verification and sandbox controls

- Identities start `Pending` / `PENDING`, as on AWS (5.2). Two explicit ways complete verification (items 1 and 3; item 2 was not approved), each journaled as a `StateChange`:
  1. The verification email for an address identity is itself a recorded sent message, subject `Amazon Web Services - Email Address Verification Request in region <RegionName>` (5.2), whose body carries a link `/_understudy/ses/VerificationLink?token=<token>` (unversioned and AWS-visible, as the SNS confirm links are; edge rule 1 names the raw operation after `/_understudy/<service>/`, as `snsLink` in `internal/edge/claim.go` does for SNS). Opening it verifies, mirroring the owner's click. It works for 24 hours of emulator time.
  2. Not built: `POST /_understudy/v1/ses/identities/{identity}/verification` and CLI `understudy ses verify IDENTITY [--status S]` were not approved (ADR 0017 amendment, 2026-10-26; amended here 2026-10-30). A domain, which has no email to click, verifies only through `ses.verifiedIdentities` (item 3).
  3. A file key `ses.verifiedIdentities`: a list of exact addresses, domains and `*@domain` patterns verified at creation, so Terraform's `aws_ses_domain_identity_verification` (9.2) completes. Configured identities are a statement by the user that they own them; the guide says so.
- Expiry on the emulator clock: `Pending` email identities become `Failed` 24 hours after the verification email, domains 72 hours after creation (5.2; switch `ses.verification.expiry`).
- Sandbox: each account and Region starts in the sandbox (6.1). Production access comes from the file key `ses.productionAccess` (default false; a list of `{account, region}` or `true` for all) and, in a later stage, from the admin endpoint `PUT /_understudy/v1/ses/account` `{"account", "region", "productionAccess": bool}`. Account sending starts enabled per account and Region, and `UpdateAccountSendingEnabled` pauses it (amended 2026-11-13). v2 `PutAccountDetails` stays unbound: on AWS it only files a request for human review (request-production-access).
- Sender check on every send, sandbox or not: `Source`/`FromEmailAddress`, the raw `From` and `Sender` headers, and `ReturnPath` or the raw `Return-Path` must each be a verified address (case-sensitive, labels stripped) or be in a verified domain or a subdomain of one (case-insensitive) (5.1). In the sandbox, each envelope recipient must pass the same test or be a mailbox simulator address (6.1, 6.2).

### 11.4 Fidelity switches

Nine switches (`fidelity.Switch`), each asserted by a test that fails when its value flips:

| Name | Default | Label | Ground | Record |
|---|---|---|---|---|
| `ses.store.shared-v1-v2` | `shared`: one identity, template and configuration-set store for both APIs | aws-recorded for identities and templates (SES-12); configuration sets inferred | 2.3 | SES-12 |
| `ses.message-id.format` | `01` + region code + 12 hex digits of emulator-clock epoch ms + `-` + seeded UUIDv4 + `-000000`; codes us-east-1 `00`, us-west-2 `01`, eu-west-1 `02`, any other Region `00` | inferred (SES-07 n/a, 12.3) | 4.7 | SES-07 |
| `ses.error.unverified.text` | `Email address is not verified. The following identities failed the check in region <REGION>: <ids>`, Region upper case, identities as written in the request (aws-recorded, SES-01), each once, in Java `HashSet` iteration order of senders then recipients added in request order, joined by `, ` (amended 2026-11-03 from senders first, which SES-03 contradicted) | inferred from SES-03, whose two lists it reproduces; the replay of SES-03 step 02 settles it | 6.1 | SES-01, SES-03 |
| `ses.verification.unknown-identity` | omitted from `VerificationAttributes` | aws-recorded (SES-08) | 5.3 | SES-08 |
| `ses.raw.envelope` | `Destinations` when non-empty, else `To`, `Cc`, `Bcc` headers | inferred (SES-20 steps 01, 02, 04 n/a, 12.3) | 4.2 | SES-20 |
| `ses.condition.api-version-v1` | `ses:ApiVersion` `"1"` on every v1 operation | inferred (SES-31 unrecorded, 12.2) | [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 12.5 | SES-31 |
| `ses.condition.address-form` | `ses:FromAddress` and `ses:Recipients` of a `Name <address>` parameter are the address between the angle brackets, case, `+label` and quotes as written; `ses:Recipients` are `To`, `Cc`, `Bcc`, not `ReplyToAddresses` | inferred (SES-31 unrecorded, 12.2) | [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 12.5 | SES-31 |
| `ses.denial.identity` | v1 `AccessDenied`, Type `Sender`, 403; v2 `AccessDeniedException` in `x-amzn-ErrorType`, 403, body `{"Message": "<text>"}`; a send's text `User '<principal arn>' is not authorized to perform '<action>' on resource '<arn>'`, the ARN the sender's identity or the configuration set the send names, every other action's the IAM grammar (amended 2026-12-28: the configuration set) | inferred only for what no capture covers, which follows the same text: v1 `SendRawEmail`, v1 `SendTemplatedEmail`, the explicit-deny form and a denial on a configuration set (SES-34); SES-28 recorded v1 and v2 `SendEmail` and v2 Raw content (below), IAM-ENF-38 and IAM-ENF-39 the IAM grammar of a non-send action | IS 12.3 | SES-28 |
| `ses.authorize.configuration-set` | a send that names a configuration set, by `ConfigurationSetName` or a raw message's `X-SES-CONFIGURATION-SET` header, is authorized on its sender's identity and then on the set; an identity's default configuration set, a template and, in the sandbox, a recipient's identity are not authorized (added 2026-12-28) | inferred (SES-34 unrecorded, 12.2): the set is a resource of the send actions (aws-doc); AWS's guide says the default set is checked too, a re:Post answer that it is not, and the guide that recipient identities are checked in the sandbox | [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 10.6 | SES-34 |

SES-28 (recorded 2026-11-03, a role session holding no permissions): v1 `SendEmail`, through the CLI and raw, is 403 `AccessDenied`, `Sender`, `Content-Type: text/xml`, the SES namespace, no `x-amzn-query-error` header, message `User 'arn:aws:sts::123456789012:assumed-role/us1103-enf-none/enf' is not authorized to perform 'ses:SendEmail' on resource 'arn:aws:ses:us-east-2:123456789012:identity/us1103-me@example.com'`: values in single quotes, no colons after `User` and `perform`, no "because" clause, and the resource is the sender's identity. v2 `SendEmail` is 403, `x-amzn-ErrorType: AccessDeniedException`, `Content-Type: application/json`, body `{"Message":"<the same text>"}`, the key `Message` with a capital M. v2 with `Content.Raw` is authorized as `ses:SendRawEmail` on the identity of the raw `From` header. understudy sends this text for the send actions, under `Message` on v2, and authorizes v2 Raw content as `ses:SendRawEmail` (`kernel.WithPrimaryAction`).

Chosen without a switch: each is an exported constant, or an ordered table, in `internal/service/ses` whose comment names its UNVERIFIED case, and tests read the constant rather than a literal. Recording one of these cases means searching the code for its id, since `coverage-check` cannot flag them:

| Name | Value | Label | Ground | Record |
|---|---|---|---|---|
| `ses.tags.max-length` | 256 for names and values (amended 2026-11-03 from 255); longer answers the recorded "cannot exceed 255 characters" text | 256 passing is aws-recorded (SES-16); 257 refused is inferred from the model's "256 or fewer" | 4.5 | SES-16 |
| `ses.tags.ses-prefix` | only `ses:feedback-id-a` and `ses:feedback-id-b`; other `ses:` names fail the charset rule | aws-recorded for `ses:feedback-id-c` and `ses:custom` (SES-16) | 4.5 | SES-16 |
| `ses.verification.expiry` | email `Failed` exactly 24 h after the verification email, domain exactly 72 h after creation | aws-doc for the 24 h and 72 h; inferred that the change is exact | 5.2 | SES-27 |
| `ses.simulator.addresses` | the five documented local parts, optional `+label`, local part exact, domain case-insensitive; other `simulator.amazonses.com` addresses are ordinary recipients | inferred | 6.2 | SES-19 |
| `ses.sandbox.recipient-labels` | a labeled recipient passes when the unlabeled address is verified | inferred | 5.1 | SES-19 |
| `ses.quota.send-rate` | `not-enforced` | inferred | 6.3 | SES-21 |
| `ses.quota.production` | `Max24HourSend` -1, `MaxSendRate` 14 | inferred | 6.3 | SES-26 |
| `ses.send.check-order` | model validation, NotImplemented members, tags, addresses, recipient count, configuration set, account sending paused, sender, sandbox recipients, daily quota | inferred (tags before sender: third-party-recorded and SES-16; a configuration set before the sender: SES-17 step 02, whose replay matches since configuration sets were bound, amended 2026-11-13; the account sending step, after the configuration set and before the sender, is inferred, 6.4, amended 2026-11-13) | 6.4 | SES-17 |
| `ses.dkim.hosted-zone` | `dkim.<region>.amazonses.com` in 17 Regions, `dkim.amazonses.com` in every other; none for a Bring Your Own DKIM or v1-created domain | aws-recorded for us-east-2 (SES-13); aws-doc for the other Regions; the two kinds without a zone UNVERIFIED (amended 2026-12-26) | 5.4 | SES-32 |
| `ses.dkim.key-length` | the length asked for is the next one; the current one is the length given at creation, 2048 by default; the documented refusals of a change are not enforced | provider for the next length; inferred for the current one (amended 2026-12-26) | 5.4 | SES-32 |
| `ses.list.paging` | a `NextToken` is understudy's own, opaque, and names the listing and the key of the next page's first item, so a listing never repeats an item or skips one present throughout while others are created or deleted between pages; identities page by name (descending, ascending under a v2 `Filter`), templates and configuration sets by a stored creation sequence, so they list in creation order; a token the listing did not issue answers v1 `InvalidParameterValue` and v2 `BadRequestException`, `NextToken "<token>" was not returned by <Operation>` (added 2026-12-28; until then the token was the next item's position, so a deletion between pages skipped an item, and every listing read a token of any of the six as a position and served the page at it: a token another listing or the other API issued, and a position token of that form, were answered 200 and are refused since; text that is no token was refused then as now) | inferred: the no-skip rule is understudy's own (`internal/paging`); the identity order is from the one page SES-14 recorded; the order of templates and configuration sets, and the refusal, are UNVERIFIED | 5.3 | SES-35 |

Overlay entries rather than switches: the v1 `QueryErrorEnvelope` `{Namespace: true, Detail: false}` (aws-recorded, 3.1, SES-01; the replay of SES-01 step 01 settles it); throttle error v1 `Throttling` (aws-doc, status 400 inferred, SES-21) and v2 `TooManyRequestsException` 429 (model); validation identities v1 `InvalidParameterValue` 400 and v2 `BadRequestException` 400; `MailFromAttributes` `MailFromDomain` and `MailFromDomainStatus` optional in output (aws-recorded, 5.4, SES-13).

### 11.5 Limits and validation texts

- Recorded texts, exact after XML decoding (the snapshots are SDK-parsed): the nine tag messages (4.5); `Configuration set <NAME> does not exist.`, brackets literal, for configuration-set operations (8). Recorded values: sandbox quota 200 and 1 (6.3), spelled `200.0` and `1.0` on v1 and v2 (SES-15).
- Recorded 2026-11-03, each in the section named: the unverified-identity text and order (6.1, SES-01, SES-03); an empty `Source` and `VerifyEmailIdentity`'s invalid address (4.6, SES-04); more than 100 identities (5.3, SES-08); the v2 identity texts (5.4, SES-11); the subject-only template and the missing template (7, SES-18); a raw message without `From` (4.2, SES-20); a v2 send without `FromEmailAddress` (4.4, SES-23); `ListIdentities` `MaxItems` 0 or 1001, `Value <n> for parameter MaxItems is invalid. MaxItems must be between 1 and 1000.`, `InvalidParameterValue`, `Sender`, 400, the same through the CLI and raw (SES-29); the oversized template (7, SES-29).
- Documented limits to enforce: 50 recipients per message across To, Cc, Bcc (4.1); at least one recipient; message size 10 MB on v1 and 40 MB on v2, after base64 (2.2, [quotas][d-quotas]); raw lines up to 1,000 characters and 500 MIME parts (4.2); `TemplateData` up to 262,144 (model); 15 v2 headers with their patterns (4.4); 10,000 identities, 20,000 templates, 10,000 configuration sets per Region; template 500 KB; `GetIdentityVerificationAttributes` up to 100 identities; `ListIdentities` `MaxItems` 1 to 1000, `ListEmailIdentities` `PageSize` 0 to 1000.
- Texts to use until recorded, each behind its switch or recording: `Daily message quota exceeded.` (boto-era wording, 4.6) with Code `Throttling` (inferred from the rate case, 3.3; UNVERIFIED, SES-22); for a send's invalid addresses other than an empty one, Code `InvalidParameterValue` (inferred) with the boto-era wording (`Illegal address`, `Domain ends with dot.`, `Local address contains control or whitespace`) and `Missing final '@domain'` (4.6, SES-04's address loop).

### 11.6 Registry, edge and codegen

1. Done: both models are vendored, and `internal/cmd/vendor/reference.go` maps `ses` and `sesv2` to IAM prefix `ses` (2.1).
2. Registry: settled by [ADR 0019](../adr/0019-shared-signing-names.md). `BySigningName` returns the name's services in registration order, and an awsQuery plus REST pair is always accepted; `ses` is wired before `sesv2` (3.4).
3. Edge: rule 7 claims v1 by `(Action, 2010-12-01)`; rule 8 tries `sesv2`'s route table, and a request signed for `ses` that neither claims is `sesv2`'s unknown operation (ADR 0019). As SES-24 recorded (3.1, 3.2), an unknown v1 `Action` is `InvalidAction` in the `AWSFault/2005-15-09` namespace, and an unknown v2 path is Coral's 404 `<UnknownOperationException/>`. Built: the overlays set `dev.understudy#unknownOperationAnswer` (`awsFault` for `ses`, `notFound` for `sesv2`), and the edge answers in that form (`internal/edge/unclaimed.go`).
4. Extra routes for `sesv2`: `GET /v2/email/identities` (query `NextToken`, `PageSize`) to `ListEmailIdentities` and `GET /v2/email/configuration-sets` (query `NextToken`, `PageSize`, the members [a877f97][m2-old] binds) to `ListConfigurationSets`, with the 3.2 history as evidence. `POST /v2/email/identities` stays `CreateEmailIdentity`. Built: the `additionalRoutes` entries of `codegen/services/sesv2.json` ([ARCHITECTURE.md](../ARCHITECTURE.md) 5.3), a service config input rather than an overlay trait (amended 2026-11-13).
5. Address parsing with `net/mail` for the RFC 5322 mailbox forms; AWS's parser behaves like Jakarta Mail (4.6), so differences are expected and SES-04 decides the texts. MIME parsing of raw messages with `net/mail` and `mime/multipart` (stdlib, ADR 0016).
6. Template rendering: substitution of `{{name}}` and dotted paths from `TemplateData`; any other Handlebars construct records a render gap rather than a guess (7). A full Handlebars engine is a dependency question for ADR 0016, not this item.

### 11.7 Terraform

- `aws_ses_email_identity`: apply and an empty second plan need `VerifyEmailIdentity`, `GetIdentityVerificationAttributes` keyed by the exact request string, and `DeleteIdentity`; its data source needs `GetIdentityNotificationAttributes` keyed the same way (9.1).
- `aws_ses_domain_identity`: a token minted once and returned unchanged on every read (9.2).
- `aws_ses_domain_identity_verification`: completes only for a domain in `ses.verifiedIdentities` or verified through the admin API during apply; otherwise it waits its 45-minute timeout. The guide must say so.
- `aws_sesv2_email_identity`: the 5.4 attribute values, stable DKIM tokens, `next_signing_key_length` read back as set (without it every plan after an apply with `RSA_1024_BIT` shows a change, amended 2026-12-26), `ListTagsForResource` on the identity ARN, and `NotFoundException` after delete (9.3). With `configuration_set_name` it needs the identity default set (11.1 second slice), which has landed.
- `aws_ses_configuration_set` and `aws_sesv2_configuration_set`: the set's name echoed, no option member answered for a set created without one, each API's not-found error after delete, and the v2 tags through `ListTagsForResource` on the `configuration-set/` ARN, also with an empty account (9.5). Only the v1 name (a replacement) and the v2 tags can change without the unbound option setters; `conformance/terraform/ses.tf` changes those (amended 2026-11-13).
- `aws_ses_template`: byte-exact parts, unset parts omitted (9.4).
- No provider-side wall-clock waits apart from the domain verification poller.

### 11.8 Never fake

- No SMTP and no outbound connection of any kind ([ADR 0015](../adr/0015-cross-service-delivery.md) keeps runtime network access closed).
- No `Delivery`, `Bounce`, `Complaint`, `Reject` or `DeliveryDelay` event, no `smtpResponse`, no suppression-list entry, no bounce notification for the simulator addresses: nothing was delivered. `GetSendStatistics` stays unbound for the same reason.
- Verification never completes on its own: no DNS lookup, no timer to `Success`, no automatic `Success` outside `ses.verifiedIdentities`.
- No synthesized MIME for Simple messages and no rewritten raw bytes presented as what SES sent.
- No rendered output for template constructs outside the supported subset.
- Quotas count what was accepted, and the sandbox check runs unless production access is configured.

## 12. Recording queue

Agents never run these. A maintainer runs them in the recording-kit shell ([recording-kit.md](../recording-kit.md) sections 1 and 2: `$P`, `$R`, `$A`, `rec`, `recurl`). Captures go to `$REC/SES-NN/`. Unless a step says otherwise, sends fail before acceptance, so they cost nothing ([troubleshoot-error-messages][d-err]); accepted sends go to the mailbox simulator at USD 0.10 per 1,000 ([pricing][d-price]). If the account is a free-plan project and an SES call returns an explicit deny from a service control policy, mark the step `n/a (free-plan SCP)`.

### 12.1 Setup and shared teardown

```sh
export M=<an address whose inbox you can read>   # the one verified sender
q() {  # q <item>/<step> <Action> [Key=Value ...]: a raw SES v1 Query call
  local out=$1 action=$2; shift 2
  local args=(--data-urlencode "Action=$action" --data-urlencode "Version=2010-12-01")
  for kv in "$@"; do args+=(--data-urlencode "$kv"); done
  SVC=ses recurl "$out" -H 'Content-Type: application/x-www-form-urlencoded' "${args[@]}" "https://email.$R.amazonaws.com/"
}
v2() {  # v2 <item>/<step> <METHOD> <path> [json]: a raw SES v2 call
  local body=(); [ -n "${4:-}" ] && body=(-H 'Content-Type: application/json' -d "$4")
  SVC=ses recurl "$1" -X "$2" "${body[@]}" "https://email.$R.amazonaws.com$3"
}
MSG='Subject={Data=s},Body={Text={Data=b}}'
b64() { base64 < "$1" | tr -d '\n'; }   # one-line base64 of a file, on Linux and macOS
rec SES-00/01-verify-me aws ses verify-email-identity --email-address "$M"
# open the link in the email "Amazon Web Services - Email Address Verification Request in region ...", then:
rec SES-00/02-me-verified aws ses get-identity-verification-attributes --identities "$M"   # expect Success
```

Shared teardown, after the last case:

```sh
for i in $(aws ses list-identities --query "Identities[?contains(@, '$P')]" --output text); do aws ses delete-identity --identity "$i"; done
for t in $(aws ses list-templates --query "TemplatesMetadata[?starts_with(Name, '$P')].Name" --output text); do aws ses delete-template --template-name "$t"; done
aws ses delete-identity --identity "$M"   # optional: keep it for the next session
```

### 12.2 Cases

**SES-01: v1 unverified-sender error bytes.** Settles 3.1 (envelope, `xmlns`, `Detail`), 6.1 (Region case, identity list), switch `ses.error.unverified.text`, overlay `QueryErrorEnvelope`. Expected: Code `MessageRejected`, 400, text of 6.1.

```sh
rec SES-01/01-cli aws ses send-email --from "$P-nobody@example.com" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG"
q SES-01/02-raw SendEmail "Source=Nobody <$P-nobody@example.com>" Destination.ToAddresses.member.1=success@simulator.amazonses.com Message.Subject.Data=s Message.Body.Text.Data=b
```
Cost 0, 3 min. Teardown: none.

**SES-02: v2 unverified-sender error bytes.** Settles 3.2 (error header and body), the v2 side of `ses.error.unverified.text`.

```sh
rec SES-02/01-cli aws sesv2 send-email --from-email-address "$P-nobody@example.com" --destination ToAddresses=success@simulator.amazonses.com --content "Simple={$MSG}"
v2 SES-02/02-raw POST /v2/email/outbound-emails "{\"FromEmailAddress\":\"$P-nobody@example.com\",\"Destination\":{\"ToAddresses\":[\"success@simulator.amazonses.com\"]},\"Content\":{\"Simple\":{\"Subject\":{\"Data\":\"s\"},\"Body\":{\"Text\":{\"Data\":\"b\"}}}}}"
```
Cost 0, 3 min. Teardown: none.

**SES-03: which identities the sandbox error lists.** Settles 6.1 and the order part of `ses.error.unverified.text`. Needs the account in the sandbox (step 00 records `ProductionAccessEnabled` false). Steps 01 and 04 send from `$M` and need it verified (12.4).

```sh
v2 SES-03/00-sandbox GET /v2/email/account
rec SES-03/01-rcpt-only aws ses send-email --from "$M" --destination "ToAddresses=$P-r1@example.com,$P-r2@example.com" --message "$MSG"
rec SES-03/02-both aws ses send-email --from "$P-nobody@example.com" --destination "ToAddresses=$P-r1@example.com,CcAddresses=$P-r2@example.com" --return-path "$P-rp@example.com" --message "$MSG"
rec SES-03/03-v2-both aws sesv2 send-email --from-email-address "$P-nobody@example.com" --destination "ToAddresses=$P-r1@example.com" --content "Simple={$MSG}"
rec SES-03/04-reply-to aws ses send-email --from "$M" --destination ToAddresses=success@simulator.amazonses.com --reply-to-addresses "$P-rt@example.com" --message "$MSG"
to=(); i=0
for a in "$P-r1@example.com" "$P-r2@example.com" "$P-r3@example.com" "$P-r4@example.com" "$P-r5@example.com" "$P-r6@example.com" \
         "$P-r7@example.com" "$P-r8@example.com" "$P-r9@example.com" "$P-r10@example.com" "$P-R1@example.com" "R Two <$P-r2@example.com>" "$P-r11@example.com"; do
  i=$((i+1)); to+=("Destination.ToAddresses.member.$i=$a")
done
q SES-03/05-fourteen SendEmail "Source=$P-nobody@example.com" "${to[@]}" Message.Subject.Data=s Message.Body.Text.Data=b
to=(); for i in $(seq 1 30); do to+=("Destination.ToAddresses.member.$i=$P-m$i@example.com"); done
q SES-03/06-thirty-one SendEmail "Source=$P-nobody@example.com" "${to[@]}" Message.Subject.Data=s Message.Body.Text.Data=b
```
Step 4 settles whether an unverified Reply-To is checked (section 10). Steps 05 and 06 (added after 2026-11-03) settle the order behind `ses.error.unverified.text` past 12 identities, where the inferred `HashSet` has 32 buckets or more (6.1): step 05 sends 14 unverified strings, the sender first, including `$P-R1` beside `$P-r1` (does the check fold case and list one, or list both?) and `R Two <$P-r2@...>` beside the bare `$P-r2` (one entry or two, and written how?); step 06 sends 31, which may also show the ellipsis 6.1 quotes for a list SES cannot show in full. In `notes.md`, write each step's strings in request order and the order the message lists them, then the iteration order of a `java.util.HashSet<String>` built in `jshell` by adding the same strings one at a time (sender first, then recipients in request order; strings sharing a bucket keep their insertion order, so where the lists differ only there, try the recipients first too). A match on both steps marks the `HashSet` inference of 6.1 recorded; a mismatch is a finding for the switch. Cost 0 (both rejected), 3 min.

Cost at most USD 0.0001 (step 4, if accepted), 6 min. Teardown: none.

**SES-04: invalid address texts.** Settles 4.6 and 11.5 address texts.

```sh
for a in 'not-an-email' 'a b@example.com' 'user@example..com' 'user@example.com.' "$(printf '\303\274ser@example.com')"; do
  n=$(printf %s "$a" | tr -c 'a-z' _); rec "SES-04/v1-to-$n" aws ses send-email --from "$M" --destination "ToAddresses=$a" --message "$MSG"
  rec "SES-04/v2-to-$n" aws sesv2 send-email --from-email-address "$M" --destination "ToAddresses=$a" --content "Simple={$MSG}"
done
q SES-04/v1-empty-source SendEmail Source= Destination.ToAddresses.member.1=success@simulator.amazonses.com Message.Subject.Data=s Message.Body.Text.Data=b
rec SES-04/v1-verify-bad aws ses verify-email-identity --email-address not-an-email
```
Cost 0 (all rejected; if one is accepted, USD 0.0001), 10 min. Teardown: none.

**SES-05: no recipients, empty body.** Settles 4.1 and 4.6 (no recipients) and the empty-`Body` question.

```sh
q SES-05/01-v1-none SendEmail "Source=$M" Message.Subject.Data=s Message.Body.Text.Data=b
rec SES-05/02-v2-none aws sesv2 send-email --from-email-address "$M" --content "Simple={$MSG}"
q SES-05/03-v1-empty-body SendEmail "Source=$M" Destination.ToAddresses.member.1=success@simulator.amazonses.com Message.Subject.Data=s
```
Cost at most USD 0.0001, 3 min. Teardown: none.

**SES-06: 51 recipients.** Settles the 50-recipient text (4.1).

```sh
to=$(seq -f "success+%g@simulator.amazonses.com" 1 51 | paste -sd, -)
rec SES-06/01-v1-51 aws ses send-email --from "$M" --destination "ToAddresses=$to" --message "$MSG"
rec SES-06/02-v2-51 aws sesv2 send-email --from-email-address "$M" --destination "ToAddresses=$to" --content "Simple={$MSG}"
```
Cost 0 if rejected, USD 0.0102 if both are accepted; 3 min. Teardown: none.

**SES-07: MessageId format.** Settles 4.7 and switch `ses.message-id.format`. Compare the first 16 hex digits with the response `Date` header, for each API.

```sh
rec SES-07/01-v1 aws ses send-email --from "$M" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG"
printf 'From: %s\nTo: success@simulator.amazonses.com\nSubject: raw\n\nbody\n' "$M" > "$REC/raw.eml"
rec SES-07/02-v1-raw aws ses send-raw-email --raw-message "{\"Data\":\"$(b64 "$REC/raw.eml")\"}"
rec SES-07/03-v2 aws sesv2 send-email --from-email-address "$M" --destination ToAddresses=success@simulator.amazonses.com --content "Simple={$MSG}"
```
Cost USD 0.0003, 5 min. Teardown: none.

**SES-08: GetIdentityVerificationAttributes edges.** Settles 5.3 and switch `ses.verification.unknown-identity`.

```sh
rec SES-08/01-mixed aws ses get-identity-verification-attributes --identities "$M" "$P-unknown@example.com" "$P-unknown.example.com"
rec SES-08/02-101 aws ses get-identity-verification-attributes --identities $(seq -f "$P-x%g@example.com" 1 101)
q SES-08/03-notif-raw GetIdentityNotificationAttributes "Identities.member.1=$M" "Identities.member.2=$P-unknown@example.com"
```

Also settles 9.1 (notification attributes of an identity with no topics, and of an unknown identity).
Cost 0, 3 min. Teardown: none.

**SES-09: VerifyEmailIdentity repeats and the legacy list.** Settles 5.3 (repeat behavior, `ListVerifiedEmailAddresses`). Run last among the sending cases, because step 3 may set `$M` back to `Pending` until you click again.

```sh
rec SES-09/01-new aws ses verify-email-identity --email-address "$P-pending@example.com"
rec SES-09/02-again aws ses verify-email-identity --email-address "$P-pending@example.com"
rec SES-09/03-verified-again aws ses verify-email-identity --email-address "$M"
rec SES-09/04-attrs aws ses get-identity-verification-attributes --identities "$M" "$P-pending@example.com"
rec SES-09/05-legacy-list aws ses list-verified-email-addresses
```
Cost 0, 5 min (plus clicking the new link for `$M` if step 4 shows `Pending`). Teardown: shared.

**SES-10: domain token stability.** Settles 5.3 (token repeat), 9.2.

```sh
rec SES-10/01-verify aws ses verify-domain-identity --domain "$P.example.com"
rec SES-10/02-again aws ses verify-domain-identity --domain "$P.example.com"
rec SES-10/03-attrs aws ses get-identity-verification-attributes --identities "$P.example.com"
```
Cost 0, 2 min. Teardown: shared.

**SES-11: missing and duplicate identities.** Settles 5.3 (`DeleteIdentity` unknown) and 5.4 (v2 texts, and the `CreateEmailIdentity` response for an address in step 4).

```sh
rec SES-11/01-v1-delete-unknown aws ses delete-identity --identity "$P-never@example.com"
rec SES-11/02-v2-get-unknown aws sesv2 get-email-identity --email-identity "$P-never@example.com"
rec SES-11/03-v2-delete-unknown aws sesv2 delete-email-identity --email-identity "$P-never@example.com"
rec SES-11/04-v2-create aws sesv2 create-email-identity --email-identity "$P-dup@example.com"
rec SES-11/05-v2-create-again aws sesv2 create-email-identity --email-identity "$P-dup@example.com"
```
Cost 0, 3 min. Teardown: shared.

**SES-12: one store or two.** Settles 2.3, 7 and switch `ses.store.shared-v1-v2`.

```sh
rec SES-12/01-v1-create aws ses verify-email-identity --email-address "$P-v1@example.com"
rec SES-12/02-v2-read aws sesv2 get-email-identity --email-identity "$P-v1@example.com"
rec SES-12/03-v2-create aws sesv2 create-email-identity --email-identity "$P-v2@example.com"
rec SES-12/04-v1-read aws ses get-identity-verification-attributes --identities "$P-v2@example.com"
rec SES-12/05-v1-tmpl aws ses create-template --template "TemplateName=$P-t1,SubjectPart=s,TextPart=t"
rec SES-12/06-v2-tmpl-read aws sesv2 get-email-template --template-name "$P-t1"
rec SES-12/07-v2-tmpl aws sesv2 create-email-template --template-name "$P-t2" --template-content 'Subject=s,Text=t'
rec SES-12/08-v1-tmpl-read aws ses get-template --template-name "$P-t2"
```
Cost 0, 5 min. Teardown: shared, plus `aws sesv2 delete-email-template --template-name "$P-t2"` if the v1 listing does not show it.

**SES-13: GetEmailIdentity raw JSON.** Settles 5.4 (absent versus empty members) and 9.3.

```sh
v2 SES-13/01-email GET "/v2/email/identities/$P-v2@example.com"
rec SES-13/02-domain-create aws sesv2 create-email-identity --email-identity "$P.example.org"
v2 SES-13/03-domain GET "/v2/email/identities/$P.example.org"
v2 SES-13/04-domain-again GET "/v2/email/identities/$P.example.org"
```
Cost 0, 3 min. Teardown: shared (`$P.example.org` matches the prefix filter).

**SES-14: listing order, tokens, both v2 bindings.** Settles 5.3 (order, `NextToken`) and 3.2 (the server still accepts the GET form).

```sh
q SES-14/01-v1-page ListIdentities MaxItems=2
v2 SES-14/02-v2-post POST /v2/email/list-identities '{"PageSize":2}'
v2 SES-14/03-v2-get GET '/v2/email/identities?PageSize=2'
v2 SES-14/04-v2-filter POST /v2/email/list-identities "{\"Filter\":{\"IDENTITY_NAME_CONTAINS\":\"$P\"}}"
```
Cost 0, 3 min. Teardown: none.

**SES-15: GetAccount of a sandbox account.** Settles 6.3.

```sh
v2 SES-15/01-account GET /v2/email/account
rec SES-15/02-quota aws ses get-send-quota
```
Cost 0, 1 min. Teardown: none.

**SES-16: tag boundaries and `ses:` names.** Settles 4.5 and switches `ses.tags.max-length`, `ses.tags.ses-prefix`. An unverified sender makes a tag that passes fail `MessageRejected`, so nothing is sent.

```sh
n255=$(printf 'a%.0s' $(seq 255)); n256=${n255}a
i=0   # steps 1-7: name 255, name 256, value 255, value 256, ses:feedback-id-c, ses:custom, value with . and @
for t in "Name=$n255,Value=v" "Name=$n256,Value=v" "Name=k,Value=$n255" "Name=k,Value=$n256" 'Name=ses:feedback-id-c,Value=v' 'Name=ses:custom,Value=v' 'Name=k,Value=a.b@c'; do
  i=$((i+1)); rec "SES-16/0$i" aws ses send-email --from "$P-nobody@example.com" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG" --tags "$t"
done
rec SES-16/v2-256 aws sesv2 send-email --from-email-address "$P-nobody@example.com" --destination ToAddresses=success@simulator.amazonses.com --content "Simple={$MSG}" --email-tags "Name=$n256,Value=v"
```
Cost 0, 5 min. Teardown: none.

**SES-17: missing configuration set and check order.** Settles 8 and switch `ses.send.check-order` (configuration set against sender).

```sh
rec SES-17/01-verified aws ses send-email --from "$M" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG" --configuration-set-name "$P-missing"
rec SES-17/02-unverified aws ses send-email --from "$P-nobody@example.com" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG" --configuration-set-name "$P-missing"
rec SES-17/03-v2 aws sesv2 send-email --from-email-address "$M" --destination ToAddresses=success@simulator.amazonses.com --content "Simple={$MSG}" --configuration-set-name "$P-missing"
rec SES-17/04-bad-tag-and-set aws ses send-email --from "$M" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG" --configuration-set-name "$P-missing" --tags 'Name=a:b,Value=v'
```
Cost 0, 3 min. Teardown: none.

**SES-18: template errors.** Settles 7.

```sh
rec SES-18/01-create aws ses create-template --template "{\"TemplateName\":\"$P-t3\",\"SubjectPart\":\"Hi {{name}}\",\"TextPart\":\"Dear {{name}}\"}"
rec SES-18/02-dup aws ses create-template --template "{\"TemplateName\":\"$P-t3\",\"SubjectPart\":\"s\",\"TextPart\":\"t\"}"
rec SES-18/03-get-missing aws ses get-template --template-name "$P-none"
rec SES-18/04-send-missing aws ses send-templated-email --source "$M" --destination ToAddresses=success@simulator.amazonses.com --template "$P-none" --template-data '{}'
rec SES-18/05-v2-get-missing aws sesv2 get-email-template --template-name "$P-none"
rec SES-18/06-v2-dup aws sesv2 create-email-template --template-name "$P-t3" --template-content 'Subject=s,Text=t'
rec SES-18/07-send-ok aws ses send-templated-email --source "$M" --destination ToAddresses=success@simulator.amazonses.com --template "$P-t3" --template-data '{"name":"x"}'
```
Steps 02 and 06 carry a text part (amended 2026-11-03): the 2026-11-03 session sent a subject only, which AWS refuses before it checks the name (7), so the duplicate texts went unrecorded. Cost USD 0.0001, 4 min. Teardown: shared.

**SES-19: simulator matching and labeled recipients.** Settles 6.2 and switches `ses.simulator.addresses`, `ses.sandbox.recipient-labels`. Sandbox account.

```sh
for r in "success+$P@simulator.amazonses.com" 'SUCCESS@simulator.amazonses.com' 'success@SIMULATOR.AMAZONSES.COM' "other-$P@simulator.amazonses.com"; do
  rec "SES-19/$(printf %s "$r" | tr -c 'a-zA-Z0-9' _)" aws ses send-email --from "$M" --destination "ToAddresses=$r" --message "$MSG"
done
lab=$(printf %s "$M" | sed "s/@/+$P@/")
rec SES-19/labeled-me aws ses send-email --from "$M" --destination "ToAddresses=$lab" --message "$MSG"
```
Cost at most USD 0.0005 (the labeled-me step lands in your inbox), 3 min. Teardown: delete the test mail from your inbox.

**SES-20: raw envelope and missing sender.** Settles 4.2 and switch `ses.raw.envelope`.

```sh
printf 'From: %s\nTo: success@simulator.amazonses.com\nSubject: r1\n\nb\n' "$M" > "$REC/r1.eml"
printf 'From: %s\nTo: %s-rcpt@example.com\nSubject: r2\n\nb\n' "$M" "$P" > "$REC/r2.eml"
printf 'To: success@simulator.amazonses.com\nSubject: r3\n\nb\n' > "$REC/r3.eml"
rec SES-20/01-headers-only aws ses send-raw-email --raw-message "{\"Data\":\"$(b64 "$REC/r1.eml")\"}"
rec SES-20/02-dest-overrides aws ses send-raw-email --destinations success@simulator.amazonses.com --raw-message "{\"Data\":\"$(b64 "$REC/r2.eml")\"}"
rec SES-20/03-no-sender aws ses send-raw-email --raw-message "{\"Data\":\"$(b64 "$REC/r3.eml")\"}"
rec SES-20/04-v2-headers-only aws sesv2 send-email --content "{\"Raw\":{\"Data\":\"$(b64 "$REC/r1.eml")\"}}"
```
Cost at most USD 0.0003, 4 min. Teardown: none.

**SES-21: send-rate throttling.** Settles 3.3 (status), 6.3 (burst) and switch `ses.quota.send-rate`. Sandbox account (1 per second).

```sh
for i in $(seq 1 10); do
  q "SES-21/burst-$i" SendEmail "Source=$M" Destination.ToAddresses.member.1=success@simulator.amazonses.com Message.Subject.Data=s Message.Body.Text.Data=b &
done; wait
grep -h -E '^HTTP/|<Code>|<Message>' "$REC"/SES-21/*.http
```
Cost at most USD 0.001, 3 min. Teardown: none.

**SES-22 (optional): daily quota exceeded.** Settles the daily-quota Code and status (6.3). Sends 201 messages to your own inbox at one per second.

```sh
for i in $(seq 1 201); do aws ses send-email --from "$M" --destination "ToAddresses=$M" --message "$MSG" >/dev/null 2>&1; sleep 1.1; done
rec SES-22/01-over aws ses send-email --from "$M" --destination "ToAddresses=$M" --message "$MSG"
```
Cost USD 0.02, 5 min. Teardown: delete the 201 messages from the inbox; the quota resets within 24 hours.

**SES-23: v2 content shape errors.** Settles 4.4. Run after SES-20: step 2 reuses `$REC/r1.eml`.

```sh
v2 SES-23/01-none POST /v2/email/outbound-emails "{\"FromEmailAddress\":\"$M\",\"Destination\":{\"ToAddresses\":[\"success@simulator.amazonses.com\"]},\"Content\":{}}"
v2 SES-23/02-two POST /v2/email/outbound-emails "{\"FromEmailAddress\":\"$M\",\"Destination\":{\"ToAddresses\":[\"success@simulator.amazonses.com\"]},\"Content\":{\"Simple\":{\"Subject\":{\"Data\":\"s\"},\"Body\":{\"Text\":{\"Data\":\"b\"}}},\"Raw\":{\"Data\":\"$(b64 "$REC/r1.eml")\"}}}"
v2 SES-23/03-no-from POST /v2/email/outbound-emails '{"Destination":{"ToAddresses":["success@simulator.amazonses.com"]},"Content":{"Simple":{"Subject":{"Data":"s"},"Body":{"Text":{"Data":"b"}}}}}'
```
Cost at most USD 0.0002, 3 min. Teardown: none.

**SES-24: unknown action and unknown path.** Settles 3.1 and 3.2 unknown-operation answers and 11.6 step 3.

```sh
q SES-24/01-v1-unknown FooBar
v2 SES-24/02-v2-unknown GET /v2/email/nonexistent
```
Cost 0, 1 min. Teardown: none.

**SES-25 (optional, needs a domain whose DNS you control): inherited verification with a configuration set.** Settles 5.1 and 8. Publish the three DKIM CNAMEs that `aws sesv2 get-email-identity --email-identity <your-domain>` lists, wait for `SUCCESS`, then:

```sh
aws sesv2 create-configuration-set --configuration-set-name "$P-cs"
rec SES-25/01-inherited-with-set aws ses send-email --from "$P@<your-domain>" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG" --configuration-set-name "$P-cs"
rec SES-25/02-inherited-plain aws ses send-email --from "$P@<your-domain>" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG"
```
Cost USD 0.0002, 15 min to 72 h (DNS). Teardown: `aws sesv2 delete-configuration-set --configuration-set-name "$P-cs"`, `aws sesv2 delete-email-identity --email-identity <your-domain>`, remove the CNAMEs.

**SES-26 (needs an account with production access, not the throwaway sandbox account): production quota.** Settles switch `ses.quota.production`.

```sh
rec SES-26/01-quota aws ses get-send-quota
v2 SES-26/02-account GET /v2/email/account
```
Cost 0, 1 min. Teardown: none. Mask the account id before sharing.

**SES-27 (optional, 25 hours): verification expiry.** Settles 5.2 timing and switch `ses.verification.expiry`.

```sh
rec SES-27/01-start aws ses verify-email-identity --email-address "$P-expire@example.com"
date -u +%FT%TZ > "$REC/SES-27/started.time"
# 25 hours later, in a new recording shell:
rec SES-27/02-after aws ses get-identity-verification-attributes --identities "$P-expire@example.com"
```
Cost 0, 2 min over 25 h. Teardown: shared.

**SES-28: denial identity and the action v2 Raw checks.** Settles switch `ses.denial.identity` ([iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 12.3, the SES v1 and v2 rows) and which action v2 `SendEmail` with `Content.Raw` is authorized as (the denial message names it). Uses the `$P-enf-none` session of [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 13.1 (`enf_assume`, `as_role`, `enf_curl`), which holds no permissions; run that setup first. Run after SES-20: step 4 reuses `$REC/r1.eml`.

```sh
enf_assume "$P-enf-none"
rec SES-28/01-v1-send as_role ses send-email --from "$M" --destination ToAddresses=success@simulator.amazonses.com --message "$MSG"
SVC=ses enf_curl SES-28/02-v1-raw -H 'Content-Type: application/x-www-form-urlencoded' --data-urlencode Action=SendEmail --data-urlencode Version=2010-12-01 --data-urlencode "Source=$M" --data-urlencode Destination.ToAddresses.member.1=success@simulator.amazonses.com --data-urlencode Message.Subject.Data=s --data-urlencode Message.Body.Text.Data=b "https://email.$R.amazonaws.com/"
SVC=ses enf_curl SES-28/03-v2-simple -X POST -H 'Content-Type: application/json' -d "{\"FromEmailAddress\":\"$M\",\"Destination\":{\"ToAddresses\":[\"success@simulator.amazonses.com\"]},\"Content\":{\"Simple\":{\"Subject\":{\"Data\":\"s\"},\"Body\":{\"Text\":{\"Data\":\"b\"}}}}}" "https://email.$R.amazonaws.com/v2/email/outbound-emails"
SVC=ses enf_curl SES-28/04-v2-raw -X POST -H 'Content-Type: application/json' -d "{\"Content\":{\"Raw\":{\"Data\":\"$(b64 "$REC/r1.eml")\"}}}" "https://email.$R.amazonaws.com/v2/email/outbound-emails"
```
Record status, `x-amzn-ErrorType`, `x-amzn-query-error`, and the body (`<Code>`, `<Type>`, message key and text). Cost 0 (every call is denied), 5 min. Teardown: [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 13.2.

**SES-29: size, line, part, paging and template limits.** Settles the error identities and texts of the 11.5 limits that no source records: message size (10 MB v1, 40 MB v2), the 1,000-character line, 500 MIME parts, `ListIdentities` `MaxItems` outside 1 to 1,000, and a template over 500 KB. Every call is expected to be rejected; one that is accepted goes to the simulator.

```sh
hdr() { printf 'From: %s\r\nTo: success@simulator.amazonses.com\r\nSubject: s\r\n' "$M"; }
{ hdr; printf 'Content-Type: text/plain\r\n\r\n'; head -c $((10*1024*1024 + 1)) /dev/zero | tr '\0' a | fold -w 76; } > "$REC/big10.eml"
{ hdr; printf 'Content-Type: text/plain\r\n\r\n'; head -c $((40*1024*1024 + 1)) /dev/zero | tr '\0' a | fold -w 76; } > "$REC/big40.eml"
{ hdr; printf 'Content-Type: text/plain\r\n\r\n'; head -c 1001 /dev/zero | tr '\0' a; printf '\r\n'; } > "$REC/line.eml"
{ hdr; printf 'MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n'; for i in $(seq 501); do printf -- '--B\r\nContent-Type: text/plain\r\n\r\np%s\r\n' "$i"; done; printf -- '--B--\r\n'; } > "$REC/parts.eml"
for f in big10 line parts; do printf '{"Data":"%s"}' "$(b64 "$REC/$f.eml")" > "$REC/$f.json"; rec "SES-29/v1-$f" aws ses send-raw-email --raw-message "file://$REC/$f.json"; done
printf '{"Content":{"Raw":{"Data":"%s"}}}' "$(b64 "$REC/big40.eml")" > "$REC/big40.json"
rec SES-29/v2-big40 aws sesv2 send-email --cli-input-json "file://$REC/big40.json"
rec SES-29/list-max-0 aws ses list-identities --max-items 0 --no-paginate
q SES-29/list-max-0-raw ListIdentities MaxItems=0
q SES-29/list-max-1001-raw ListIdentities MaxItems=1001
head -c $((500*1024 + 1)) /dev/zero | tr '\0' a > "$REC/tmpl.txt"
printf '{"Template":{"TemplateName":"%s-big","SubjectPart":"s","TextPart":"%s"}}' "$P" "$(cat "$REC/tmpl.txt")" > "$REC/tmpl.json"
rec SES-29/template-over aws ses create-template --cli-input-json "file://$REC/tmpl.json"
```
The `--max-items` of the CLI is client-side paging, so the raw calls are the evidence for `MaxItems`. Whether 500 KB means 512,000 or 500,000 bytes is part of what this settles; if the 512,001-byte template is accepted, rerun with 500,001 bytes and record both. Cost 0 if all are rejected, else USD 0.0001 per accepted send, 10 min. Teardown: `aws ses delete-template --template-name "$P-big"` if it was created, and the shared teardown.

**SES-30: SendRawEmail condition keys when the raw headers and the parameters disagree.** Settles where AWS takes `ses:FromAddress`, `ses:Recipients`, `ses:FeedbackAddress` and `ses:FromDisplayName` from for `SendRawEmail` (4.2): the `From`, `To` and `Return-Path` headers of the raw message, or the `Source` and `Destinations` parameters. understudy cannot derive them today, so every SES binding refuses them under `enforce` (`internal/service/ses/iam.go`, 501 `NotImplemented` naming the key). [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 12.5 gives each SES key's derivation and points here for the raw forms. Each step sends one raw message whose headers name one set of addresses and whose parameters name another, as a session of the role `$P-ses-ck` whose session policy allows `ses:SendRawEmail` and denies it under one condition. A denial (the SES-28 form) means the condition matched; `MessageRejected` (the addresses are unverified) means it did not, and nothing is sent.

```sh
mkdir -p "$REC/_work/SES-30"
aws iam create-role --role-name "$P-ses-ck" --assume-role-policy-document \
  "$(jq -nc --arg a "arn:aws:iam::$A:root" '{Version:"2012-10-17",Statement:[{Effect:"Allow",Principal:{AWS:$a},Action:"sts:AssumeRole"}]}')" >/dev/null
aws iam put-role-policy --role-name "$P-ses-ck" --policy-name send --policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ses:SendRawEmail","Resource":"*"}]}'
sleep 15
H="$P-hdr@example.com" S="$P-src@example.com" RH="$P-rcpt-hdr@example.com" RD="$P-rcpt-dst@example.com" FB="$P-fb-hdr@example.com"
printf 'From: "Header Name" <%s>\r\nTo: %s\r\nReturn-Path: <%s>\r\nSubject: ck\r\n\r\nb\r\n' "$H" "$RH" "$FB" >"$REC/_work/SES-30/ck.eml"
CKMSG="{\"Data\":\"$(b64 "$REC/_work/SES-30/ck.eml")\"}"
BOTH=(--source "Source Name <$S>" --destinations "$RD")
ck() {  # ck <step> <condition JSON> [send-raw-email args]: send ck.eml as a session denied SendRawEmail under the condition
  local pol k s t
  pol=$(jq -nc --argjson c "$2" '{Version:"2012-10-17",Statement:[{Effect:"Allow",Action:"ses:SendRawEmail",Resource:"*"},
    {Effect:"Deny",Action:"ses:SendRawEmail",Resource:"*",Condition:$c}]}')
  read -r k s t <<<"$(aws sts assume-role --role-arn "arn:aws:iam::$A:role/$P-ses-ck" --role-session-name ck --policy "$pol" \
    --query 'Credentials.[AccessKeyId,SecretAccessKey,SessionToken]' --output text)"
  [ -n "$t" ] || { echo "ck: assume-role failed for $1; nothing was sent, run the step again" >&2; return 1; }
  rec "SES-30/$1" env -u AWS_PROFILE AWS_ACCESS_KEY_ID="$k" AWS_SECRET_ACCESS_KEY="$s" AWS_SESSION_TOKEN="$t" \
    aws ses send-raw-email --raw-message "$CKMSG" "${@:3}"
}
ck 01-from-any           '{"StringLike":{"ses:FromAddress":"*"}}' "${BOTH[@]}"
ck 02-from-header        "{\"StringLike\":{\"ses:FromAddress\":\"*$H*\"}}" "${BOTH[@]}"
ck 03-from-source        "{\"StringLike\":{\"ses:FromAddress\":\"*$S*\"}}" "${BOTH[@]}"
ck 04-from-header-alone  "{\"StringLike\":{\"ses:FromAddress\":\"*$H*\"}}" --destinations "$RD"
ck 05-rcpt-any           '{"ForAnyValue:StringLike":{"ses:Recipients":"*"}}' "${BOTH[@]}"
ck 06-rcpt-header        "{\"ForAnyValue:StringLike\":{\"ses:Recipients\":\"*$RH*\"}}" "${BOTH[@]}"
ck 07-rcpt-destinations  "{\"ForAnyValue:StringLike\":{\"ses:Recipients\":\"*$RD*\"}}" "${BOTH[@]}"
ck 08-rcpt-header-alone  "{\"ForAnyValue:StringLike\":{\"ses:Recipients\":\"*$RH*\"}}" --source "$S"
ck 09-feedback-any       '{"StringLike":{"ses:FeedbackAddress":"*"}}' "${BOTH[@]}"
ck 10-feedback-header    "{\"StringLike\":{\"ses:FeedbackAddress\":\"*$FB*\"}}" "${BOTH[@]}"
ck 11-feedback-source    "{\"StringLike\":{\"ses:FeedbackAddress\":\"*$S*\"}}" "${BOTH[@]}"
ck 12-feedback-alone     "{\"StringLike\":{\"ses:FeedbackAddress\":\"*$FB*\"}}" --destinations "$RD"
ck 13-display-any        '{"StringLike":{"ses:FromDisplayName":"*"}}' "${BOTH[@]}"
ck 14-display-header     '{"StringLike":{"ses:FromDisplayName":"*Header Name*"}}' "${BOTH[@]}"
ck 15-display-source     '{"StringLike":{"ses:FromDisplayName":"*Source Name*"}}' "${BOTH[@]}"
ck 16-display-header-alone '{"StringLike":{"ses:FromDisplayName":"*Header Name*"}}' --destinations "$RD"
```

The `*...*` patterns match the key whatever form it takes (bare address, with display name, quoted). Read per key: the `-any` step must be denied, or AWS does not supply the key for `SendRawEmail` at all and the key's other steps say nothing (note it). Then the header step and the parameter step: exactly one denied tells which input AWS uses when both are given; both denied means it uses both (for `ses:Recipients`, the union); neither, with the `-any` step denied, means a form the patterns missed. The `-alone` step shows whether the header is used when the parameter is absent. The answers give understudy the derivation that would let those keys be supplied instead of refused; record them in 4.2 with the fixture paths and in the raw row of [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 12.5. Cost 0 (every send is denied or rejected), 15 min. Teardown:

```sh
aws iam delete-role-policy --role-name "$P-ses-ck" --policy-name send
aws iam delete-role --role-name "$P-ses-ck"
rm -f "$REC/_work/SES-30/ck.eml"
```

**SES-31: condition keys of Simple and Template sends, `ses:ApiVersion`, and v2 Raw.** Settles the inferred and UNVERIFIED rows of [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 12.5 that SES-30 does not: the v1 value of `ses:ApiVersion` and whether non-send actions carry it (switch `ses.condition.api-version-v1`); the form of `ses:FromAddress` and `ses:Recipients` when a parameter carries a display name, a `+label` or upper case, and whether `ReplyToAddresses` count as recipients (switch `ses.condition.address-form`); `ses:FeedbackAddress` without `ReturnPath`; `ses:FromDisplayName` for a quoted, an encoded-word and a missing name; whether v1 `SendTemplatedEmail` carries the address keys (the access-control page says they apply only to `SendEmail` and `SendRawEmail`); the action v2 Template content is authorized as; and, for v2 Raw content, whether the address keys come from the raw headers or from `FromEmailAddress` and `Destination`. Each step makes one call as a session of the role `$P-ses-ck31` whose session policy allows `ses:*` and denies `ses:*` under one condition. A denial (the SES-28 form, naming the action checked) means the condition matched; any other answer (`MessageRejected` for the unverified sender, success for step 04's list) means it did not, and nothing is sent.

```sh
mkdir -p "$REC/_work/SES-31"
aws iam create-role --role-name "$P-ses-ck31" --assume-role-policy-document \
  "$(jq -nc --arg a "arn:aws:iam::$A:root" '{Version:"2012-10-17",Statement:[{Effect:"Allow",Principal:{AWS:$a},Action:"sts:AssumeRole"}]}')" >/dev/null
aws iam put-role-policy --role-name "$P-ses-ck31" --policy-name ses --policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ses:*","Resource":"*"}]}'
aws ses create-template --template "{\"TemplateName\":\"$P-ck-t\",\"SubjectPart\":\"s\",\"TextPart\":\"b\"}"
sleep 15
S="$P-src@example.com" RT="$P-Rcpt+lab@Example.com" RC="$P-cc@example.com" RB="$P-bcc@example.com" RR="$P-reply@example.com"
FB="$P-fb@example.com" H="$P-hdr@example.com" RH="$P-rcpt-hdr@example.com"
DEST="{\"ToAddresses\":[\"Rcpt Name <$RT>\"],\"CcAddresses\":[\"$RC\"],\"BccAddresses\":[\"$RB\"]}"
V1=(ses send-email --from "Source Name <$S>" --destination "$DEST" --message "$MSG")
V2=(sesv2 send-email --from-email-address "Source Name <$S>" --destination "$DEST" --content '{"Simple":{"Subject":{"Data":"s"},"Body":{"Text":{"Data":"b"}}}}')
printf 'From: "Header Name" <%s>\r\nTo: %s\r\nSubject: ck\r\n\r\nb\r\n' "$H" "$RH" >"$REC/_work/SES-31/ck.eml"
V2R=(sesv2 send-email --from-email-address "$S" --destination "{\"ToAddresses\":[\"$RT\"]}" --content "{\"Raw\":{\"Data\":\"$(b64 "$REC/_work/SES-31/ck.eml")\"}}")
ck31() {  # ck31 <step> <condition JSON> <aws args...>: make the call as a session denied every ses action under the condition
  local pol k s t
  pol=$(jq -nc --argjson c "$2" '{Version:"2012-10-17",Statement:[{Effect:"Allow",Action:"ses:*",Resource:"*"},
    {Effect:"Deny",Action:"ses:*",Resource:"*",Condition:$c}]}')
  read -r k s t <<<"$(aws sts assume-role --role-arn "arn:aws:iam::$A:role/$P-ses-ck31" --role-session-name ck31 --policy "$pol" \
    --query 'Credentials.[AccessKeyId,SecretAccessKey,SessionToken]' --output text)"
  [ -n "$t" ] || { echo "ck31: assume-role failed for $1; nothing was sent, run the step again" >&2; return 1; }
  rec "SES-31/$1" env -u AWS_PROFILE AWS_ACCESS_KEY_ID="$k" AWS_SECRET_ACCESS_KEY="$s" AWS_SESSION_TOKEN="$t" aws "${@:3}"
}
ck31 01-api-v1             '{"StringEquals":{"ses:ApiVersion":"1"}}' "${V1[@]}"
ck31 02-api-v1-present     '{"Null":{"ses:ApiVersion":"false"}}' "${V1[@]}"
ck31 03-api-v2             '{"StringEquals":{"ses:ApiVersion":"2"}}' "${V2[@]}"
ck31 04-api-v1-nonsend     '{"StringEquals":{"ses:ApiVersion":"1"}}' ses list-identities --max-items 1
ck31 05-from-bare          "{\"StringEquals\":{\"ses:FromAddress\":\"$S\"}}" "${V1[@]}"
ck31 06-from-with-name     '{"StringLike":{"ses:FromAddress":"*Source Name*"}}' "${V1[@]}"
ck31 07-display            '{"StringEquals":{"ses:FromDisplayName":"Source Name"}}' "${V1[@]}"
ck31 08-display-no-name    '{"Null":{"ses:FromDisplayName":"false"}}' ses send-email --from "$S" --destination "$DEST" --message "$MSG"
ck31 09-rcpt-as-written    "{\"ForAnyValue:StringEquals\":{\"ses:Recipients\":\"$RT\"}}" "${V1[@]}"
ck31 10-rcpt-lowered       "{\"ForAnyValue:StringEquals\":{\"ses:Recipients\":\"$(printf %s "$RT" | tr A-Z a-z)\"}}" "${V1[@]}"
ck31 11-rcpt-bcc           "{\"ForAnyValue:StringEquals\":{\"ses:Recipients\":\"$RB\"}}" "${V1[@]}"
ck31 12-rcpt-reply-to      "{\"ForAnyValue:StringEquals\":{\"ses:Recipients\":\"$RR\"}}" "${V1[@]}" --reply-to-addresses "$RR"
ck31 13-fb-return-path     "{\"StringEquals\":{\"ses:FeedbackAddress\":\"$FB\"}}" "${V1[@]}" --return-path "$FB"
ck31 14-fb-default         '{"Null":{"ses:FeedbackAddress":"false"}}' "${V1[@]}"
ck31 15-fb-default-source  "{\"StringEquals\":{\"ses:FeedbackAddress\":\"$S\"}}" "${V1[@]}"
ck31 16-templated-from     "{\"StringEquals\":{\"ses:FromAddress\":\"$S\"}}" ses send-templated-email --source "Source Name <$S>" --destination "$DEST" --template "$P-ck-t" --template-data '{}'
ck31 17-v2-from            "{\"StringEquals\":{\"ses:FromAddress\":\"$S\"}}" "${V2[@]}"
ck31 18-v2-fb              "{\"StringEquals\":{\"ses:FeedbackAddress\":\"$FB\"}}" "${V2[@]}" --feedback-forwarding-email-address "$FB"
ck31 19-v2-template        "{\"StringEquals\":{\"ses:FromAddress\":\"$S\"}}" sesv2 send-email --from-email-address "Source Name <$S>" --destination "$DEST" \
  --content "{\"Template\":{\"TemplateName\":\"$P-ck-t\",\"TemplateData\":\"{}\"}}"
ck31 20-v2raw-from-header  "{\"StringLike\":{\"ses:FromAddress\":\"*$H*\"}}" "${V2R[@]}"
ck31 21-v2raw-from-param   "{\"StringLike\":{\"ses:FromAddress\":\"*$S*\"}}" "${V2R[@]}"
ck31 22-v2raw-rcpt-header  "{\"ForAnyValue:StringLike\":{\"ses:Recipients\":\"*$RH*\"}}" "${V2R[@]}"
ck31 23-v2raw-rcpt-param   "{\"ForAnyValue:StringLike\":{\"ses:Recipients\":\"*$RT*\"}}" "${V2R[@]}"
ck31 24-display-quoted     '{"StringEquals":{"ses:FromDisplayName":"Source Name"}}' ses send-email --from "\"Source Name\" <$S>" --destination "$DEST" --message "$MSG"
ck31 25-display-encoded    '{"StringEquals":{"ses:FromDisplayName":"Source Name"}}' ses send-email --from "=?UTF-8?B?U291cmNlIE5hbWU=?= <$S>" --destination "$DEST" --message "$MSG"
```

Read per key. `ses:ApiVersion`: 03 denied confirms the documented `"2"`; 01 denied means v1 sends `"1"`; 01 not denied with 02 denied means another value, then rerun 01 with `"2010-12-01"`; 02 not denied means v1 sends no value; 04 tells the same for a non-send action. `ses:FromAddress`: 05 denied is the bare address, 06 denied the whole parameter with its name; 16 denied means `SendTemplatedEmail` carries the key despite the access-control table; 17 is the same for v2; 19's denial text names the action v2 Template content is authorized as. `ses:FromDisplayName`: 07 confirms the documented name; 08 denied means the key is present with no name (then rerun it with `StringEquals` `""` to tell an empty value); 24 denied means the quotes are stripped, 25 denied that an encoded-word is decoded. `ses:Recipients`: 09 denied is the address as written (label and case kept), 10 denied a lower-cased one; 11 confirms Bcc; 12 denied means Reply-To counts. `ses:FeedbackAddress`: 13 and 18 confirm the documented parameter; 14 denied means the key is present without `ReturnPath`, and 15 denied that it is then `Source`. v2 Raw: 20 against 21 and 22 against 23 read as SES-30's header and parameter steps. Record the answers in the rows of [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 12.5 with the fixture paths. Cost 0 (every send is denied or rejected for its unverified sender), 15 min. Teardown:

```sh
aws ses delete-template --template-name "$P-ck-t"
aws iam delete-role-policy --role-name "$P-ses-ck31" --policy-name ses
aws iam delete-role --role-name "$P-ses-ck31"
rm -f "$REC/_work/SES-31/ck.eml"
```

**SES-32: DKIM key lengths and hosted zones.** Settles the UNVERIFIED points of 5.4: both key lengths after a create with `RSA_1024_BIT`; what a change alters besides the next length; the error for the same length again and for a second change within 24 hours; whether a put without a length keeps the last; the response of `PutEmailIdentityDkimSigningAttributes`; and the hosted zone and create-time status of a Bring Your Own DKIM domain, of a v1-created domain and in a second Region. ap-northeast-3 has a zone of its own in the documented table and is enabled by default; us-west-2 is the Region the developer guide's example contradicts.

```sh
D=/v2/email/identities
put='"SigningAttributesOrigin":"AWS_SES"'
v2 SES-32/01-create-1024 POST $D "{\"EmailIdentity\":\"$P-k1.example.org\",\"DkimSigningAttributes\":{\"NextSigningKeyLength\":\"RSA_1024_BIT\"}}"
v2 SES-32/02-get-1024 GET "$D/$P-k1.example.org"
v2 SES-32/03-create-2048 POST $D "{\"EmailIdentity\":\"$P-k2.example.org\",\"DkimSigningAttributes\":{\"NextSigningKeyLength\":\"RSA_2048_BIT\"}}"
v2 SES-32/04-put-same PUT "$D/$P-k2.example.org/dkim/signing" "{$put,\"SigningAttributes\":{\"NextSigningKeyLength\":\"RSA_2048_BIT\"}}"
v2 SES-32/05-put-1024 PUT "$D/$P-k2.example.org/dkim/signing" "{$put,\"SigningAttributes\":{\"NextSigningKeyLength\":\"RSA_1024_BIT\"}}"
v2 SES-32/06-get-after-1024 GET "$D/$P-k2.example.org"
v2 SES-32/07-put-no-length PUT "$D/$P-k2.example.org/dkim/signing" "{$put}"
v2 SES-32/08-get-after-none GET "$D/$P-k2.example.org"
v2 SES-32/09-put-second-change PUT "$D/$P-k2.example.org/dkim/signing" "{$put,\"SigningAttributes\":{\"NextSigningKeyLength\":\"RSA_2048_BIT\"}}"
K=$(openssl genrsa 2048 2>/dev/null | openssl rsa -traditional -outform DER 2>/dev/null | base64 | tr -d '\n')   # a throwaway key
v2 SES-32/10-create-byodkim POST $D "{\"EmailIdentity\":\"$P-byo.example.org\",\"DkimSigningAttributes\":{\"DomainSigningSelector\":\"$P\",\"DomainSigningPrivateKey\":\"$K\"}}"
v2 SES-32/11-get-byodkim GET "$D/$P-byo.example.org"
rec SES-32/12-v1-domain aws ses verify-domain-identity --domain "$P-v1.example.org"
v2 SES-32/13-get-v1-domain GET "$D/$P-v1.example.org"
for r in ap-northeast-3 us-west-2; do
  rec "SES-32/14-create-$r" aws sesv2 create-email-identity --region "$r" --email-identity "$P.example.org"
  aws sesv2 delete-email-identity --region "$r" --email-identity "$P.example.org"
done
```
Cost 0, 5 min. Teardown: shared (the names match the prefix filter); the loop deletes its own.

**SES-33: VerificationInfo after verification.** Settles the UNVERIFIED point of 5.4: which of `LastCheckedTimestamp`, `LastSuccessTimestamp`, `ErrorType` and `SOARecord` a verified and a failed identity carry. Step 01 needs `$M` verified by its mailbox click (SES-00); step 03 runs 24 hours after step 02, once the unclicked address has failed.

```sh
v2 SES-33/01-verified GET "/v2/email/identities/$M"
rec SES-33/02-create aws sesv2 create-email-identity --email-identity "$P-expire@example.com"
v2 SES-33/03-failed GET "/v2/email/identities/$P-expire@example.com"
```
Cost 0, 2 min and a day's wait. Teardown: shared.

**SES-34: the resources a send is authorized on.** Settles switch `ses.authorize.configuration-set` and the configuration-set half of `ses.denial.identity` ([iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 10.6): whether a send that names a configuration set needs its action on the set's ARN, by member and by the raw `X-SES-CONFIGURATION-SET` header; which of the two wins when a raw send gives both; whether the identity or the set is refused first; the denial text when the set is the refused resource, implicit and explicit; what a missing set answers a caller with and without the grant; whether a template's ARN is evaluated; whether an identity's default configuration set is evaluated for a send that names none, which AWS's guide affirms and a re:Post answer denies; what an empty set name answers; and whether a recipient's identity is evaluated in the sandbox, which AWS's guide affirms. Each step makes one send as a session of the role `$P-ses-cs`, which allows `ses:*`, under a session policy that allows only what the step names, so the session policy is the step's whole permission. A denial (the SES-28 form) names the resource that refused; any other answer means authorization passed: a `MessageId` when `$M` is verified (12.4; the mail goes to the simulator), `MessageRejected` when it is not. Steps 18 to 23 need `$M` verified, since a default set applies only to a verified identity (8); mark them `n/a (unverified sender)` otherwise. Steps 31 to 36 send from `$M` to `$M2`, a second address whose inbox you can read, verified as an identity of its own, and need the account in the sandbox (step 29 reads `ProductionAccessEnabled` false): mark them `n/a (unverified recipient)` or `n/a (production access)` otherwise. Those sends are delivered to `$M2`.

```sh
mkdir -p "$REC/_work/SES-34"
aws iam create-role --role-name "$P-ses-cs" --assume-role-policy-document \
  "$(jq -nc --arg a "arn:aws:iam::$A:root" '{Version:"2012-10-17",Statement:[{Effect:"Allow",Principal:{AWS:$a},Action:"sts:AssumeRole"}]}')" >/dev/null
aws iam put-role-policy --role-name "$P-ses-cs" --policy-name send --policy-document \
  '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ses:*","Resource":"*"}]}'
sleep 15
rec SES-34/00-set aws sesv2 create-configuration-set --configuration-set-name "$P-cs"
rec SES-34/00-set2 aws sesv2 create-configuration-set --configuration-set-name "$P-cs2"
rec SES-34/00-template aws sesv2 create-email-template --template-name "$P-tpl" --template-content Subject=s,Text=b
ID="arn:aws:ses:$R:$A:identity/*" CS="arn:aws:ses:$R:$A:configuration-set" TPL="arn:aws:ses:$R:$A:template/$P-tpl"
TO=ToAddresses=success@simulator.amazonses.com
printf 'From: %s\r\nTo: success@simulator.amazonses.com\r\nSubject: cs\r\nX-SES-CONFIGURATION-SET: %s\r\n\r\nb\r\n' "$M" "$P-cs" >"$REC/_work/SES-34/header.eml"
printf 'From: %s\r\nTo: success@simulator.amazonses.com\r\nSubject: cs\r\n\r\nb\r\n' "$M" >"$REC/_work/SES-34/plain.eml"
HEADER="{\"Data\":\"$(b64 "$REC/_work/SES-34/header.eml")\"}" PLAIN="{\"Data\":\"$(b64 "$REC/_work/SES-34/plain.eml")\"}"
V1=(ses send-email --from "$M" --destination "$TO" --message "$MSG")
V2=(sesv2 send-email --from-email-address "$M" --destination "$TO" --content '{"Simple":{"Subject":{"Data":"s"},"Body":{"Text":{"Data":"b"}}}}')
V2T=(sesv2 send-email --from-email-address "$M" --destination "$TO" --content "{\"Template\":{\"TemplateName\":\"$P-tpl\",\"TemplateData\":\"{}\"}}")
V1T=(ses send-templated-email --source "$M" --destination "$TO" --template "$P-tpl" --template-data '{}')
allow() {  # allow <resource>...: a session policy allowing the sends on those resources
  jq -nc '{Version:"2012-10-17",Statement:[{Effect:"Allow",Action:"ses:Send*",Resource:$ARGS.positional}]}' --args "$@"
}
deny() {  # deny <resource>: a session policy allowing the sends everywhere and denying them on that resource
  jq -nc --arg r "$1" '{Version:"2012-10-17",Statement:[{Effect:"Allow",Action:"ses:Send*",Resource:"*"},{Effect:"Deny",Action:"ses:Send*",Resource:$r}]}'
}
NONE='{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ses:ListIdentities","Resource":"*"}]}'
cs() {  # cs <step> <session policy> <aws args...>: one call as a session of $P-ses-cs under that session policy
  local k s t
  read -r k s t <<<"$(aws sts assume-role --role-arn "arn:aws:iam::$A:role/$P-ses-cs" --role-session-name cs --policy "$2" \
    --query 'Credentials.[AccessKeyId,SecretAccessKey,SessionToken]' --output text)"
  [ -n "$t" ] || { echo "cs: assume-role failed for $1; nothing was sent, run the step again" >&2; return 1; }
  rec "SES-34/$1" env -u AWS_PROFILE AWS_ACCESS_KEY_ID="$k" AWS_SECRET_ACCESS_KEY="$s" AWS_SESSION_TOKEN="$t" aws "${@:3}"
}
# A set the request names.
cs 01-named-identity-only     "$(allow "$ID")"              "${V2[@]}" --configuration-set-name "$P-cs"
cs 02-named-set-only          "$(allow "$CS/*")"            "${V2[@]}" --configuration-set-name "$P-cs"
cs 03-named-nothing           "$NONE"                       "${V2[@]}" --configuration-set-name "$P-cs"
cs 04-named-both              "$(allow "$ID" "$CS/$P-cs")"  "${V2[@]}" --configuration-set-name "$P-cs"
cs 05-named-explicit-deny     "$(deny "$CS/$P-cs")"         "${V2[@]}" --configuration-set-name "$P-cs"
cs 06-named-v1                "$(allow "$ID")"              "${V1[@]}" --configuration-set-name "$P-cs"
cs 07-named-v1-templated      "$(allow "$ID")"              "${V1T[@]}" --configuration-set-name "$P-cs"
cs 08-named-raw-header        "$(allow "$ID")"              ses send-raw-email --raw-message "$HEADER"
cs 09-named-raw-member        "$(allow "$ID")"              ses send-raw-email --raw-message "$PLAIN" --configuration-set-name "$P-cs"
cs 10-raw-member-and-header   "$(allow "$ID" "$CS/$P-cs2")" ses send-raw-email --raw-message "$HEADER" --configuration-set-name "$P-cs2"
cs 11-named-v2-raw-header     "$(allow "$ID")"              sesv2 send-email --content "{\"Raw\":$HEADER}"
# A set that does not exist.
cs 12-missing-identity-only   "$(allow "$ID")"              "${V2[@]}" --configuration-set-name "$P-nope"
cs 13-missing-every-set       "$(allow "$ID" "$CS/*")"      "${V2[@]}" --configuration-set-name "$P-nope"
cs 14-missing-every-set-v1    "$(allow "$ID" "$CS/*")"      "${V1[@]}" --configuration-set-name "$P-nope"
# A template, no set named and no default set yet.
cs 15-template-identity-only  "$(allow "$ID")"              "${V2T[@]}"
cs 16-template-v1             "$(allow "$ID")"              "${V1T[@]}"
cs 17-template-explicit-deny  "$(deny "$TPL")"              "${V2T[@]}"
# The identity's default set; $M verified.
rec SES-34/18-put-default aws sesv2 put-email-identity-configuration-set-attributes --email-identity "$M" --configuration-set-name "$P-cs"
cs 19-default-identity-only   "$(allow "$ID")"              "${V2[@]}"
cs 20-default-explicit-deny   "$(deny "$CS/$P-cs")"         "${V2[@]}"
cs 21-default-v1              "$(allow "$ID")"              "${V1[@]}"
cs 22-default-raw             "$(allow "$ID")"              ses send-raw-email --raw-message "$PLAIN"
cs 23-default-both            "$(allow "$ID" "$CS/$P-cs")"  "${V2[@]}"
# An empty set name; the default set cleared first.
rec SES-34/24-clear-default aws sesv2 put-email-identity-configuration-set-attributes --email-identity "$M"
printf 'From: %s\r\nTo: success@simulator.amazonses.com\r\nSubject: cs\r\nX-SES-CONFIGURATION-SET:\r\n\r\nb\r\n' "$M" >"$REC/_work/SES-34/empty.eml"
EMPTY="{\"Data\":\"$(b64 "$REC/_work/SES-34/empty.eml")\"}"
cs 25-empty-every-set         "$(allow "$ID" "$CS/*")"      "${V2[@]}" --configuration-set-name ''
cs 26-empty-every-set-v1      "$(allow "$ID" "$CS/*")"      "${V1[@]}" --configuration-set-name ''
cs 27-empty-header            "$(allow "$ID" "$CS/*")"      ses send-raw-email --raw-message "$EMPTY"
cs 28-empty-identity-only     "$(allow "$ID")"              "${V2[@]}" --configuration-set-name ''
# A recipient's identity in the sandbox; $M and $M2 verified.
export M2=<a second address whose inbox you can read>
rec SES-34/29-sandbox aws sesv2 get-account
rec SES-34/30-verify-recipient aws ses verify-email-identity --email-address "$M2"
# open the link sent to $M2, then:
IDM="arn:aws:ses:$R:$A:identity/$M" IDR="arn:aws:ses:$R:$A:identity/$M2"
printf 'From: %s\r\nTo: %s\r\nSubject: cs\r\n\r\nb\r\n' "$M" "$M2" >"$REC/_work/SES-34/recipient.eml"
V2R=(sesv2 send-email --from-email-address "$M" --destination "ToAddresses=$M2" --content '{"Simple":{"Subject":{"Data":"s"},"Body":{"Text":{"Data":"b"}}}}')
cs 31-recipient-sender-only   "$(allow "$IDM")"             "${V2R[@]}"
cs 32-recipient-only          "$(allow "$IDR")"             "${V2R[@]}"
cs 33-recipient-explicit-deny "$(deny "$IDR")"              "${V2R[@]}"
cs 34-recipient-both          "$(allow "$IDM" "$IDR")"      "${V2R[@]}"
cs 35-recipient-v1            "$(allow "$IDM")"             ses send-email --from "$M" --destination "ToAddresses=$M2" --message "$MSG"
cs 36-recipient-raw           "$(allow "$IDM")"             ses send-raw-email --raw-message "{\"Data\":\"$(b64 "$REC/_work/SES-34/recipient.eml")\"}"
cs 37-simulator-sender-only   "$(allow "$IDM")"             "${V2[@]}"
```

Read: 01 denied on `configuration-set/$P-cs` with 04 passing means a named set is evaluated, as understudy has it; 01 passing means it is not. 02 must be denied on the identity. 03 names the resource refused first: the identity is understudy's order. 05 gives the explicit-deny text, and 01's the implicit one; compare both with SES-28's. 06 to 09 and 11 repeat 01 for v1, the templated send, the header and the member of a raw send, and v2 Raw content. 10 passing means the member alone is evaluated when a raw send gives both; a denial names the header's set. 12 denied on `configuration-set/$P-nope` means authorization precedes the set's existence, as understudy has it; a not-found answer means the reverse. 13 and 14 give the not-found answer for a caller with the grant, v2's being unrecorded (SES-17 step 03). 15 and 16 passing mean the template is not evaluated; a denial names its ARN, and 17 tells the same from the Deny side. 19, 21 and 22 denied on the set mean a default set is evaluated, as AWS's guide says, and understudy must then ask about it; passing, with 23 passing too, means it is not. 20 tells the same from the Deny side. 25 to 27 give what AWS answers an empty set name to a caller allowed the send on every set: a validation error, the not-found answer, which is understudy's, or a `MessageId`, the name ignored. 28 denied on `configuration-set/` means AWS forms the nameless ARN and asks about it; understudy asks about the identity alone. 31 denied means a recipient's identity is evaluated in the sandbox, as AWS's guide says, and the denial names the ARN evaluated; passing means it is not, as understudy has it. 32 names which of the two identities is refused first, 33 tells the same as 31 from the Deny side, and 34 must pass. 35 and 36 repeat 31 for v1 and a raw send. 37 shows whether a simulator recipient needs more than the sender's identity. Record the answers in [iam-enforcement-surfaces.md](iam-enforcement-surfaces.md) 10.6 with the fixture paths. Cost: under USD 0.01 when `$M` is verified (each authorized send goes to the simulator or to `$M2`), else 0; 20 min. Teardown:

```sh
aws sesv2 put-email-identity-configuration-set-attributes --email-identity "$M"
aws sesv2 delete-configuration-set --configuration-set-name "$P-cs"
aws sesv2 delete-configuration-set --configuration-set-name "$P-cs2"
aws sesv2 delete-email-template --template-name "$P-tpl"
aws iam delete-role-policy --role-name "$P-ses-cs" --policy-name send
aws iam delete-role --role-name "$P-ses-cs"
aws ses delete-identity --identity "$M2"   # optional: keep it for the next session
rm -f "$REC/_work/SES-34/header.eml" "$REC/_work/SES-34/plain.eml" "$REC/_work/SES-34/empty.eml" "$REC/_work/SES-34/recipient.eml"
```

**SES-35: listing order, and paging while the listing changes.** Settles the UNVERIFIED points of 5.3 and `ses.list.paging`: the order `ListTemplates` and `ListConfigurationSets` list in (the names below are created out of name order; steps 01 and 11); whether a page skips a template that existed throughout when one already listed is deleted before it (step 03), or repeats one when a template is created in between (step 04 against step 05); what a token answers that is no token, that another listing issued, and that was issued before the template after it was deleted (steps 06 to 08); and the deletion case for identities and for a v2 listing (steps 09, 10, 12 and 13). `--no-paginate` keeps the CLI from following `NextToken` itself, and with it `--max-items` and `--next-token` are the operation's own members.

```sh
for n in q c x a m; do
  aws ses create-template --template "{\"TemplateName\":\"$P-$n\",\"TextPart\":\"t\"}"
  aws ses create-configuration-set --configuration-set "Name=$P-$n"
  aws ses verify-domain-identity --domain "$P-$n.example.org" >/dev/null
done
out() { sed '$d' "$REC/$1.out"; }   # what a rec step's CLI printed, without the exit line
rec SES-35/01-templates-all aws ses list-templates --no-paginate --max-items 100
rec SES-35/02-templates-page1 aws ses list-templates --no-paginate --max-items 2
T=$(out SES-35/02-templates-page1 | jq -r .NextToken)
aws ses delete-template --template-name "$(out SES-35/02-templates-page1 | jq -r '.TemplatesMetadata[0].Name')"
rec SES-35/03-templates-page2-after-delete aws ses list-templates --no-paginate --max-items 2 --next-token "$T"
T2=$(out SES-35/03-templates-page2-after-delete | jq -r .NextToken)
aws ses create-template --template "{\"TemplateName\":\"$P-new\",\"TextPart\":\"t\"}"
rec SES-35/04-templates-rest-after-create aws ses list-templates --no-paginate --max-items 100 --next-token "$T2"
rec SES-35/05-templates-all-after aws ses list-templates --no-paginate --max-items 100
rec SES-35/06-token-forged aws ses list-templates --no-paginate --next-token forged
I=$(aws ses list-identities --no-paginate --max-items 1 | jq -r .NextToken)
rec SES-35/07-token-foreign aws ses list-templates --no-paginate --next-token "$I"
aws ses delete-template --template-name "$(out SES-35/03-templates-page2-after-delete | jq -r '.TemplatesMetadata[0].Name')"
rec SES-35/08-token-before-deleted aws ses list-templates --no-paginate --max-items 2 --next-token "$T"
rec SES-35/09-identities-page1 aws ses list-identities --no-paginate --identity-type Domain --max-items 2
I=$(out SES-35/09-identities-page1 | jq -r .NextToken)
aws ses delete-identity --identity "$(out SES-35/09-identities-page1 | jq -r '.Identities[0]')"
rec SES-35/10-identities-page2-after-delete aws ses list-identities --no-paginate --identity-type Domain --max-items 2 --next-token "$I"
rec SES-35/11-sets-all aws ses list-configuration-sets --no-paginate --max-items 100
v2 SES-35/12-v2-templates-page1 GET '/v2/email/templates?PageSize=2'
body() { tail -n 1 "$REC/$1.http"; }   # the JSON body a v2 step received
V=$(body SES-35/12-v2-templates-page1 | jq -r .NextToken)
aws sesv2 delete-email-template --template-name "$(body SES-35/12-v2-templates-page1 | jq -r '.TemplatesMetadata[0].TemplateName')"
v2 SES-35/13-v2-templates-page2-after-delete GET "/v2/email/templates?PageSize=2&NextToken=$(jq -rn --arg t "$V" '$t|@uri')"
```
In `notes.md`, write the creation order beside the order steps 01 and 11 list, and for steps 03, 04, 10 and 13 the names each page holds against the names that existed throughout. The account's other templates, sets and identities are in the pages too: list them before step 01 and leave them out of the comparison. If step 02 returns no `NextToken`, the account holds too few templates for a second page: stop and note it. Cost 0, 5 min. Teardown: shared (the names match the prefix filter), plus `aws ses delete-configuration-set` for each `$P-` set.

### 12.3 Results of 2026-11-03

Recorded in us-east-2 from a sandbox account (`ProductionAccessEnabled` false, quota 200 and 1, plan `ESSENTIALS`) with no verified identity and no readable mailbox: `$M` was `us1103-me@example.com`, which stayed `Pending`, so every step that sends from `$M` is n/a. Fixtures and per-step verdicts are under `testdata/parity/ses/<case>/`; the v1 steps of the cases marked replayed run in `internal/parity` (the v2 REST steps are skipped until the replayer routes REST).

| Case | Result | Still UNVERIFIED, and why |
|---|---|---|
| SES-00 | step 01 recorded (replayed); step 02 read `Pending` | verification of `$M`: needs a mailbox click |
| SES-01, SES-02 | recorded, match (SES-01 replayed) | |
| SES-03 | steps 00, 02, 03 recorded; the order differs from senders first (6.1; replayed) | steps 01 and 04 (`Reply-To`): send from `$M` |
| SES-04 | empty `Source` and `VerifyEmailIdentity` texts recorded, differ (4.6; replayed) | the address loop: sends from `$M` |
| SES-05, SES-06, SES-07 | n/a | all: send from `$M` |
| SES-08 | recorded (5.3, 9.1; replayed) | |
| SES-09 | n/a | all: needs a mailbox click |
| SES-10, SES-11 | recorded (5.3, 5.4; replayed, v1 steps) | |
| SES-12, SES-13, SES-14 | recorded (2.3, 5.3, 5.4); not replayed, every step crossing the APIs or listing is v2 REST or depends on the account's other identities | |
| SES-15 | recorded, `GetAccount` differs from the old coverage note (6.3; step 02 replayed) | |
| SES-16 | recorded; 256 characters pass (4.5; replayed) | 257 characters |
| SES-17 | step 02 recorded (6.4; replayed, differs while configuration sets answer NotImplemented) | steps 01, 03, 04: send from `$M` |
| SES-18 | steps 01, 02, 03, 05, 06 recorded (7; replayed, v1 steps); 02 and 06 hit the recipe flaw fixed above | the `AlreadyExists` texts; steps 04 and 07: send from `$M` |
| SES-19 | n/a | all: send from `$M` |
| SES-20 | step 03 recorded (4.2; replayed) | steps 01, 02, 04 (`ses.raw.envelope`): `From: $M` |
| SES-21, SES-22 | n/a | all: send from `$M`; SES-22 also needs an inbox |
| SES-23 | step 03 recorded (4.4) | steps 01 and 02: send from `$M` |
| SES-24 | recorded (3.1, 3.2; replayed) | |
| SES-25 | n/a | needs a domain whose DNS the recorder controls |
| SES-26 | n/a | needs an account with production access |
| SES-27 | step 01 recorded (replayed); step 02 deferred | the 25-hour wait; the identity was deleted in the teardown, so a later session restarts at step 01 |
| SES-28 | recorded; message and v2 key differ (11.4) | |
| SES-29 | `MaxItems` and template-size cases recorded (11.5, 7; replayed) | message size, line length, MIME parts: `From: $M`; 500,000 against 512,000 bytes |

### 12.4 Re-record with a verified, readable mailbox

Every "send from `$M`" and "mailbox click" gap in the 12.3 table closes once `$M` is an address whose inbox you can read. No recipe changes: rerun the steps below from their cases in 12.2, in this order, after the 12.1 setup and the gate. About 60 minutes, at most USD 0.003 without SES-22 and USD 0.025 with it.

```sh
rec SES-00/01-verify-me aws ses verify-email-identity --email-address "$M"
# open the verification link in that inbox, then:
until [ "$(aws ses get-identity-verification-attributes --identities "$M" \
  --query "VerificationAttributes.\"$M\".VerificationStatus" --output text)" = Success ]; do sleep 10; done
rec SES-00/02-me-verified aws ses get-identity-verification-attributes --identities "$M"
```

Do not go past the gate while `$M` reads `Pending`: every step below would record the unverified-sender rejection again, as on 2026-11-03.

| Case | Steps to run | What each settles (the line it marks) |
|---|---|---|
| SES-03 | 01, 04 | recipient-only failures (6.1); whether an unverified `Reply-To` is checked (6.1, section 10) |
| SES-04 | the address loop | the v1 and v2 invalid-address texts (4.6, 11.5) |
| SES-05 | all | no recipients and an empty `Body` (4.1, 4.6) |
| SES-06 | all | the 51-recipient text (4.1) |
| SES-07 | all | the `MessageId` format of each API (4.7, `ses.message-id.format`) |
| SES-09 | all, last among the sending cases | repeat verification and the legacy list (5.3) |
| SES-17 | 01, 03, 04 | configuration set against the other checks (6.4, `ses.send.check-order`) |
| SES-18 | 04, 07, and 02 and 06 as amended | the template send texts and the `AlreadyExists` texts (7) |
| SES-19 | all | simulator matching and labeled recipients (6.2); `labeled-me` lands in the inbox |
| SES-20 | 01, 02, 04 | the raw envelope (4.2, `ses.raw.envelope`) |
| SES-21 | all | the send-rate burst and status (6.3, `ses.quota.send-rate`) |
| SES-23 | 01, 02 | the v2 content-shape texts (4.4) |
| SES-29 | message size, line length, MIME parts | those limits' texts (11.5) |
| SES-22 (optional) | all | the daily-quota code and status (6.3); 201 messages to the inbox |

For the steps that deliver to the inbox (SES-19 `labeled-me`, SES-22), save the received message's full source from the mail client as `$REC/<case>/<step>-received.txt` beside the capture (`.txt`, a side observation `scripts/distill-parity` copies; it refuses other extensions): its `Message-ID`, `Date` and `Return-Path` show what SES wrote (4.2). It carries your address and your mail provider's headers: replace the address with `me@example.com` and drop the provider's `Received` lines before anything leaves your machine. Then update the 12.3 table, mark each settled line recorded with its fixture path, and run the shared teardown.

[m1]: https://github.com/aws/api-models-aws/blob/1cfdfb4bb9ea858e65623e66d73af04bec353201/models/ses/service/2010-12-01/ses-2010-12-01.json
[m2]: https://github.com/aws/api-models-aws/blob/1cfdfb4bb9ea858e65623e66d73af04bec353201/models/sesv2/service/2019-09-27/sesv2-2019-09-27.json
[m1-sig]: https://github.com/aws/api-models-aws/blob/1cfdfb4bb9ea858e65623e66d73af04bec353201/models/ses/service/2010-12-01/ses-2010-12-01.json#L6495
[m2-sig]: https://github.com/aws/api-models-aws/blob/1cfdfb4bb9ea858e65623e66d73af04bec353201/models/sesv2/service/2019-09-27/sesv2-2019-09-27.json#L13539
[m2-old]: https://github.com/aws/api-models-aws/blob/a877f97c8964bc3d6a195c68188665ae636acb65/models/sesv2/service/2019-09-27/sesv2-2019-09-27.json
[m2-new]: https://github.com/aws/api-models-aws/blob/430b75cb8ac99333756768b446fafc02ce5a356c/models/sesv2/service/2019-09-27/sesv2-2019-09-27.json
[go-cl]: https://github.com/aws/aws-sdk-go-v2/blob/404700d41c3f8becfc6188a279a1cdee192badc3/service/sesv2/CHANGELOG.md
[go-schema]: https://github.com/aws/aws-sdk-go-v2/blob/404700d41c3f8becfc6188a279a1cdee192badc3/service/sesv2/schemas/schemas.go#L459-L464
[go-schema-76]: https://github.com/aws/aws-sdk-go-v2/blob/service/sesv2/v1.76.0/service/sesv2/schemas/schemas.go#L459-L463
[tf-gomod]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/go.mod#L262
[tf-v2-sweep]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/sweep.go#L26-L29
[tf-ei]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/email_identity.go#L46-L73
[tf-ei-find]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/email_identity.go#L75-L148
[tf-ei-del]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/email_identity.go#L98-L113
[tf-ei-arn]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/email_identity.go#L146-L148
[tf-di]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/domain_identity.go#L41-L98
[tf-div]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/domain_identity_verification.go#L47-L106
[tf-ei-ds]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/email_identity_data_source.go#L48
[tf-notif]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/identity_notification_topic.go#L196-L225
[tf-tmpl]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/template.go#L44-L63
[tf-tmpl-all]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/template.go#L27-L210
[tf-v2]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/email_identity.go#L137-L166
[tf-v2-read]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/email_identity.go#L168-L291
[tf-v2-upd]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/email_identity.go#L206-L243
[tf-v2-del]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/email_identity.go#L245-L263
[tf-v2-arn]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/email_identity.go#L358-L360
[tf-v2-test]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/email_identity_test.go#L23-L89
[tf-v2-test-key]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/email_identity_test.go
[tf-v2-tags]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/tags_gen.go#L26-L130
[tf-cs-create]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/configuration_set.go#L101-L173
[tf-cs-read]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/configuration_set.go#L175-L217
[tf-cs-del]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/ses/configuration_set.go#L278-L297
[tf-v2-cs]: https://github.com/hashicorp/terraform-provider-aws/blob/v6.68.0/internal/service/sesv2/configuration_set.go#L33-L498
[lss]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.snapshot.json
[lsv]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.validation.json
[ls-tags]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.snapshot.json#L592-L735
[ls-tags-val]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.validation.json#L35-L85
[ls-tags-test]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.py#L886-L923
[ls-special]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.py#L925-L953
[ls-raw-test]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.py#L1162-L1170
[ls-raw-val]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.validation.json#L89-L97
[ls-quota]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.snapshot.json#L905-L918
[ls-quota-test]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.py#L234-L289
[ls-tmpl]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.snapshot.json#L736-L807
[ls-cs]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.snapshot.json#L494-L590
[ls-cs-test]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.py#L840-L854
[ls-event]: https://github.com/localstack/localstack/blob/8b9a79f05846835cf4dff63ab7eefdde9df83783/tests/aws/services/ses/test_ses.snapshot.json#L2-L186
[boto2]: https://github.com/boto/boto/blob/5506aba84638f921bc84b125f78d5e1c600d14fb/boto/ses/connection.py#L130-L170
[c-ymir]: https://github.com/ymirapp/wordpress-plugin/blob/9b795d6ce73e2cc2777bd0f6fb1f6f4f90a15f09/tests/Unit/CloudProvider/Aws/SesClientTest.php#L74-L100
[c-smtp]: https://github.com/sisimai/p5-sisimai/blob/783a1d307ee276e56bd23057bd6bde61eacc2edc/set-of-emails/maildir/bsd/lhost-postfix-77.eml#L54-L57
[c-pdx]: https://github.com/sisimai/p5-sisimai/blob/ebc1e516dcb7dd8d221bafd3a7a8a3ebbe3191d8/set-of-emails/maildir/bsd/lhost-amazonses-13.eml#L40
[c-iad]: https://github.com/akhan619/laravel-ses-event-manager/blob/1c3bccd1f8cd94eddfd1e1b65824d7a24d87f0db/tests/Feature/Implementations/EventManagerSubscriptionTest.php#L95-L99
[c-dub]: https://github.com/Aerendir/bundle-aws-ses-monitor/blob/2f54e15e08e83c29923fbd333b9849e75aea674d/tests/Helper/MessageHelperTest.php#L47-L48
[ex-js]: https://github.com/awsdocs/aws-doc-sdk-examples/blob/a352b0479dfad38b850d4daed9e28de4020aa30e/javascriptv3/example_code/ses/src/ses_sendemail.js#L17-L64
[ex-js-dir]: https://github.com/awsdocs/aws-doc-sdk-examples/tree/a352b0479dfad38b850d4daed9e28de4020aa30e/javascriptv3/example_code/ses/src
[ex-js-att]: https://github.com/awsdocs/aws-doc-sdk-examples/blob/a352b0479dfad38b850d4daed9e28de4020aa30e/javascriptv3/example_code/ses/src/send-with-attachments.js#L7-L14
[ex-py]: https://github.com/awsdocs/aws-doc-sdk-examples/tree/a352b0479dfad38b850d4daed9e28de4020aa30e/python/example_code
[bc-pag1]: https://github.com/boto/botocore/blob/90ffd2092716bd2792a7eceb0dedfb59af833496/botocore/data/ses/2010-12-01/paginators-1.json
[bc-pag2]: https://github.com/boto/botocore/blob/90ffd2092716bd2792a7eceb0dedfb59af833496/botocore/data/sesv2/2019-09-27/paginators-1.json
[d-sandbox]: https://docs.aws.amazon.com/ses/latest/dg/request-production-access.html
[d-err]: https://docs.aws.amazon.com/ses/latest/dg/troubleshoot-error-messages.html
[d-sim]: https://docs.aws.amazon.com/ses/latest/dg/send-an-email-from-console.html#send-email-simulator
[d-ident]: https://docs.aws.amazon.com/ses/latest/dg/creating-identities.html
[d-dkim]: https://docs.aws.amazon.com/ses/latest/dg/send-email-authentication-dkim.html
[d-dkim-easy]: https://docs.aws.amazon.com/ses/latest/dg/send-email-authentication-dkim-easy-managing.html
[d-gr-dkim]: https://docs.aws.amazon.com/general/latest/gr/ses.html
[d-ident-email]: https://docs.aws.amazon.com/ses/latest/dg/creating-identities.html#default-config-set-at-create-api
[d-quotas]: https://docs.aws.amazon.com/ses/latest/dg/quotas.html
[d-raw]: https://docs.aws.amazon.com/ses/latest/dg/send-email-raw.html
[d-xses]: https://docs.aws.amazon.com/ses/latest/dg/event-publishing-send-email.html
[d-tmpl]: https://docs.aws.amazon.com/ses/latest/dg/send-personalized-email-api.html
[d-tmpl-adv]: https://docs.aws.amazon.com/ses/latest/dg/send-personalized-email-advanced.html
[d-tags]: https://docs.aws.amazon.com/ses/latest/dg/monitor-using-event-publishing.html
[d-notif]: https://docs.aws.amazon.com/ses/latest/dg/notification-examples.html
[d-cs]: https://docs.aws.amazon.com/ses/latest/dg/using-configuration-sets.html
[d-cs-manage]: https://docs.aws.amazon.com/ses/latest/dg/managing-configuration-sets.html
[d-ce1]: https://docs.aws.amazon.com/ses/latest/APIReference/CommonErrors.html
[d1-list]: https://docs.aws.amazon.com/ses/latest/APIReference/API_ListIdentities.html
[d1-ct]: https://docs.aws.amazon.com/ses/latest/APIReference/API_CreateTemplate.html
[d1-gt]: https://docs.aws.amazon.com/ses/latest/APIReference/API_GetTemplate.html
[d2-send]: https://docs.aws.amazon.com/ses/latest/APIReference-V2/API_SendEmail.html
[d-blog]: https://aws.amazon.com/blogs/messaging-and-targeting/how-to-handle-a-throttling-maximum-sending-rate-exceeded-error/
[d-price]: https://aws.amazon.com/ses/pricing/
