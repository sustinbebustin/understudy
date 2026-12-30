package apigatewayv2

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/sustinbebustin/understudy/internal/api/apigatewayv2api"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// stateVersion is the version of the service's snapshot sections. Before
// 1.0 a section of another version is refused, not migrated (ADR 0009).
const stateVersion = 2

// Options configure the service.
type Options struct {
	// FunctionPolicies reads the resource policy of the function a Lambda
	// proxy integration names, which must allow apigateway.amazonaws.com
	// to invoke it (apigateway-http.md 5.5); wire.go passes the Lambda
	// service.
	FunctionPolicies authz.PolicyProvider
	// Regions is the region table an execute-api host's region label is
	// read against, as the edge's; the zero value is AWS's.
	Regions aws.Regions
}

// Service is Amazon API Gateway's HTTP APIs (apigatewayv2): one state cell
// per account and region holding its APIs, and the execute-api data plane.
type Service struct {
	k        *kernel.Kernel
	ids      *ids.Source
	policies authz.PolicyProvider
	regions  aws.Regions
	cells    *store.Partitioned[aws.Scope, State]
	index    apiIndex
}

// The service is the snapshot and reset view of its state.
var _ kernel.Stateful = (*Service)(nil)

// baseNote heads every bound control-plane operation's coverage note:
// APIGW2-01 recorded the refusal texts understudy sends where it has them,
// and APIGW2-03 the id shapes (apigateway-http.md 2.3, 2.5).
const baseNote = "error texts are AWS's where APIGW2-01 recorded them and understudy's elsewhere; " +
	"AWS pretty-prints some error bodies (GetApi, GetStage, CreateStage), which understudy sends compact; " +
	"an AccessDeniedException, BadRequestException, NotFoundException or ConflictException body carries Message, where AWS sends message (recorded, APIGW2-01, APIGW2-15)"

