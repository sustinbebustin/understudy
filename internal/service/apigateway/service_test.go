package apigateway_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/apigatewayapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// baseNote heads every bound control-plane operation's coverage note: the
// X-Amzn-Errortype value and the id shapes are AWS's (APIGW1-01, -02), the
// denial body's key is not (APIGW1-22).
const baseNote = "an AccessDeniedException body carries message, where AWS sends Message (recorded, APIGW1-22)"

func partial(note string) registry.BindCoverage {
	if note == "" {
		return registry.Partial{Note: baseNote}
	}
	return registry.Partial{Note: baseNote + "; " + note}
}

// The REST API operations are bound with these marks and notes, which
// name each inferred text, list order or deviation the code emits; every
// other v1 operation stays unbound and answers 501 (CLAUDE.md invariant
// 3). No operation is Full.
func TestCoverageMarks(t *testing.T) {
	const (
		restAPINote        = "cloneFrom answers NotImplemented; policy is stored and returned escaped, and under iam.enforce=enforce an invocation of an API with a policy answers 501; binaryMediaTypes, disableExecuteApiEndpoint and endpointConfiguration PRIVATE are stored and returned, and an invocation of an API that has them answers 501; vpcEndpointIds, securityPolicy, endpointAccessMode, minimumCompressionSize and apiKeySource are stored without effect; an EDGE API is served as a REGIONAL one (no CloudFront headers in the event); a second API with the same name is allowed (recorded, APIGW1-14); the UpdateRestApi texts for an invalid value, a second or removed endpoint type and PRIVATE on ipv4 are inferred; a stored policy keeps a one-element Resource list as a list, where AWS rewrites it to a string (recorded, test_apigateway_integrations.snapshot.json:L45-L77)"
		creationOrder      = "items in creation order (inferred)"
		methodNote         = "AWS_IAM, CUSTOM and COGNITO_USER_POOLS methods answer 501 at invoke; apiKeyRequired methods answer 403 because API keys cannot be created; requestValidatorId and requestModels name only the seeded Empty and Error models until validators and models are bound; an authorizationType outside NONE, AWS_IAM, CUSTOM and COGNITO_USER_POOLS and UpdateMethod replace /resourceId naming another resource answer NotImplemented"
		methodResponseNote = "responseModels name only the seeded Empty and Error models (text inferred)"
		// The generated template maps cannot carry null, so "" is
		// returned and declared (apigateway-rest.md finding 6).
		emptyRequest    = `an empty-string request template is returned as "", where AWS returns null (recorded, APIGW1-13)`
		emptyResponse   = `an empty-string response template is returned as "", where AWS returns null (recorded, apigateway-rest.md finding 6)`
		emptyTemplates  = emptyRequest + "; " + emptyResponse
		integrationNote = "AWS_PROXY to Lambda and MOCK run; HTTP, HTTP_PROXY and AWS are stored and answer 501 at invoke; credentials, a stage variable in the uri, responseTransferMode STREAM and contentHandling are stored and returned, and an invocation that reaches them answers 501; connectionType VPC_LINK, connectionId, tlsConfig, integrationTarget and an AWS_PROXY Firehose stream uri answer NotImplemented; requestParameters, cacheNamespace and cacheKeyParameters are stored without effect; a boolean requestParameters value answers SerializationException with understudy's decode text, not AWS's recorded one; the texts for a timeout out of range, an unknown passthroughBehavior and a patch value of the wrong type are inferred; " + emptyRequest
		responseNote    = "selectionPattern runs as Go RE2; a Java-only construct (lookaround, backreference, possessive quantifier) answers 501 at invoke naming the pattern; only static responseParameters and literal templates run, anything else answers 501; contentHandling is stored and an invocation that selects the response answers 501; " + emptyResponse
		resourcesNote   = "items sorted by id and position as AWS sends it (APIGW1-04); the limit member AWS echoes is not sent"
		stageNameNote   = "a hyphen in a stage name is accepted, as documented, though AWS's refusal text leaves it out (unrecorded, APIGW1-06)"
		deploymentNote  = "canarySettings answers NotImplemented; cacheClusterEnabled, cacheClusterSize and tracingEnabled are stored without effect; " + stageNameNote
		deploymentText  = "the missing-deployment text is inferred"
		stageNote       = "cache settings, methodSettings, accessLogSettings, clientCertificateId, tracingEnabled and webAclArn are stored and echoed without effect; canarySettings answers NotImplemented; documentationVersion answers NotImplemented while documentation versions are unbound"
		tagsNote        = "the texts for a malformed or unknown resourceArn and the tag key and value lengths are inferred"
		invokeNote      = "AWS_PROXY (payload 1.0) and MOCK with literal templates; mapping templates with VTL answer 501; request validation, authorizers, API keys, caching and throttling are not applied; AWS_IAM methods answer 501; apiKeyRequired methods answer 403; binaryMediaTypes in the stage's deployment, a disabled default endpoint and PRIVATE APIs answer 501; a resource policy is not evaluated: under iam.enforce=advise each invocation records an advisory, under enforce it answers 501; HTTP, HTTP_PROXY and AWS integrations, integration credentials, stage-variable uris, responseTransferMode STREAM and contentHandling answer 501; unrecorded: the answer to an unknown API id (APIGW1-07), which of GET and ANY serves HEAD (APIGW1-08), and whether the longer or the later-sorting of two matching selection patterns wins (APIGW1-12); inferred: a MOCK template with no statusCode or one outside 100..599 selects the default integration response; the x-amzn-ErrorType of the 500 AWS documents for an invocation Lambda refuses, such as a throttled one (APIGW1-34); an event over Lambda's 6 MB answers 502 (APIGW1-35); header names reach the event in canonical form (Test-Header), as AWS sent aUThorization as Authorization (APIGW1-16); the event's X-Amzn-Trace-Id is the Root= API Gateway adds to a request without the header, else the client's own as sent (documented: AWS adds none to a request that has one and passes its trace through; unrecorded: the value the event then carries); the function's _X_AMZN_TRACE_ID has another Root, where AWS runs the function under the event's (APIGW1-16)"
	)
	want := map[string]registry.BindCoverage{
		"CreateRestApi": partial(restAPINote), "UpdateRestApi": partial(restAPINote), "GetRestApis": partial(creationOrder),
		"PutMethod": partial(methodNote), "UpdateMethod": partial(methodNote), "GetMethod": partial(emptyTemplates),
		"PutMethodResponse": partial(methodResponseNote), "UpdateMethodResponse": partial(methodResponseNote),
		// PutIntegration alone can pass a role: /credentials is no patch
		// path of UpdateIntegration (apigateway-rest.md 3.8).
		"PutIntegration":    partial(integrationNote + "; the caller's iam:PassRole on a credentials role is not asked under any iam.enforce mode and the role is not in the access record, where AWS lists iam:PassRole for the call"),
		"UpdateIntegration": partial(integrationNote), "GetIntegration": partial(emptyTemplates),
		"PutIntegrationResponse": partial(responseNote), "UpdateIntegrationResponse": partial(responseNote), "GetIntegrationResponse": partial(emptyResponse),
		"GetResources":     partial(resourcesNote + "; " + emptyTemplates),
		"CreateDeployment": partial(deploymentNote), "GetDeployments": partial(creationOrder),
		"GetDeployment": partial(deploymentText), "UpdateDeployment": partial(deploymentText), "DeleteDeployment": partial(deploymentText),
		"CreateStage": partial(stageNote + "; " + stageNameNote), "UpdateStage": partial(stageNote + "; a new method setting starts from the */* one (inferred)"),
		"GetStage": partial(""), "DeleteStage": partial(""), "GetStages": partial(creationOrder),
		"TagResource": partial(tagsNote), "UntagResource": partial(tagsNote), "GetTags": partial(tagsNote),
		"InvokeRestApi": registry.Partial{Note: invokeNote},
	}
	for _, name := range []string{
		"GetRestApi", "DeleteRestApi", "CreateResource", "GetResource", "UpdateResource", "DeleteResource",
		"DeleteMethod", "GetMethodResponse", "DeleteMethodResponse",
		"DeleteIntegration", "DeleteIntegrationResponse",
	} {
		want[name] = partial("")
	}
	run(t, func(h *harness) {
		for _, op := range apigatewayapi.Service().Operations {
			status := h.Kernel.Bindings().Status(op)
			cov, listed := want[op.ID.Name]
			if !listed {
				if _, unbound := status.(kernel.Unbound); !unbound {
					t.Errorf("%s is %#v, want unbound", op.ID.Name, status)
				}
				continue
			}
			if bound, ok := status.(kernel.Bound); !ok || bound.Coverage != cov {
				t.Errorf("%s is %#v\nwant bound as %#v", op.ID.Name, status, cov)
			}
		}
		for name, err := range map[string]*awserr.Error{
			"PutRestApi":     errOf(h.Invoke(h.Context(), apigatewayapi.OpPutRestApi, &apigatewayapi.PutRestApiInput{RestApiId: "a1b2c3d4e5", Body: []byte("{}")})),
			"ImportRestApi":  errOf(h.Invoke(h.Context(), apigatewayapi.OpImportRestApi, &apigatewayapi.ImportRestApiInput{Body: []byte("{}")})),
			"GetAccount":     errOf(h.Invoke(h.Context(), apigatewayapi.OpGetAccount, &apigatewayapi.GetAccountInput{})),
			"CreateApiKey":   errOf(h.Invoke(h.Context(), apigatewayapi.OpCreateApiKey, &apigatewayapi.CreateApiKeyInput{})),
			"GetAuthorizers": errOf(h.Invoke(h.Context(), apigatewayapi.OpGetAuthorizers, &apigatewayapi.GetAuthorizersInput{RestApiId: "a1b2c3d4e5"})),
		} {
			if err == nil || err.ID.Status != http.StatusNotImplemented {
				t.Errorf("%s = %v, want 501", name, err)
			}
		}
	})
}

