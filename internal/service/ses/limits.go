package ses

import (
	"time"

	"github.com/sustinbebustin/understudy/internal/aws"
)

// The values chosen without a switch (ses.md 11.4, second table). Each names
// the recording case that would settle it; recording one means searching
// this package for its id, since coverage-check cannot flag a constant.

// TagMaxLength is the most characters a message tag name or value may have:
// 256, the model's "256 characters or fewer". SES-16 recorded a name and a
// value of 256 passing, although the third-party-recorded text for 2,100
// says "cannot exceed 255 characters"; that 257 is refused is UNVERIFIED
// (ses.md 4.5, ses.tags.max-length).
const TagMaxLength = 256

// FeedbackIDTagNames are the only "ses:"-prefixed tag names a send accepts
// (ses.md 4.5, third-party-recorded for these two); any other "ses:" name
// fails the charset rule, as SES-16 recorded for ses:feedback-id-c and
// ses:custom (ses.tags.ses-prefix).
func FeedbackIDTagNames() []string {
	return []string{"ses:feedback-id-a", "ses:feedback-id-b"}
}

// EmailVerificationExpiry is how long after its latest verification email a
// Pending email identity turns Failed, and DomainVerificationExpiry how long
// after creation a Pending domain does: 24 and 72 hours are documented
// (ses.md 5.2); that the change is exact rather than at a later periodic
// check is UNVERIFIED (ses.verification.expiry, SES-27).
const (
	EmailVerificationExpiry  = 24 * time.Hour
	DomainVerificationExpiry = 72 * time.Hour
)

// dkimHostedZone is the SigningHostedZone of an Easy DKIM domain in region,
// the zone its DKIM CNAME records point into, from the "DKIM domains" table
// of the AWS General Reference (aws-doc, ses.md 5.4): 17 Regions have a zone
// of their own and every other one dkim.amazonses.com. Only us-east-2 is
// recorded (SES-13), and the developer guide lets the zone "differ between
// identities", so another Region's may (SES-32).
func dkimHostedZone(region aws.Region) string {
	switch name := region.String(); name {
	case "af-south-1", "ap-east-2", "ap-northeast-3", "ap-south-2", "ap-southeast-3", "ap-southeast-4",
		"ap-southeast-5", "ap-southeast-6", "ap-southeast-7", "ca-west-1", "eu-central-2", "eu-south-1",
		"eu-south-2", "il-central-1", "me-central-1", "mx-central-1", "us-gov-east-1":
		return "dkim." + name + ".amazonses.com"
	default:
		return "dkim.amazonses.com"
	}
}

// SimulatorDomain is the mailbox simulator's domain, matched
// case-insensitively; a recipient there is a simulator address only when
// its local part, with any "+label" removed, is exactly one of the
// Scenarios (ses.md 6.2). Other local parts are ordinary recipients, and
// matching is case-sensitive in the local part: both UNVERIFIED
// (ses.simulator.addresses, SES-19).
const SimulatorDomain = "simulator.amazonses.com"

// Scenario is a mailbox simulator outcome, named by its local part
// (ses.md 6.2). A message record maps each simulator recipient to one.
type Scenario string

// The five documented simulator addresses (ses.md 6.2).
const (
	ScenarioSuccess         Scenario = "success"
	ScenarioBounce          Scenario = "bounce"
	ScenarioOOTO            Scenario = "ooto"
	ScenarioComplaint       Scenario = "complaint"
	ScenarioSuppressionList Scenario = "suppressionlist"
)

// Scenarios lists the simulator local parts in the documented order.
func Scenarios() []Scenario {
	return []Scenario{ScenarioSuccess, ScenarioBounce, ScenarioOOTO, ScenarioComplaint, ScenarioSuppressionList}
}

// SandboxRecipientLabels is whether a sandbox recipient "local+label@domain"
// passes when "local@domain" is verified. Labels are documented for senders
// (ses.md 5.1); for recipients it is UNVERIFIED (ses.sandbox.recipient-labels,
// SES-19).
const SandboxRecipientLabels = true