// Coverage notes of the operations bound so far: what each leaves out of
// the documented behavior.
const (
	apiNote = "HTTP APIs only: protocolType WEBSOCKET and quick create (Target, RouteKey, CredentialsArn) answer NotImplemented; " +
		"corsConfiguration is stored and returned, and a data-plane request with an Origin header to an API that has one answers 501 (CORS is not applied); " +
		"ipAddressType is stored without effect; " +
		"ApiEndpoint names the emulator (http://<api-id>.execute-api.<region>.localhost:<port>), not amazonaws.com"
	// createVersionNote and emptyUpdateNote disclose the two halves of
	// checkAPIMembers' version minimum, neither recorded: CreateApi's 1 is
	// the model's documentation of the member and Terraform's validator,
	// and UpdateApi's 0 with the clearing is the
	// apigatewayv2.api.empty-update switch (apigateway-http.md 2.4, 9.1).
	createVersionNote = "an empty version is refused: AWS's model documents the member as 1 to 64 characters, which no length trait enforces, and the refusal itself is unrecorded (inferred)"
	emptyUpdateNote   = "an empty version or description clears the member, and the answer, GetApi and GetApis then leave it out " +
		"(inferred from the Terraform provider's acceptance tests, which pass against AWS; unrecorded, APIGW2-19: " +
		`whether AWS leaves the member out or answers "" is not known)`
	routeNote = "authorizationType JWT and CUSTOM, authorizerId and authorizationScopes answer NotImplemented (authorizers are not emulated); " +
		"a route with AWS_IAM is stored and a request it matches answers 501; " +
		"WebSocket-only members are stored and echoed without effect"
	integrationNote = "Lambda AWS_PROXY with payload 1.0 and 2.0 runs; " +
		"integration subtypes, HTTP_PROXY and VPC_LINK connections are stored and a request that reaches them answers 501; " +
		"a Lambda integration with credentialsArn, requestParameters, responseParameters or a stage variable in its URI is stored and a request that reaches it answers 501; " +
		"the caller's iam:PassRole on a credentialsArn role is not asked under any iam.enforce mode and the role is not in the access record, where AWS lists iam:PassRole for the call; " +
		"tlsConfig is stored without effect; " +
		"requestTemplates, templateSelectionExpression and contentHandlingStrategy answer NotImplemented (WebSocket API members)"
	// subtypeUpdateNote is checkSentParameters' rule, inferred from the one
	// partial update APIGW2-01 recorded (apigateway-http.md 6.2).
	subtypeUpdateNote = "requestParameters sent to an integration with a subtype must give every required parameter of the subtype a value, " +
		"or the update is refused with AWS's text Invalid integration URI specified (inferred from one recorded case, APIGW2-01 case 22)"
	stageNote = "accessLogSettings, defaultRouteSettings and routeSettings are stored without effect (no access log records, no throttling); " +
		"an automatic deployment completes before the call returns, where AWS served it within 1 to 2 s (APIGW2-04); " +
		"clientCertificateId answers NotImplemented (WebSocket APIs only)"
	// storedOnlyNote heads the StoredOnly mark of the two calls that remove
	// stage settings understudy stores without effect.
	storedOnlyNote = "the settings they remove are stored without effect"
	// tagsNote is the clause of the three calls that take tags (checkTags):
	// AWS's body for a tag over the length limits escapes its quotes as \',
	// which JSON does not allow (APIGW2-01 steps 24, 25; apigateway-http.md
	// 3.6), and understudy does not reproduce the malformed body.
	tagsNote = `a tag key or value over its length limit is refused with AWS's recorded text as valid JSON, ` +
		`where AWS's body escapes its quotes as \' and is not JSON, so an AWS SDK reports AWS's whole body as the message`
	invokeAPINote = "Lambda AWS_PROXY with payload 1.0 and 2.0; stage and route selection as documented and recorded (APIGW2-05, APIGW2-06); " +
		"the order of two greedy routes of one method is inferred: more segments before the variable first, then the leftmost literal segment; " +
		"/pets without its slash does not reach /pets/{proxy+} (inferred, unrecorded); " +
		`a greedy variable's empty rest is "" in a 1.0 event as recorded in a 2.0 one, and a named stage's /<stage>/ and bare /<stage> reach a greedy route as / does (inferred, unrecorded); ` +
		"HEAD reaches only HEAD and ANY routes (inferred, unrecorded); " +
		"AWS_IAM routes, CORS requests and integrations other than Lambda AWS_PROXY answer 501; " +
		"parameter mapping, access logging and throttling are not applied; " +
		"a 1.0 event reports header names as Go's HTTP server canonicalizes them, where AWS keeps the client's spelling; " +
		"the event's x-amzn-trace-id is the Root= API Gateway adds to a request without the header, else the client's own as sent " +
		"(unrecorded for an HTTP API; documented for a REST API: AWS adds none to a request that has one); " +
		"the function's _X_AMZN_TRACE_ID has another Root (which Root AWS's function has is unrecorded for an HTTP API; a REST API's is the event's)"
)

// partial is a Partial mark: the base note, then note.
func partial(note string) registry.Partial {
	return registry.Partial{Note: baseNote + "; " + note}
}

