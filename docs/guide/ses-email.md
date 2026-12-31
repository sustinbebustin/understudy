# SES

understudy emulates SES v1 (`aws ses`) and v2 (`aws sesv2`) over one store, so an identity created with one API is read by the other. It sends no mail. An accepted send is recorded instead, and a test reads it back through the admin API or `understudy ses messages`. No delivery, bounce or complaint event or notification is produced, because nothing was delivered.

What each operation supports is on [the coverage page](../coverage.md#ses). Configuration sets are stored and checked by name on sends, but nothing they configure takes effect. Event destinations, receipt rules and sending authorization answer 501.

The `aws` commands below run with `eval "$(understudy env)"` in effect, against `understudy serve --clock frozen@2026-10-30T09:00:00Z` with this `understudy.json`:

```json
{"ses": {"verifiedIdentities": ["sender@example.com", "example.org"]}}
```

## Verifying an address

A new identity is `Pending`, as on AWS, and the verification email SES would send is recorded as a message of kind `verification`:

```sh
aws ses verify-email-identity --email-address me@example.com
aws ses get-identity-verification-attributes --identities me@example.com
understudy ses messages --to me@example.com
```

```text
{
    "VerificationAttributes": {
        "me@example.com": {
            "VerificationStatus": "Pending"
        }
    }
}
ACCEPTED              KIND          OPERATION                MESSAGE ID                                                    FROM                     TO              SUBJECT
2026-10-30T09:00:00Z  verification  ses.VerifyEmailIdentity  010001a18c099280-9716e924-ab4f-46d0-9631-b7bf8834b094-000000  no-reply-aws@amazon.com  me@example.com  Amazon Web Services - Email Address Verification Request in region us-east-1
```

Its text body carries a link under `/_understudy/ses/VerificationLink`. Opening it is the owner clicking the link in the email:

```sh
link=$(understudy ses messages --to me@example.com --output json \
  | jq -r '.messages[0].text.data' | grep -o 'http://[^ ]*VerificationLink[^ ]*')
curl -s "$link"
aws ses get-identity-verification-attributes --identities me@example.com
```

```text
understudy verified the SES identity me@example.com.
{
    "VerificationAttributes": {
        "me@example.com": {
            "VerificationStatus": "Success"
        }
    }
}
```

The link is built from the address the client called, as SNS's confirmation links are, so a test in a container reaches it the same way it reaches understudy.

Verification never completes on its own. An address left `Pending` becomes `Failed` 24 hours after its verification email, and a domain 72 hours after it was created, both on the emulator clock:

```sh
aws ses verify-email-identity --email-address late@example.com
understudy clock advance 24h
aws ses get-identity-verification-attributes --identities late@example.com
```

```text
2026-10-31T09:00:00Z frozen
fired 1 timer(s):
  ses.verification-expiry ses arn:aws:ses:us-east-1:000000000000:identity/late@example.com
{
    "VerificationAttributes": {
        "late@example.com": {
            "VerificationStatus": "Failed"
        }
    }
}
```

Each change of status is a `state-change` event in [the journal](journal.md) on the identity's ARN.

## Identities you own: `ses.verifiedIdentities`

Domains have no email to click, and understudy never looks up DNS. The `ses.verifiedIdentities` file key lists identities that start `Success` when they are created, in any account and region: exact addresses (case-sensitive), domains (case-insensitive) and `*@domain` patterns. Listing an identity is your statement that you own it; understudy checks nothing else.

```sh
aws ses verify-domain-identity --domain example.org
aws ses get-identity-verification-attributes --identities example.org
```

```text
{
    "VerificationToken": "1//B3aLVzs7DZfYtlErMe9uEmebwIV2jTN3Zdn8r0VA="
}
{
    "VerificationAttributes": {
        "example.org": {
            "VerificationStatus": "Success",
            "VerificationToken": "1//B3aLVzs7DZfYtlErMe9uEmebwIV2jTN3Zdn8r0VA="
        }
    }
}
```

The list applies when an identity is created, and an identity verified this way gets no verification email. An entry in any other form stops `serve`, which names it.

### Terraform's 45-minute wait

`aws_ses_domain_identity_verification` polls until the domain reads `Success`, for up to 45 minutes. A domain understudy cannot verify stays `Pending`, so the apply waits out the whole timeout and then fails. List every domain such a resource names in `ses.verifiedIdentities`, and the resource completes at once. `aws_ses_email_identity` and `aws_sesv2_email_identity` do not wait: the provider accepts a `Pending` identity.

### DKIM attributes of a v2 domain

A domain made with `CreateEmailIdentity` gets three DKIM tokens. `GetEmailIdentity` returns them with `SigningHostedZone`, the zone their CNAME records point into:

```sh
aws sesv2 create-email-identity --email-identity shop.example.org \
  --dkim-signing-attributes NextSigningKeyLength=RSA_1024_BIT
aws sesv2 get-email-identity --email-identity shop.example.org --query DkimAttributes
```

```text
{
    "SigningEnabled": true,
    "Status": "PENDING",
    "Tokens": [
        "gyahg1dfb446zr178lv4fm6q9yurxegw",
        "92aojbxnjzgc96lejijo8wy02w8rm4sc",
        "pnrmli2k177fbcchiqxuwzl9ssx373a6"
    ],
    "SigningHostedZone": "dkim.amazonses.com",
    "SigningAttributesOrigin": "AWS_SES",
    "NextSigningKeyLength": "RSA_1024_BIT",
    "CurrentSigningKeyLength": "RSA_1024_BIT",
    "LastKeyGenerationTimestamp": "2026-12-26T21:47:30.558000+00:00"
}
```

understudy signs nothing and queries no DNS, so the DKIM status stays `PENDING`. `PutEmailIdentityDkimSigningAttributes` stores a key length, which reads back as `NextSigningKeyLength`, or a Bring Your Own DKIM selector, and changes neither the status, the tokens nor `CurrentSigningKeyLength`. Terraform's `next_signing_key_length` can therefore change in place. [How understudy differs from AWS](differences.md#ses) lists what is not recorded.

## The sandbox

Each account and region starts in the sandbox, as on AWS. The sender must be verified, and so must every recipient unless it is a mailbox simulator address such as `success@simulator.amazonses.com`:

```sh
aws ses verify-email-identity --email-address sender@example.com
aws ses send-email --from sender@example.com --destination ToAddresses=someone@example.net \
  --message 'Subject={Data=Hi},Body={Text={Data=Hello}}'
aws ses send-email --from sender@example.com --destination ToAddresses=success@simulator.amazonses.com \
  --message 'Subject={Data=Hi},Body={Text={Data=Hello}}'
```

```text
An error occurred (MessageRejected) when calling the SendEmail operation: Email address is not verified. The following identities failed the check in region US-EAST-1: someone@example.net
{
    "MessageId": "010001a18c099280-7f90af8b-7d6c-4688-a51f-191e0eacd8d0-000000"
}
```

A simulator address is accepted and recorded with its scenario, but does not count toward the quota. In the sandbox the quota is 200 recipients a day at 1 a second; the rate is not enforced.

```sh
aws ses get-send-quota
```

```text
{
    "Max24HourSend": 200.0,
    "MaxSendRate": 1.0,
    "SentLast24Hours": 0.0
}
```

## Production access

`"productionAccess": true` under `ses` takes every account and region out of the sandbox. The recipient check stops, while the sender check still applies:

```json
{"ses": {"verifiedIdentities": ["sender@example.com"], "productionAccess": true}}
```

```sh
aws ses verify-email-identity --email-address sender@example.com
aws ses send-email --from sender@example.com --destination ToAddresses=someone@example.net \
  --message 'Subject={Data=Hi},Body={Text={Data=Hello}}'
aws ses get-send-quota
```

```text
{
    "MessageId": "010001a18c099280-9716e924-ab4f-46d0-9631-b7bf8834b094-000000"
}
{
    "Max24HourSend": -1.0,
    "MaxSendRate": 14.0,
    "SentLast24Hours": 1.0
}
```

To lift the sandbox for some accounts and regions only, give `productionAccess` a list of `{"account", "region"}` pairs. Every other pair keeps the sandbox recipient check and quota, and `get-send-quota` and the v2 `GetAccount` answer per pair:

```json
{"ses": {"productionAccess": [{"account": "000000000000", "region": "us-east-1"}]}}
```

An entry with a missing or malformed account or region, or any value that is not a bool or a list, is refused at start with an error naming `ses.productionAccess` and the entry.

The production quota values, -1 and 14, are not recorded from AWS. `aws sesv2 get-account` reports the same quota with `ProductionAccessEnabled`.

## Pausing account sending

Account sending starts enabled in every account and Region. `aws ses update-account-sending-enabled --no-enabled` pauses it for the caller's account and Region, and `--enabled` resumes it; `aws ses get-account-sending-enabled` and the v2 `GetAccount` `SendingEnabled` member read it back.

While sending is paused, every v1 and v2 send fails and records nothing. v1 answers `AccountSendingPausedException`; v2 answers `SendingPausedException`, the only pause error its model declares. A send naming a missing configuration set still answers `ConfigurationSetDoesNotExist` first, and the pause is checked before the sender and the sandbox. AWS's message text and this position in the check order are not recorded, so both are inferred.

The setting is part of a snapshot and is dropped by a reset of the account and Region.

## Reading messages

`understudy ses messages` lists recorded messages oldest first, filtered by `--to` (any To, Cc, Bcc or envelope recipient), `--from`, `--message-id`, `--account`, `--region` and `--since` (an RFC 3339 emulator time). `--limit` caps how many print, 100 by default.

```sh
understudy ses messages --from sender@example.com
understudy ses messages --from sender@example.com --output json
```

`--follow` prints the matching messages, with no `--limit`, then each new one that matches the same filters as it is accepted, until interrupted (exit 0). With `--output json` it prints one message per line. In a second terminal, after one send already recorded:

```sh
understudy ses messages --to success@simulator.amazonses.com --follow
aws ses send-email --from sender@example.com --to success@simulator.amazonses.com --subject Later --text body
```

```text
ACCEPTED              KIND  OPERATION      MESSAGE ID                                                    FROM                TO                               SUBJECT
2026-10-30T09:00:00Z  send  ses.SendEmail  010001a18c099280-00f1ab18-46fb-4a96-bf56-04d85ceacdf6-000000  sender@example.com  success@simulator.amazonses.com  Hi
2026-10-30T09:00:00Z  send  ses.SendEmail  010001a18c099280-3f3e4793-3187-4fa8-8baf-4391b9d1d782-000000  sender@example.com  success@simulator.amazonses.com  Later
```

```text
ACCEPTED              KIND  OPERATION      MESSAGE ID                                                    FROM                TO                               SUBJECT
2026-10-30T09:00:00Z  send  ses.SendEmail  010001a18c099280-7f90af8b-7d6c-4688-a51f-191e0eacd8d0-000000  sender@example.com  success@simulator.amazonses.com  Hi
{
  "messages": [
    {
      "messageId": "010001a18c099280-7f90af8b-7d6c-4688-a51f-191e0eacd8d0-000000",
      "api": "ses",
      "operation": "SendEmail",
      "requestId": "b7462fb7-0aff-4488-9a2b-ee7e1824e469",
      "account": "000000000000",
      "region": "us-east-1",
      "accepted": "2026-10-30T09:00:00Z",
      "kind": "send",
      "source": "sender@example.com",
      "from": [
        "sender@example.com"
      ],
      "to": [
        "success@simulator.amazonses.com"
      ],
      "envelope": [
        "success@simulator.amazonses.com"
      ],
      "subject": {
        "data": "Hi"
      },
      "text": {
        "data": "Hello"
      },
      "simulator": {
        "success@simulator.amazonses.com": "success"
      }
    }
  ],
  "evicted": 0
}
```

A raw send records its MIME as received (`raw`, base64), and a v2 send its `headers` and `attachments`. `requestId` finds the call with `understudy journal --request-id`. The journal itself keeps no subject, body, attachment or raw MIME.

From a test, read the same messages with `GET /_understudy/v1/ses/messages`, which takes the filters as `to`, `from`, `messageId`, `account`, `region`, `since`, `limit` and `cursor`, or with `admin.Client.SESMessages` in Go. `DELETE` with the same filters clears messages between tests (`admin.Client.ClearSESMessages`). It leaves the quota counter alone, since the mail counts as sent:

```sh
curl -s -X DELETE http://127.0.0.1:4566/_understudy/v1/ses/messages
aws ses get-send-quota
```

```text
{"deleted":1}
{
    "Max24HourSend": -1.0,
    "MaxSendRate": 14.0,
    "SentLast24Hours": 1.0
}
```

The store keeps 10,000 messages per account and region and evicts the oldest; `evicted` counts them. `understudy reset --service ses` clears identities, templates, configuration sets, messages and the counter for both APIs.

## Templated sends

`aws ses send-templated-email`, and `aws sesv2 send-email` with `Template` content (a stored template's name or inline content), render `{{name}}` and dotted paths such as `{{order.id}}` from the template data. SES renders with Handlebars; understudy renders only that subset. Each of these leaves its part unrendered and is listed under `template.gaps`:

- Any other construct: `{{#if}}`, `{{#each}}`, `{{{raw}}}`, partials.
- A value the data lacks.
- A string holding a character Handlebars escapes: `&`, `<`, `>`, `"`, `'`, `=` and the backtick.
- A value that is not a string, boolean or integer.

What SES renders for the last three is not recorded. The send is accepted either way, as on AWS, which accepts before it renders:

```sh
aws ses create-template --template '{"TemplateName":"welcome","SubjectPart":"Hi {{name}}","TextPart":"Your order {{order.id}} has shipped.","HtmlPart":"{{#if vip}}<p>Thanks!</p>{{/if}}"}'
aws ses send-templated-email --source sender@example.com --destination ToAddresses=success@simulator.amazonses.com \
  --template welcome --template-data '{"name":"Ana","order":{"id":"A-17"}}'
understudy ses messages --output json | jq '.messages[0] | {subject, text, html, gaps: [.template.gaps[] | {part, tag}]}'
```

```text
{
    "MessageId": "010001a18c099280-9716e924-ab4f-46d0-9631-b7bf8834b094-000000"
}
{
  "subject": {
    "data": "Hi Ana"
  },
  "text": {
    "data": "Your order A-17 has shipped."
  },
  "html": null,
  "gaps": [
    {
      "part": "html",
      "tag": "{{#if vip}}"
    },
    {
      "part": "html",
      "tag": "{{/if}}"
    }
  ]
}
```

`template` also carries the template's parts as used and the data as given. A template the account and region do not hold is `TemplateDoesNotExist` (v2: `NotFoundException`), and nothing is recorded.

v1 and v2 templates are one store: `aws sesv2 create-email-template` makes a template `aws ses send-templated-email` can use, and `aws ses create-template` one that v2 `Template` content can name. v2 templates also carry tags, read and changed through the template's ARN:

```sh
aws sesv2 create-email-template --template-name greeting \
  --template-content '{"Subject":"Hi {{name}}","Text":"Dear {{name}}"}' --tags Key=team,Value=mail
aws sesv2 list-tags-for-resource --resource-arn arn:aws:ses:us-east-1:000000000000:template/greeting
```

```json
{
    "Tags": [
        {
            "Key": "team",
            "Value": "mail"
        }
    ]
}
```

A v2 template operation on a template the account and region do not hold is `NotFoundException`, `DeleteEmailTemplate` included; v1 `DeleteTemplate` of one succeeds.

Templates list in creation order, 10 to a page unless the call asks for another size. A page's `NextToken` names the template the next page starts at, so a teardown loop that deletes each page as it reads it reaches every template, and one created meanwhile is not listed twice. The pages below are those of a store that holds no other template, so `welcome` and `greeting` from above go first:

```sh
for n in welcome greeting; do aws ses delete-template --template-name "$n"; done
for n in invoice receipt reminder; do aws ses create-template --template "TemplateName=$n,TextPart=Hello"; done
aws ses list-templates --no-paginate --max-items 2
```

```json
{
    "TemplatesMetadata": [
        {
            "Name": "invoice",
            "CreatedTimestamp": "2026-10-30T09:00:00+00:00"
        },
        {
            "Name": "receipt",
            "CreatedTimestamp": "2026-10-30T09:00:00+00:00"
        }
    ],
    "NextToken": "djF8c2VzLkxpc3RUZW1wbGF0ZXN8MDAwMDAwMDAwMDAwMDAwMDAwMDU"
}
```

The token's text depends on the templates the store has held, deleted ones included, so take it from the page:

```sh
token=$(aws ses list-templates --no-paginate --max-items 2 | jq -r .NextToken)
aws ses delete-template --template-name invoice
aws ses list-templates --no-paginate --max-items 2 --next-token "$token"
```

```json
{
    "TemplatesMetadata": [
        {
            "Name": "reminder",
            "CreatedTimestamp": "2026-10-30T09:00:00+00:00"
        }
    ]
}
```

The identity and configuration set listings page the same way, and each API's listing reads only the tokens its own pages issued. The token is understudy's own and opaque: treat it as AWS's, a value to pass back unread. What AWS lists when templates change between pages is unrecorded ([differences](differences.md#ses)).

## Configuration sets

An identity can carry a default set: `CreateEmailIdentity` takes `ConfigurationSetName` (the set must exist), `PutEmailIdentityConfigurationSetAttributes` sets or clears it, and `GetEmailIdentity` returns it. A send that names no set records the default of its sender, but only when that identity is verified; an address's default overrides its domain's, and a set named in the request or in `X-SES-CONFIGURATION-SET` always wins. A default naming a set that was deleted since applies nothing (inferred).

A configuration set made with either API is one store, as identities and templates are. A send names one with `ConfigurationSetName`, or a raw send with the `X-SES-CONFIGURATION-SET` header. A set the account and region do not hold is refused before the sender is checked, as on AWS, and a set that exists is recorded on the message as `configurationSet`:

```sh
aws ses create-configuration-set --configuration-set Name=orders
aws sesv2 list-configuration-sets
aws ses send-email --from sender@example.com --destination ToAddresses=success@simulator.amazonses.com \
  --message 'Subject={Data=Hi},Body={Text={Data=Hello}}' --configuration-set-name orders
aws ses send-email --from sender@example.com --destination ToAddresses=success@simulator.amazonses.com \
  --message 'Subject={Data=Hi},Body={Text={Data=Hello}}' --configuration-set-name missing
understudy ses messages --output json | jq '.messages[-1] | {operation, configurationSet}'
```

```text
{
    "ConfigurationSets": [
        "orders"
    ]
}
{
    "MessageId": "010001a18c099280-9716e924-ab4f-46d0-9631-b7bf8834b094-000000"
}

aws: [ERROR]: An error occurred (ConfigurationSetDoesNotExist) when calling the SendEmail operation: Configuration set <missing> does not exist.
{
  "operation": "SendEmail",
  "configurationSet": "orders"
}
```

The send's journal event touches the set's ARN beside the sender's. v2 answers a missing set with `NotFoundException` and the same text; AWS's v2 answer is not recorded.

Nothing a set configures takes effect: no events are published, and tracking, reputation, delivery and suppression options change nothing. v2 `create-configuration-set` stores the options it is given, and `get-configuration-set` echoes them with the set's tags:

```sh
aws sesv2 create-configuration-set --configuration-set-name marketing \
  --sending-options SendingEnabled=false --tags Key=team,Value=mail
aws sesv2 get-configuration-set --configuration-set-name marketing
```

```json
{
    "ConfigurationSetName": "marketing",
    "SendingOptions": {
        "SendingEnabled": false
    },
    "Tags": [
        {
            "Key": "team",
            "Value": "mail"
        }
    ]
}
```

`SendingEnabled` false still lets sends through. The option setters (`PutConfigurationSet*`, `UpdateConfigurationSet*`) and event destinations answer 501, so Terraform's `aws_ses_configuration_set` and `aws_sesv2_configuration_set` apply as long as no option changes after creation. An account and region hold up to 10,000 sets, and a name has up to 64 ASCII letters, digits, `-` and `_`.

## Policies on sends

Under `--iam-enforce enforce` or `advise` ([Policies](policy.md)), a send is authorized as `ses:SendEmail` (v2 Raw content as `ses:SendRawEmail`, v1 `SendTemplatedEmail` as `ses:SendTemplatedEmail`) on the sender's identity, and a denied send answers SES's own text: `User '<principal arn>' is not authorized to perform 'ses:SendEmail' on resource '<arn>'`, the ARN that of the identity or of the configuration set below.

A send that names a configuration set, by `ConfigurationSetName` or a raw message's `X-SES-CONFIGURATION-SET` header, is authorized on the set as well: `arn:aws:ses:<region>:<account>:configuration-set/<name>`. The policy needs the action on both, as the policy AWS's guide gives an application has it. A user allowed `ses:Send*` on `identity/sender@example.com` alone sends without a set and is refused with one:

```sh
aws sesv2 send-email --from-email-address sender@example.com --destination ToAddresses=success@simulator.amazonses.com \
  --content 'Simple={Subject={Data=Hi},Body={Text={Data=Hello}}}' --configuration-set-name orders
```

```text
aws: [ERROR]: An error occurred (AccessDeniedException) when calling the SendEmail operation: User 'arn:aws:iam::000000000000:user/identity-only' is not authorized to perform 'ses:SendEmail' on resource 'arn:aws:ses:us-east-1:000000000000:configuration-set/orders'
```

The same holds for v1 `SendEmail`, `SendTemplatedEmail` and `SendRawEmail`, and for the header of a raw message. An explicit `Deny` on the set refuses the send too. A user allowed on the identity and on `configuration-set/orders` sends through the set, and `understudy iam policy` writes both resources into the policy it builds from those sends:

```sh
understudy iam policy --principal arn:aws:iam::000000000000:user/app
```

```json
{
    "Version": "2012-10-17",
    "Statement": [
        {
            "Effect": "Allow",
            "Action": [
                "ses:SendEmail",
                "ses:SendRawEmail"
            ],
            "Resource": "arn:aws:ses:us-east-1:000000000000:configuration-set/orders"
        },
        {
            "Effect": "Allow",
            "Action": [
                "ses:SendEmail",
                "ses:SendRawEmail"
            ],
            "Resource": "arn:aws:ses:us-east-1:000000000000:identity/sender@example.com"
        }
    ]
}
```

What is inferred here, not recorded from AWS (the `ses.authorize.configuration-set` switch):

- The identity is asked about first, so a caller allowed neither is refused on the identity. The text of a refusal on the set is the identity's text with the set's ARN.
- A set that does not exist is asked about before it is looked up: without the grant the send is refused on its ARN, and with it the send gets the not-found answer.
- An empty `ConfigurationSetName` or header names no set: the send is asked about on the identity alone and gets the not-found answer, `Configuration set <> does not exist.`
- **An identity's default configuration set is not authorized.** AWS's guide says SES checks permission for the default set "on every send from your domain, even though your code doesn't name it"; an answer on AWS re:Post says it is not evaluated. understudy asks about the identity alone when the send names no set, so under `enforce` it can let through a send AWS refuses, and the policy `understudy iam policy` builds for such a workload lacks the set. If your identity has a default set, grant the send on that set as well. Each such send journals a `check-not-run` advisory naming the set, under every `--iam-enforce` mode:

  ```sh
  understudy journal --kind advisory --resource '*configuration-set/orders'
  ```

  ```text
  25     2026-10-30T09:00:00.000000000Z  advisory       000000000000/us-east-1 check-not-run: understudy did not authorize this send on the default configuration set of its sender's identity: AWS's guide says SES checks permission for that set on every send, an AWS re:Post answer says it is not evaluated, and no recording settles it (iam-enforcement-surfaces.md 10.6, SES-34); the send was accepted, and understudy iam policy leaves the set out
  ```

- **A recipient's identity is not authorized.** AWS's guide says "In the sandbox, SES also checks permissions for recipient identities". understudy asks about the sender's identity alone, so in the sandbox a user allowed the send on `identity/sender@example.com` only, or denied it on the recipient's identity, still sends to a verified recipient where AWS, by that sentence, refuses. Nothing is journaled for it. Grant the send on the recipients' identities as well, or on `identity/*` as AWS's guide does.
- A template is not authorized: a send with a stored template needs nothing on the template's ARN, which AWS lists as a resource of `ses:SendEmail` and `ses:SendTemplatedEmail`.

These condition keys are evaluated:

| Key | Operations | Value |
|---|---|---|
| `ses:ApiVersion` | every operation | `"2"` on v2; `"1"` on v1 (inferred, the `ses.condition.api-version-v1` switch) |
| `ses:FromAddress` | v1 `SendEmail`, `SendTemplatedEmail`; v2 `SendEmail` with Simple or Template content | `Source` or `FromEmailAddress` as written, `+label` and case kept |
| `ses:Recipients` | the same | every `To`, `Cc` and `Bcc` address, multivalued |

An address written as `Name <address>` gives the address alone, and `ReplyToAddresses` are not recipients (inferred, the `ses.condition.address-form` switch). `ses:Recipients` holds several values, so test it with `ForAnyValue` or `ForAllValues`; a plain `StringLike` never matches it, as on AWS. This policy refuses any send that copies an address outside `example.com`:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": "ses:*", "Resource": "*"},
    {"Effect": "Deny", "Action": "ses:SendEmail", "Resource": "*",
     "Condition": {"ForAnyValue:StringNotLike": {"ses:Recipients": "*@example.com"}}}
  ]
}
```

A condition on one of these keys answers 501 `NotImplemented` naming the key under `enforce`, since evaluating it as absent could allow a send AWS denies; under `advise` the call is served and the journal records `condition-key-unsupplied`:

- `ses:FromDisplayName` and `ses:FeedbackAddress`, on every operation.
- `ses:FromAddress` and `ses:Recipients` on v1 `SendRawEmail`, v2 `SendEmail` with Raw content, and the operations that do not send.

## Not implemented

A member or header understudy would have to fake answers `NotImplemented` and names it:

- The sending-authorization ARNs and their `X-SES-*-ARN` headers.
- `TemplateArn` (v1) and `Template.TemplateArn` (v2).
- v2 `ConfigurationOverrides`, `EndpointId`, `TenantName` and `ListManagementOptions`.

The SDKs and the AWS CLI sign a send with `EndpointId` (`--endpoint-id`) with SigV4A, which understudy does not accept, so that send answers `UnknownOperationException` before it reaches SES. Only a SigV4-signed request gets the `NotImplemented` naming `EndpointId`.

Operations the [coverage page](../coverage.md#ses) lists as unbound answer 501:

```text
aws: [ERROR]: An error occurred (NotImplemented) when calling the CreateConfigurationSetEventDestination operation: understudy does not implement ses.CreateConfigurationSetEventDestination. Run 'understudy coverage --service ses' for what is supported; to ask for it, see https://github.com/sustinbebustin/understudy/issues?q=ses.CreateConfigurationSetEventDestination
```