// SendRateEnforced is whether MaxSendRate throttles sends; the limiter's
// burst behavior and status are UNVERIFIED (ses.md 6.3,
// ses.quota.send-rate, SES-21).
const SendRateEnforced = false

// The sending quota of an account and Region. The sandbox values are
// recorded (ses.md 6.3); the production values are UNVERIFIED
// (ses.quota.production, SES-26).
const (
	SandboxMax24HourSend    = 200.0
	SandboxMaxSendRate      = 1.0
	ProductionMax24HourSend = -1.0
	ProductionMaxSendRate   = 14.0
)

// SendCheck is one step of a send's checks.
type SendCheck uint8

// SendCheck values, in the order SendChecks lists them.
const (
	// CheckModelValidation is the generated validation of the input.
	CheckModelValidation SendCheck = iota
	// CheckNotImplemented refuses a member or raw header understudy does
	// not implement.
	CheckNotImplemented
	// CheckTags validates message tags.
	CheckTags
	// CheckAddresses validates every address, then the message: its size,
	// and a raw message's MIME limits.
	CheckAddresses
	// CheckRecipientCount requires 1 to MaxRecipients envelope recipients.
	CheckRecipientCount
	// CheckConfigurationSet requires the configuration set a send names,
	// by member or raw header, to exist.
	CheckConfigurationSet
	// CheckAccountSending refuses every send while account sending is
	// paused.
	CheckAccountSending
	// CheckSenderrequires each sender to be verified.
	CheckSender
	// CheckSandboxRecipients requires each envelope recipient to be
	// verified or a simulator address, in the sandbox only.
	CheckSandboxRecipients
	// CheckDailyQuota refuses a send that would pass Max24HourSend.
	CheckDailyQuota
)

// SendChecks is the order a send's checks run in, the first failing one
// answering. Tags before the sender is recorded (ses.md 4.5, SES-16), and
// so is a missing configuration set before the sender (SES-17 step 02);
// the rest of the order, account sending after the configuration set
// included, is UNVERIFIED (ses.md 6.4, ses.send.check-order).
func SendChecks() []SendCheck {
	return []SendCheck{
		CheckModelValidation, CheckNotImplemented, CheckTags, CheckAddresses,
		CheckRecipientCount, CheckConfigurationSet, CheckAccountSending, CheckSender, CheckSandboxRecipients, CheckDailyQuota,
	}
}

// Documented limits (ses.md 4.1, 4.2, 5.1, 7, 8, 11.5).
const (
	// MaxRecipients is the most envelope recipients one send may have.
	MaxRecipients = 50
	// MaxIdentities is the most identities, addresses and domains together,
	// per account and Region.
	MaxIdentities = 10_000
	// MaxTemplates is the most templates per account and Region.
	MaxTemplates = 20_000
	// MaxConfigurationSets is the most configuration sets per account and
	// Region (ses.md 8).
	MaxConfigurationSets = 10_000
	// ConfigurationSetNameMaxLength is the most characters a configuration
	// set name may have, each an ASCII letter, digit, "-" or "_" (ses.md 8;
	// model, com.amazonaws.sesv2#CreateConfigurationSetRequest).
	ConfigurationSetNameMaxLength = 64
	// ListConfigurationSetsMaxItems is the most configuration sets one
	// v1 ListConfigurationSets returns, and its default (model,
	// com.amazonaws.ses#ListConfigurationSets); v2's PageSize is read
	// the same way (inferred: its model documents no bound).
	ListConfigurationSetsMaxItems = 1000
	// MaxRawLineLength is the most characters a raw message line may have,
	// without its line ending.
	MaxRawLineLength = 1000
	// MaxMIMEParts is the most MIME parts a raw message may have.
	MaxMIMEParts = 500
	// MaxVerificationAttributesIdentities is the most identities one
	// GetIdentityVerificationAttributes call may name.
	MaxVerificationAttributesIdentities = 100
	// ListIdentitiesMaxItems is ListIdentities' largest MaxItems and its
	// default; MaxItems below 1 or above it is refused.
	ListIdentitiesMaxItems = 1000
	// ListTemplatesMaxItems is the page size ListTemplates clamps a larger
	// MaxItems to, and ListTemplatesDefaultItems its default (model,
	// com.amazonaws.ses#ListTemplatesRequest$MaxItems).
	ListTemplatesMaxItems     = 100
	ListTemplatesDefaultItems = 10
	// ListEmailIdentitiesMaxPageSize is the largest PageSize (model,
	// com.amazonaws.sesv2#ListEmailIdentitiesRequest$PageSize).
	ListEmailIdentitiesMaxPageSize = 1000
	// ListEmailTemplatesMaxPageSize is the largest PageSize, whose least
	// is 1 (model, com.amazonaws.sesv2#ListEmailTemplatesRequest$PageSize).
	ListEmailTemplatesMaxPageSize = 100
)

