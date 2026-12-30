# ADR 0021: ec2Query, a second dialect of the Query codec

Status: accepted, 2026-12-30.

## Context

EC2 speaks one protocol, `aws.protocols#ec2Query`, which no other vendored model names. Terraform reaches EC2 for almost every VPC-attached stack: `data "aws_vpc"`, `data "aws_subnets"` and `aws_security_group` in front of a Lambda `vpc_config`. Until now a request signed for `ec2` was answered 501 in a hand-rendered copy of EC2's error shape (ARCHITECTURE.md 6.3).

Smithy defines ec2Query as awsQuery with differences, and the compliance corpus (`aws.protocoltests.ec2#AwsEc2`, 27 request and 26 response cases a server can run) states them:

| | awsQuery | ec2Query |
|---|---|---|
| request key of a member | `xmlName`, else the member name | `ec2QueryName` as written, else `xmlName`, else the member name, the last two with the first letter in upper case |
| request lists | `Key.member.N`, or `Key.N` when flattened | always `Key.N`; a list member's `xmlName` is not used |
| request maps | supported | none in the corpus, and none in the EC2 model |
| success body | `<OpResponse><OpResult>members</OpResult><ResponseMetadata><RequestId/></ResponseMetadata></OpResponse>` | `<OpResponse>members<requestId/></OpResponse>` |
| error body | `<ErrorResponse><Error><Type/><Code/><Message/></Error><RequestId/></ErrorResponse>` | `<Response><Errors><Error><Code/><Message/></Error></Errors><RequestID/></Response>` |
| Content-Type | `text/xml` | `text/xml;charset=UTF-8` |

Everything else is the same: a form POST or a GET naming the operation in `Action` and the service in `Version`, scalar and timestamp formats, and how output structures, lists and namespaces become XML.

## Decision

- `ec2query` is a wire protocol of its own (`ref.EC2Query`) with its own codec, `awsquery.EC2Codec`, in the package of the awsQuery codec. The two codecs share the form decoder, which is told the dialect, and the XML serializer. The precedent is `awsjson`, one package for awsJson 1.0 and 1.1.
- Claim rule 7 asks both codecs. Requests of the two protocols look alike, so the registry indexes Query operations by protocol, `Action` and `Version`, and the `Version` decides: no EC2 request is ever claimed as awsQuery, nor the reverse. Two services of one signing name must still differ in `Version`, whichever of the two protocols each speaks (ADR 0019).
- `ec2QueryName` is an honoured trait, generated into `smithy.Member.EC2QueryName`. Responses never use it.
- The error family is awsQuery's (`awserr.QueryFamily`): `InvalidAction`, `InternalFailure` and the authentication codes keep their Query spelling. The EC2 model has no error shapes, so EC2's own codes are overlay structures.
- A request signed for a registered ec2Query service that no rule claims, such as one with no `Action`, is answered in EC2's error shape, not Coral's 404, since that shape is the only one EC2's clients read a message from.

## Alternatives considered

- A package `ec2query` beside `awsquery`. Rejected: the decoder and serializer, some 900 lines, would be copied or moved to a third package, for two differences in key naming and two envelopes.
- One `Codec` with a dialect field. Rejected: a protocol id selects a codec everywhere else, SQS's unversioned claim and the per-service `ErrorResponse` envelope do not exist in ec2Query, and a zero value of the wrong dialect would compile.
- Keep answering 501 and let users override the provider's data sources. Rejected: it leaves every VPC-attached stack to be edited before it runs locally.

## Consequences

- understudy serves seven wire protocols (ADR 0001, amendment of 2026-12-30).
- Six corpus cases are skipped with a reason in `internal/protocoltest/skips.json`: five assert something about the client, and one expects a `<Message>` its shape does not model.
- Three response cases (the `NaN`, `Infinity` and `-Infinity` outputs) leave the `<requestId>` out of their expected body although every other one has it. understudy always sends it, and the comparator ignores an unexpected one as it ignores awsQuery's `ResponseMetadata`.