// New binds the operations understudy implements. Every other operation
// stays unbound and answers 501.
func New(d kernel.ServiceDeps, o Options) *Service {
	s := &Service{
		k:        d.Kernel,
		ids:      d.IDs,
		policies: o.FunctionPolicies,
		regions:  o.Regions,
		cells:    store.NewPartitioned(d.Kernel.Gate(), stateCodec(), newState),
		index:    apiIndex{scopes: map[string]aws.Scope{}},
	}
	b := apigatewayv2api.NewBinder(d.Binder)
	b.CreateApi(s.createAPI, partial(apiNote+"; "+createVersionNote+"; "+tagsNote), kernel.WithCheck(checkCreateAPI),
		kernel.WithResources(apisCollection[apigatewayv2api.CreateApiInput]))
	b.GetApis(s.getAPIs, partial("lists by id ascending, inferred: APIGW2-03 recorded one page, so the order is not recorded, but the nextToken form is"),
		kernel.WithResources(apisCollection[apigatewayv2api.GetApisInput]))
	b.GetApi(s.getAPI, registry.Partial{Note: baseNote},
		kernel.WithResources(apiItem(func(in *apigatewayv2api.GetApiInput) string { return in.ApiId })))
	b.UpdateApi(s.updateAPI, partial(apiNote+"; "+emptyUpdateNote), kernel.WithCheck(checkUpdateAPI),
		kernel.WithResources(apiItem(func(in *apigatewayv2api.UpdateApiInput) string { return in.ApiId })))
	b.DeleteApi(s.deleteAPI, registry.Partial{Note: baseNote},
		kernel.WithResources(apiItem(func(in *apigatewayv2api.DeleteApiInput) string { return in.ApiId })))
	b.DeleteCorsConfiguration(s.deleteCORS, registry.Partial{Note: baseNote},
		kernel.WithResources(childCollection(func(in *apigatewayv2api.DeleteCorsConfigurationInput) string { return in.ApiId }, "cors")))
	b.TagResource(s.tagResource, partial(tagsNote),
		kernel.WithCheck(func(in *apigatewayv2api.TagResourceInput) *awserr.Error { return checkTags("addedTags", in.Tags) }),
		kernel.WithResources(tagsResource(func(in *apigatewayv2api.TagResourceInput) string { return in.ResourceArn })))
	b.UntagResource(s.untagResource, registry.Partial{Note: baseNote},
		kernel.WithResources(tagsResource(func(in *apigatewayv2api.UntagResourceInput) string { return in.ResourceArn })))
	b.GetTags(s.getTags, registry.Partial{Note: baseNote},
		kernel.WithResources(tagsResource(func(in *apigatewayv2api.GetTagsInput) string { return in.ResourceArn })))
	b.CreateRoute(s.createRoute, partial(routeNote), kernel.WithCheck(checkCreateRoute),
		kernel.WithResources(childCollection(func(in *apigatewayv2api.CreateRouteInput) string { return in.ApiId }, "routes")))
	b.GetRoutes(s.getRoutes, registry.Partial{Note: baseNote},
		kernel.WithResources(childCollection(func(in *apigatewayv2api.GetRoutesInput) string { return in.ApiId }, "routes")))
	b.GetRoute(s.getRoute, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.GetRouteInput) (string, string) { return in.ApiId, in.RouteId }, "routes")))
	b.UpdateRoute(s.updateRoute, partial(routeNote), kernel.WithCheck(checkUpdateRoute),
		kernel.WithResources(childItem(func(in *apigatewayv2api.UpdateRouteInput) (string, string) { return in.ApiId, in.RouteId }, "routes")))
	b.DeleteRoute(s.deleteRoute, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.DeleteRouteInput) (string, string) { return in.ApiId, in.RouteId }, "routes")))
	b.CreateIntegration(s.createIntegration, partial(integrationNote), kernel.WithCheck(checkCreateIntegration),
		kernel.WithResources(childCollection(func(in *apigatewayv2api.CreateIntegrationInput) string { return in.ApiId }, "integrations")))
	b.GetIntegrations(s.getIntegrations, registry.Partial{Note: baseNote},
		kernel.WithResources(childCollection(func(in *apigatewayv2api.GetIntegrationsInput) string { return in.ApiId }, "integrations")))
	b.GetIntegration(s.getIntegration, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.GetIntegrationInput) (string, string) { return in.ApiId, in.IntegrationId }, "integrations")))
	b.UpdateIntegration(s.updateIntegration, partial(integrationNote+"; "+subtypeUpdateNote), kernel.WithCheck(checkUpdateIntegration),
		kernel.WithResources(childItem(func(in *apigatewayv2api.UpdateIntegrationInput) (string, string) { return in.ApiId, in.IntegrationId }, "integrations")))
	b.DeleteIntegration(s.deleteIntegration, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.DeleteIntegrationInput) (string, string) { return in.ApiId, in.IntegrationId }, "integrations")))
	b.CreateStage(s.createStage, partial(stageNote+"; "+tagsNote), kernel.WithCheck(checkCreateStage),
		kernel.WithResources(childCollection(func(in *apigatewayv2api.CreateStageInput) string { return in.ApiId }, "stages")))
	b.GetStages(s.getStages, registry.Partial{Note: baseNote},
		kernel.WithResources(childCollection(func(in *apigatewayv2api.GetStagesInput) string { return in.ApiId }, "stages")))
	b.GetStage(s.getStage, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.GetStageInput) (string, string) { return in.ApiId, in.StageName }, "stages")))
	b.UpdateStage(s.updateStage, partial(stageNote), kernel.WithCheck(checkUpdateStage),
		kernel.WithResources(childItem(func(in *apigatewayv2api.UpdateStageInput) (string, string) { return in.ApiId, in.StageName }, "stages")))
	b.DeleteStage(s.deleteStage, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.DeleteStageInput) (string, string) { return in.ApiId, in.StageName }, "stages")))
	b.DeleteAccessLogSettings(s.deleteAccessLogSettings, registry.StoredOnly{Note: storedOnlyNote + "; " + baseNote},
		kernel.WithResources(resourceAt(func(in *apigatewayv2api.DeleteAccessLogSettingsInput) string {
			return "/apis/" + in.ApiId + "/stages/" + in.StageName + "/accesslogsettings"
		})))
	b.DeleteRouteSettings(s.deleteRouteSettings, registry.StoredOnly{Note: storedOnlyNote + "; " + baseNote},
		kernel.WithResources(resourceAt(func(in *apigatewayv2api.DeleteRouteSettingsInput) string {
			// The route key as sent; whether AWS writes it so or
			// percent-encoded is UNVERIFIED (apigateway-http.md 8.1, APIGW2-15).
			return "/apis/" + in.ApiId + "/stages/" + in.StageName + "/routesettings/" + in.RouteKey
		})))
	b.CreateDeployment(s.createDeployment, registry.Partial{Note: baseNote},
		kernel.WithResources(childCollection(func(in *apigatewayv2api.CreateDeploymentInput) string { return in.ApiId }, "deployments")))
	b.GetDeployments(s.getDeployments, registry.Partial{Note: baseNote},
		kernel.WithResources(childCollection(func(in *apigatewayv2api.GetDeploymentsInput) string { return in.ApiId }, "deployments")))
	b.GetDeployment(s.getDeployment, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.GetDeploymentInput) (string, string) { return in.ApiId, in.DeploymentId }, "deployments")))
	b.UpdateDeployment(s.updateDeployment, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.UpdateDeploymentInput) (string, string) { return in.ApiId, in.DeploymentId }, "deployments")))
	b.DeleteDeployment(s.deleteDeployment, registry.Partial{Note: baseNote},
		kernel.WithResources(childItem(func(in *apigatewayv2api.DeleteDeploymentInput) (string, string) { return in.ApiId, in.DeploymentId }, "deployments")))
	b.InvokeApi(s.invoke, registry.Partial{Note: invokeAPINote})
	declareAccess(d.Binder)
	return s
}