// The service's minted names are the execute-api hosts of a scope's REST
// APIs, gone with the API, and never another account's or region's
// (ADR 0011, amendment 2026-12-29).
func TestMintedNamesAreTheHostsOfTheScopesAPIs(t *testing.T) {
	run(t, func(h *harness) {
		first, _ := h.api("first")
		second, _ := h.api("second")
		here := h.Scope
		account, err := aws.ParseAccountID("111111111111")
		if err != nil {
			t.Fatal(err)
		}
		region, err := aws.KnownRegions().Parse("eu-west-1")
		if err != nil {
			t.Fatal(err)
		}
		h.Scope.Account = account
		h.api("another account's")
		h.Scope = here
		h.Scope.Region = region
		there := h.Scope
		abroad, _ := h.api("another region's")
		h.Scope = here

		want := []string{first + ".execute-api.us-east-1.localhost", second + ".execute-api.us-east-1.localhost"}
		slices.Sort(want)
		if got := slices.Sorted(slices.Values(h.svc.MintedNames(here))); !slices.Equal(got, want) {
			t.Errorf("MintedNames = %v, want %v", got, want)
		}
		if got, want := h.svc.MintedNames(there), []string{abroad + ".execute-api.eu-west-1.localhost"}; !slices.Equal(got, want) {
			t.Errorf("MintedNames in eu-west-1 = %v, want %v", got, want)
		}
		for _, id := range []string{first, second} {
			must(h, apigatewayapi.OpDeleteRestApi, &apigatewayapi.DeleteRestApiInput{RestApiId: id})
		}
		if got := h.svc.MintedNames(here); len(got) != 0 {
			t.Errorf("MintedNames after both APIs were deleted = %v, want none", got)
		}
	})
}