// Limits whose exact value is UNVERIFIED (SES-29).
const (
	// MaxV1MessageBytes and MaxV2MessageBytes are "10 MB" and "40 MB"
	// after base64 (ses.md 2.2), read as binary megabytes.
	MaxV1MessageBytes = 10 * 1024 * 1024
	MaxV2MessageBytes = 40 * 1024 * 1024
	// MaxTemplateBytes is "500 KB" for a template's text and HTML parts
	// together (ses.md 7), read as Terraform's 512,000-character bound;
	// SES-29 recorded 512,001 bytes refused, which leaves 500,000 open.
	MaxTemplateBytes = 512_000
	// ListEmailIdentitiesDefaultPageSize is the page size of a
	// ListEmailIdentities without PageSize, or with PageSize 0.
	ListEmailIdentitiesDefaultPageSize = 100
	// ListEmailTemplatesDefaultPageSize is the page size of a
	// ListEmailTemplates without PageSize, read from v1 ListTemplates'
	// documented default (model, com.amazonaws.ses#ListTemplatesRequest$MaxItems).
	ListEmailTemplatesDefaultPageSize = ListTemplatesDefaultItems
)

// MaxStoredMessages is how many sent messages the store keeps per account
// and Region; a new one evicts the oldest and counts it (ses.md 11.2).
const MaxStoredMessages = 10_000