// declareAccess states which generated secondary actions the control
// plane's calls use, after the bind sites, whose bindings it extends.
// Each operation's action is apigateway:<its HTTP method> on the 8.1
// resource alone (apigateway-http.md 8.1), which is what step 8 asks.
// actions.json also lists apigateway:PUT on CreateStage and
// apigateway:PATCH (and PUT) beside the tag operations' methods. No page
// says what PUT on CreateStage is for, so it is left out (inferred). For
// the tag operations PATCH would be a second pair on the tagged resource
// itself, as REST APIs document; whether HTTP APIs need it is UNVERIFIED
// (APIGW2-15 steps 16 to 18), and until it is recorded neither step 8 nor
// GET /iam/policy asks for it (inferred). The iam:PassRole entries are of
// another service and are granted only on a role the call touches, which
// none does.
func declareAccess(b *kernel.Binder) {
	kernel.Declare(b, apigatewayv2api.OpCreateStage, kernel.WithoutSecondaryActions())
	kernel.Declare(b, apigatewayv2api.OpTagResource, kernel.WithoutSecondaryActions())
	kernel.Declare(b, apigatewayv2api.OpUntagResource, kernel.WithoutSecondaryActions())
}

// Name returns "apigatewayv2", the service's registry id; its ARNs use the
// "apigateway" namespace.
func (*Service) Name() ref.ServiceID { return "apigatewayv2" }

// SchemaVersion returns the version of the service's state.
func (*Service) SchemaVersion() int { return stateVersion }

// Export serializes every non-empty scope to one section.
func (s *Service) Export() ([]store.Section, error) {
	return s.cells.Export(store.ScopeKeys(), stateVersion)
}