// The service is apigateway in the registry, a stateful service whose
// admin view lists one resource per REST API under its ARN
// arn:aws:apigateway:<region>::/restapis/<id> (apigateway-rest.md 3.9)
// and the scopes that hold APIs.
func TestResourcesAndScopes(t *testing.T) {
	run(t, func(h *harness) {
		if h.svc.Name() != ref.ServiceID("apigateway") {
			t.Errorf("Name() = %q, want apigateway", h.svc.Name())
		}
		if got := h.svc.Resources(h.Scope); len(got) != 0 {
			t.Errorf("Resources before any API = %+v, want none", got)
		}
		id, _ := h.api("listed")
		got := h.svc.Resources(h.Scope)
		if len(got) != 1 || got[0].ARN.String() != apiARN(id) || got[0].Summary == "" {
			t.Errorf("Resources = %+v, want one at %s with a summary", got, apiARN(id))
		}
		if scopes := h.svc.Scopes(); !slices.Contains(scopes, h.Scope) {
			t.Errorf("Scopes() = %v, want it to hold %v", scopes, h.Scope)
		}
		if !h.svc.OwnsExecuteAPI(id) || h.svc.OwnsExecuteAPI("zzzzzzzzzz") {
			t.Errorf("OwnsExecuteAPI(%s) = %v, OwnsExecuteAPI(zzzzzzzzzz) = %v; want true, false", id, h.svc.OwnsExecuteAPI(id), h.svc.OwnsExecuteAPI("zzzzzzzzzz"))
		}
	})
}