// Texts used until a recording settles them (ses.md 11.5). Each is the
// whole message, or a fmt format whose verbs the comment names.
const (
	// UnverifiedTextPrefix starts the MessageRejected text of a failed
	// sender or sandbox check; the Region in upper case, ": " and the
	// identities follow (ses.md 6.1, switch ses.error.unverified.text).
	UnverifiedTextPrefix = "Email address is not verified. The following identities failed the check in region "
	// AddressMissingDomainText, AddressWhitespaceText,
	// AddressTrailingDotText and AddressIllegalText answer an invalid
	// address, in that order of precedence: no "@", whitespace or a control
	// character in the local part, a domain ending in ".", anything else
	// net/mail refuses (ses.md 4.6, SES-04).
	AddressMissingDomainText = "Missing final '@domain'"
	AddressWhitespaceText    = "Local address contains control or whitespace"
	AddressTrailingDotText   = "Domain ends with dot."
	AddressIllegalText       = "Illegal address"
	// EmptyAddressText answers an empty address, recorded for v1
	// SendEmail's Source (SES-04, ses.md 4.6); the same answer for an
	// empty recipient is inferred.
	EmptyAddressText = "Invalid email address ."
	// VerifyAddressText answers VerifyEmailIdentity of an invalid address;
	// %s is the address as given, with no space before it (recorded for
	// "not-an-email", SES-04, ses.md 4.6).
	VerifyAddressText = "Invalid email address<%s>."
	// RawMissingFromText answers a raw send with neither Source nor a
	// From header (recorded, SES-20, ses.md 4.2).
	RawMissingFromText = "Missing required header 'From'."
	// NoRecipientsText answers a send with no envelope recipient (ses.md
	// 4.6, SES-05).
	NoRecipientsText = "There are no recipients specified."
	// TooManyRecipientsText answers more than MaxRecipients; %d is
	// MaxRecipients (SES-06).
	TooManyRecipientsText = "Recipient count exceeds %d."
	// DailyQuotaText answers a send past Max24HourSend, Code Throttling
	// (ses.md 4.6, 11.5, SES-22).
	DailyQuotaText = "Daily message quota exceeded."
	// MessageTooLongText answers a message above its API's size; %d is the
	// limit in bytes (SES-29).
	MessageTooLongText = "Message length exceeds the maximum of %d bytes."
	// LineTooLongText answers a raw line above MaxRawLineLength; %d is
	// MaxRawLineLength (SES-29).
	LineTooLongText = "Message contains a line longer than %d characters."
	// TooManyPartsText answers a raw message above MaxMIMEParts; %d is
	// MaxMIMEParts (SES-29).
	TooManyPartsText = "Message has more than %d MIME parts."
	// RawUnparseableText answers, as InvalidParameterValue, a raw message
	// whose header block or multipart body does not parse (model,
	// SendRawEmailRequest.RawMessage: a header, a blank line, the body,
	// well-formed MIME parts); no recording case asks for the answer.
	RawUnparseableText = "Message is not a valid MIME message: it needs header fields, a blank line and the body, with well-formed MIME parts."
	// TooManyIdentitiesText answers GetIdentityVerificationAttributes
	// naming more than MaxVerificationAttributesIdentities; %d is that
	// limit (recorded, SES-08).
	TooManyIdentitiesText = "Can only get verification attributes for up to %d identities at a time."
	// ListIdentitiesMaxItemsText answers ListIdentities with MaxItems
	// outside 1 to ListIdentitiesMaxItems; the verbs are MaxItems as given
	// and that limit (recorded, SES-29).
	ListIdentitiesMaxItemsText = "Value %d for parameter MaxItems is invalid. MaxItems must be between 1 and %d."
	// MaxItemsText answers ListTemplates with MaxItems below 1; %d is
	// ListTemplatesMaxItems (inferred: SES-29 recorded ListIdentities only).
	MaxItemsText = "MaxItems must be between 1 and %d."
	// PageSizeText answers ListEmailIdentities with PageSize above
	// ListEmailIdentitiesMaxPageSize; %d is that limit.
	PageSizeText = "PageSize must be between 0 and %d."
	// TemplatePageSizeText answers ListEmailTemplates with PageSize
	// outside 1 to ListEmailTemplatesMaxPageSize; %d is that limit
	// (SES-29).
	TemplatePageSizeText = "PageSize must be between 1 and %d."
	// IdentityLimitText answers an identity past MaxIdentities; %d is
	// MaxIdentities.
	IdentityLimitText = "Maximum number of identities (%d) reached."
	// TemplateLimitText answers a template past MaxTemplates; %d is
	// MaxTemplates.
	TemplateLimitText = "Maximum number of templates (%d) reached."
	// TemplateTooLargeText answers a template above MaxTemplateBytes; %s
	// is the template name (recorded for v1 CreateTemplate, Code
	// InvalidTemplate, SES-29; the v2 text is inferred to be the same).
	TemplateTooLargeText = "Template %s exceeds maximum allowed size of 500 KB."
	// TemplateNoPartsText answers a created template with neither a text
	// nor an HTML part, before its name is checked: v1
	// InvalidParameterValue, v2 BadRequestException (recorded for a
	// subject-only template, SES-18, ses.md 7).
	TemplateNoPartsText = "Template must specify at least one of the parts."
	// TemplateExistsText and TemplateMissingText answer a duplicate and a
	// missing template, in v1 and v2; %s is the template name (ses.md 7;
	// SES-18 recorded the missing text on both APIs, the duplicate text is
	// inferred).
	TemplateExistsText  = "Template %s already exists."
	TemplateMissingText = "Template %s does not exist."
	// ConfigurationSetMissingText answers a configuration set the account
	// and Region do not hold, on a send and on the configuration-set
	// operations; %s is the name as given, and the angle brackets are part
	// of AWS's text (recorded for v1 SendEmail, SES-17 step 02;
	// third-party-recorded for DeleteConfigurationSet, ses.md 8; the v2
	// text is inferred to be the same).
	ConfigurationSetMissingText = "Configuration set <%s> does not exist."
	// AccountSendingPausedText answers a send while account sending is
	// paused, in v1 and v2. The model records the exception's code and
	// status but no text; this is the exception's documented description
	// (inferred, ses.md 2).
	AccountSendingPausedText = "Email sending is disabled for your entire Amazon SES account."
	// ConfigurationSetExistsText answers a duplicate configuration set,
	// ConfigurationSetLimitText one past MaxConfigurationSets, and
	// ConfigurationSetNameText a name that breaks the ses.md 8 rules; %s is
	// the name, %d the limit (all inferred: no recording reaches them).
	ConfigurationSetExistsText = "Configuration set <%s> already exists."
	ConfigurationSetLimitText  = "Maximum number of configuration sets (%d) reached."
	ConfigurationSetNameText   = "Configuration set name <%s> is invalid: it must be 1 to 64 characters, each an ASCII letter, digit, '-' or '_'."
	// IdentityExistsText answers v2 CreateEmailIdentity of an existing
	// identity, "exist" as AWS spells it; GetIdentityMissingText
	// GetEmailIdentity of a missing one, the name in angle brackets; and
	// IdentityMissingText DeleteEmailIdentity, without them (all recorded,
	// SES-11, ses.md 5.4), and a tag operation on a missing identity
	// (inferred). %s is the identity.
	IdentityExistsText     = "Email identity %s already exist."
	GetIdentityMissingText = "Email identity <%s> does not exist."
	IdentityMissingText    = "Email identity %s does not exist."
	// DkimOnAddressText answers DkimSigningAttributes on an email address
	// identity, which the model documents as domains only (ses.md 5.4).
	DkimOnAddressText = "DkimSigningAttributes can only be set on a domain identity."
	// ContentShapeText answers a v2 Content with none or more than one of
	// Simple, Raw and Template (inferred, SES-23 steps 01 and 02
	// unrecorded); MissingFromText a Simple or Template send without
	// FromEmailAddress, where AWS sends the BadRequestException with a
	// null message (recorded, SES-23 step 03, ses.md 4.4), which the
	// restJson1 error writer cannot express yet.
	ContentShapeText = "Exactly one of Simple, Raw or Template content must be specified."
	MissingFromText  = "FromEmailAddress is required for Simple and Template content."
	// TemplateSourceText answers v2 Template content with none or more
	// than one of TemplateName, TemplateArn and TemplateContent (model
	// com.amazonaws.sesv2#Template; the answer is inferred, SES-23).
	TemplateSourceText = "Exactly one of TemplateName, TemplateArn or TemplateContent must be specified."
)

// The verification email (ses.md 5.2): its sender, and its subject, a fmt
// format whose %s is the Region code. The display name SES prints is
// UNVERIFIED.
const (
	VerificationSender      = "no-reply-aws@amazon.com"
	VerificationSubjectText = "Amazon Web Services - Email Address Verification Request in region %s"
)

// VerificationLinkPath is the path of the verification link, followed by
// "?token=" and the identity's link token (ses.md 11.3 item 1).
const VerificationLinkPath = "/_understudy/ses/VerificationLink"