// Import loads sections written by Export of this schema version, then
// rebuilds the API id index from the loaded cells. It runs under the gate's
// exclusive side, where no cell can be read (store.Gate), so it finds the
// APIs through the cells' sections, as IAM's Reset finds access keys.
func (s *Service) Import(ss []store.Section) error {
	if err := s.cells.Import(store.ScopeKeys(), stateVersion, ss); err != nil {
		return err
	}
	return s.reindex()
}

// Reset drops the scopes rs covers, and their APIs' ids from the index. It
// runs under the gate's exclusive side, so it reads no cell.
func (s *Service) Reset(rs kernel.ResetScope) {
	s.cells.Reset(func(k aws.Scope) bool { return !rs.Covers(k) })
	s.index.drop(rs.Covers)
}

// Rearm rebuilds timers; the service has none.
func (*Service) Rearm(clock.Instant) {}

// Resources lists the APIs of scope, one per API under its resource ARN.
func (s *Service) Resources(scope aws.Scope) []kernel.Resource {
	return store.View(s.cells, scope, func(st *State) []kernel.Resource {
		out := make([]kernel.Resource, 0, len(st.APIs))
		for _, id := range slices.Sorted(maps.Keys(st.APIs)) {
			a := st.APIs[id]
			out = append(out, kernel.Resource{ARN: apiARN(scope, id), Summary: fmt.Sprintf("%d routes, %d stages", len(a.Routes), len(a.Stages))})
		}
		return out
	})
}

// Scopes returns the accounts and regions that hold a state cell.
func (s *Service) Scopes() []aws.Scope { return s.cells.Keys(store.ScopeKeys()) }

// OwnsExecuteAPI reports whether any account holds an HTTP API with id,
// so the edge sends its execute-api requests to InvokeApi (ADR 0019).
func (s *Service) OwnsExecuteAPI(id string) bool {
	_, ok := s.index.lookup(id)
	return ok
}

// reindex rebuilds the API id index from the cells' sections, without
// taking the gate. The caller holds the gate's exclusive side. A failure is
// a bug in this package: the cells encode and decode as Import just did.
// The index is then left as it was.
func (s *Service) reindex() error {
	sections, err := s.cells.Export(store.ScopeKeys(), stateVersion)
	if err != nil {
		return fmt.Errorf("rebuilding the apigatewayv2 API id index: %w", err)
	}
	scopes := map[string]aws.Scope{}
	codec := stateCodec()
	for _, sec := range sections {
		scope, err := store.ScopeKeys().Decode(strings.TrimSuffix(sec.Path, ".json"))
		if err != nil {
			return fmt.Errorf("rebuilding the apigatewayv2 API id index: section %q names no scope: %w", sec.Path, err)
		}
		st := newState(scope)
		if err := codec.Unmarshal(sec.Data, &st); err != nil {
			return fmt.Errorf("rebuilding the apigatewayv2 API id index: decoding section %q: %w", sec.Path, err)
		}
		for id := range st.APIs {
			scopes[id] = scope
		}
	}
	s.index.replace(scopes)
	return nil
}

// apiIndex maps every API id to the account and region that hold it: the
// data plane finds an API by its id alone, in any account
// (apigateway-http.md 4.1), so ids are unique across accounts. An entry
// may outlive its API by a moment around a Reset; a lookup reads the cell
// it names, which then has no such API.
type apiIndex struct {
	mu     sync.Mutex
	scopes map[string]aws.Scope
}

// reserve claims id for scope, false when an API already holds it.
func (x *apiIndex) reserve(id string, scope aws.Scope) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, taken := x.scopes[id]; taken {
		return false
	}
	x.scopes[id] = scope
	return true
}

// set records that scope holds id.
func (x *apiIndex) set(id string, scope aws.Scope) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.scopes[id] = scope
}

// release drops id.
func (x *apiIndex) release(id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.scopes, id)
}

// lookup returns the scope that holds id.
func (x *apiIndex) lookup(id string) (aws.Scope, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	scope, ok := x.scopes[id]
	return scope, ok
}

// drop removes every id whose scope covered reports true.
func (x *apiIndex) drop(covered func(aws.Scope) bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	maps.DeleteFunc(x.scopes, func(_ string, scope aws.Scope) bool { return covered(scope) })
}

// replace makes scopes the whole index.
func (x *apiIndex) replace(scopes map[string]aws.Scope) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.scopes = scopes
}
