package codegen

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io"
	"slices"
	"strings"

	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// ServiceConfig is codegen/services/<svc>.json (ARCHITECTURE.md 5.3). Model
// names the UPSTREAM.json directory of the service's model file, so the
// generator reads one model instead of scanning them all. IAMPrefix is the
// service's IAM action prefix and its key in the Service Reference table,
// stated rather than derived: the model's arnNamespace is wrong for
// CloudWatch (monitoring, where IAM says cloudwatch; smithy-models.md 3.1).
// SDKService is the Boto3 client name the table records for the model's
// operations; it tells apart two models whose operations share one prefix
// (API Gateway v1 and v2), and may be empty for a model whose prefix no other
// model uses.
type ServiceConfig struct {
	ID             ref.ServiceID
	Service        smithy.ShapeID
	Package        string
	Model          string
	IAMPrefix      string
	SDKService     string
	ExtraProtocols []ref.ProtocolID
	// RawBinding adds a <Op>Raw binder method per operation (DynamoDB's
	// passthrough, ADR 0014).
	RawBinding bool
	// RawOperations are synthetic operations outside the model whose
	// handlers own the HTTP exchange (ADR 0003).
	RawOperations []RawOperation
	// RouteOverrides replace the route row the model derives for an
	// operation (wire-rest.md 3.2).
	RouteOverrides []RouteOverride
	// AdditionalRoutes serve an operation at a route beside the one the
	// model derives, which keeps serving it.
	AdditionalRoutes []AdditionalRoute
	// IAMPrimary names the primary action of an operation whose authorized
	// actions leave it ambiguous (smithy-models.md 8).
	IAMPrimary []IAMPrimary
	// IAMAdditions extend an operation's IAM actions with ones the Service
	// Reference omits and AWS needs.
	IAMAdditions []IAMAddition
	// Destination is APIPackage for a codegen/services file and
	// CorpusPackage for a synthetic compliance service.
	Destination Destination
	// Wiring is WireBound when the file lists boundOperations, else
	// WireAll.
	Wiring Wiring
}

// Wiring says which shapes' schemas are generated with their members
// (ADR 0001).
//
//sumtype:decl
type Wiring interface{ isWiring() }

// WireAll generates every shape's members.
type WireAll struct{}

// WireBound generates members only for the error shapes and the shapes the
// inputs and outputs of Operations, the operations a handler binds, reach.
// Every other shape keeps its schema's ID and traits but no members: its
// operations are unbound, answer 501 before reading input, and coverage
// reads only the ID. Operations are sorted and distinct.
type WireBound struct{ Operations []string }

func (WireAll) isWiring()   {}
func (WireBound) isWiring() {}

// RawOperation is one rawOperations entry: a Kind Raw descriptor with its IAM
// actions, claimed by an edge prefix or host rule rather than a route.
type RawOperation struct {
	Name string
	IAM  []registry.IAMAction
}

// RouteOverride is one routeOverrides entry: the operation's whole route row,
// method included, with the reason the model's row does not serve.
type RouteOverride struct {
	Operation string
	Method    string
	URI       string
	Headers   []string
	Reason    string
}

// AdditionalRoute is one additionalRoutes entry: a route row added beside the
// operation's modeled one rather than replacing it (a binding an older model
// gave the operation that AWS still answers), the query parameters it binds
// onto input members the modeled route reads from the body, and the reason
// and evidence. Evidence takes the overlay evidence form, as IAMAddition's.
type AdditionalRoute struct {
	Operation string
	Method    string
	URI       string
	Query     []QueryBinding
	Reason    string
	Evidence  Evidence
}

// QueryBinding binds the query parameter Param onto the input member Member.
type QueryBinding struct {
	Param  string
	Member string
}

// IAMPrimary is one iamPrimary entry: the action an operation's descriptor
// lists first, chosen from the operation's authorized actions, with the
// reason no rule picks it.
type IAMPrimary struct {
	Operation string
	Action    registry.IAMAction
	Reason    string
}

// IAMAddition is one iamAdditions entry: actions appended to an operation's
// Service Reference list, which omits them, with the reason and the evidence
// that AWS needs them. Evidence takes the overlay evidence form, one
// {label, source, validated?} object, so a service config entry is backed
// as an overlay entry is.
type IAMAddition struct {
	Operation string
	Actions   []registry.IAMAction
	Reason    string
	Evidence  Evidence
}

// ParseServiceConfig reads a service config; id is the file's base name.
func ParseServiceConfig(r io.Reader, id ref.ServiceID) (ServiceConfig, error) {
	subject := "codegen/services/" + string(id) + ".json"
	raw, err := io.ReadAll(r)
	if err != nil {
		return ServiceConfig{}, failf(StageLoad, subject, "read: %w", err)
	}
	var v struct {
		Service          string            `json:"service"`
		Package          string            `json:"package"`
		Model            string            `json:"model"`
		IAMPrefix        string            `json:"iamPrefix"`
		SDKService       string            `json:"sdkService"`
		ExtraProtocols   []string          `json:"extraProtocols"`
		RawBinding       bool              `json:"rawBinding"`
		RawOperations    []json.RawMessage `json:"rawOperations"`
		RouteOverrides   []json.RawMessage `json:"routeOverrides"`
		AdditionalRoutes []json.RawMessage `json:"additionalRoutes"`
		IAMPrimary       []json.RawMessage `json:"iamPrimary"`
		IAMAdditions     []json.RawMessage `json:"iamAdditions"`
		Bound            *[]string         `json:"boundOperations"`
	}
	if err := strictUnmarshal(raw, &v); err != nil {
		return ServiceConfig{}, failf(StageLoad, subject, "%w", err)
	}
	svc, err := smithy.Parse(v.Service)
	if err != nil {
		return ServiceConfig{}, failf(StageLoad, subject, "service: %w", err)
	}
	if !token.IsIdentifier(v.Package) || v.Package != string(id)+"api" {
		return ServiceConfig{}, failf(StageLoad, subject, "package is %q; it must be %q, the service id plus api", v.Package, string(id)+"api")
	}
	if v.Model == "" {
		return ServiceConfig{}, failf(StageLoad, subject, `"model" names the model's directory in third_party/api-models-aws/UPSTREAM.json`)
	}
	if !isIAMPrefix(v.IAMPrefix) {
		return ServiceConfig{}, failf(StageLoad, subject, `"iamPrefix" is %q; give the IAM action prefix the Service Reference lists, such as "sqs" or "cloudwatch" (not the arnNamespace "monitoring")`, v.IAMPrefix)
	}
	if v.SDKService != "" && !isIAMPrefix(v.SDKService) {
		return ServiceConfig{}, failf(StageLoad, subject, `"sdkService" is %q; give the Boto3 client name, such as "apigatewayv2" or "stepfunctions"`, v.SDKService)
	}
	cfg := ServiceConfig{
		ID: id, Service: svc, Package: v.Package, Model: v.Model, IAMPrefix: v.IAMPrefix, SDKService: v.SDKService,
		RawBinding: v.RawBinding, Destination: APIPackage{}, Wiring: WireAll{},
	}
	if v.Bound != nil {
		if err := checkBoundOperations(*v.Bound); err != nil {
			return ServiceConfig{}, failf(StageLoad, subject, "boundOperations: %w", err)
		}
		cfg.Wiring = WireBound{Operations: *v.Bound}
	}
	for _, p := range v.ExtraProtocols {
		pid, ok := protocolTraits()[p]
		if !ok {
			return ServiceConfig{}, failf(StageLoad, subject, "extraProtocols: %q is not a protocol trait id such as aws.protocols#awsQuery", p)
		}
		cfg.ExtraProtocols = append(cfg.ExtraProtocols, pid)
	}
	if cfg.RawOperations, err = parseEntries(subject, "rawOperations", v.RawOperations, parseRawOperation, func(o RawOperation) string { return o.Name }); err != nil {
		return ServiceConfig{}, err
	}
	if cfg.RouteOverrides, err = parseEntries(subject, "routeOverrides", v.RouteOverrides, parseRouteOverride, func(o RouteOverride) string { return o.Operation }); err != nil {
		return ServiceConfig{}, err
	}
	if cfg.AdditionalRoutes, err = parseEntries(subject, "additionalRoutes", v.AdditionalRoutes, parseAdditionalRoute, func(a AdditionalRoute) string { return a.Operation }); err != nil {
		return ServiceConfig{}, err
	}
	if cfg.IAMPrimary, err = parseEntries(subject, "iamPrimary", v.IAMPrimary, parseIAMPrimary, func(p IAMPrimary) string { return p.Operation }); err != nil {
		return ServiceConfig{}, err
	}
	if cfg.IAMAdditions, err = parseEntries(subject, "iamAdditions", v.IAMAdditions, parseIAMAddition, func(a IAMAddition) string { return a.Operation }); err != nil {
		return ServiceConfig{}, err
	}
	return cfg, nil
}

// checkBoundOperations refuses a boundOperations list that is not sorted,
// distinct operation names: sorted, a newly bound operation is a one-line
// diff in a predictable place.
func checkBoundOperations(names []string) error {
	for i, n := range names {
		if !token.IsExported(n) {
			return fmt.Errorf("%q is not an operation name such as CreateQueue", n)
		}
		if i == 0 {
			continue
		}
		switch prev := names[i-1]; {
		case prev == n:
			return fmt.Errorf("%s is listed twice; remove one", n)
		case prev > n:
			return fmt.Errorf("%s comes after %s; keep the list sorted", n, prev)
		}
	}
	return nil
}

// parseEntries parses the entries of a per-operation list field, refusing a
// second entry for one operation.
func parseEntries[T any](subject, field string, raws []json.RawMessage, parse func(json.RawMessage) (T, error), operation func(T) string) ([]T, error) {
	var out []T
	for i, r := range raws {
		e, err := parse(r)
		if err != nil {
			return nil, failf(StageLoad, subject, "%s[%d]: %w", field, i, err)
		}
		if slices.ContainsFunc(out, func(x T) bool { return operation(x) == operation(e) }) {
			return nil, failf(StageLoad, subject, "%s[%d]: %s has two entries; merge them into one", field, i, operation(e))
		}
		out = append(out, e)
	}
	return out, nil
}

func parseIAMPrimary(raw json.RawMessage) (IAMPrimary, error) {
	var v struct {
		Operation string `json:"operation"`
		Action    string `json:"action"`
		Reason    string `json:"reason"`
	}
	if err := strictUnmarshal(raw, &v); err != nil {
		return IAMPrimary{}, err
	}
	if !token.IsExported(v.Operation) || v.Reason == "" {
		return IAMPrimary{}, errors.New(`an entry needs "operation", "action" and the "reason" that action is the primary one`)
	}
	act, err := parseIAMAction(v.Action)
	if err != nil {
		return IAMPrimary{}, err
	}
	return IAMPrimary{Operation: v.Operation, Action: act, Reason: v.Reason}, nil
}

func parseIAMAddition(raw json.RawMessage) (IAMAddition, error) {
	var v struct {
		Operation string          `json:"operation"`
		Actions   []string        `json:"actions"`
		Reason    string          `json:"reason"`
		Evidence  json.RawMessage `json:"evidence"`
	}
	if err := strictUnmarshal(raw, &v); err != nil {
		return IAMAddition{}, err
	}
	if !token.IsExported(v.Operation) || len(v.Actions) == 0 || v.Reason == "" || len(v.Evidence) == 0 {
		return IAMAddition{}, errors.New(`an entry needs "operation", the "actions" it adds, the "reason" the Service Reference omits them and their "evidence"`)
	}
	out := IAMAddition{Operation: v.Operation, Reason: v.Reason}
	for _, a := range v.Actions {
		act, err := parseIAMAction(a)
		if err != nil {
			return IAMAddition{}, err
		}
		if slices.Contains(out.Actions, act) {
			return IAMAddition{}, fmt.Errorf("%s is listed twice; remove one", act)
		}
		out.Actions = append(out.Actions, act)
	}
	ev, err := parseEntryEvidence(v.Evidence)
	if err != nil {
		return IAMAddition{}, err
	}
	out.Evidence = ev
	return out, nil
}

// parseEntryEvidence reads the evidence of a service config entry: one
// overlay evidence object covering the whole entry.
func parseEntryEvidence(raw json.RawMessage) (Evidence, error) {
	if raw[0] == '[' {
		return Evidence{}, errors.New("evidence: give one {label, source, validated?} object; the list form belongs to overlays")
	}
	ev, err := parseEvidence(raw)
	if err != nil {
		return Evidence{}, fmt.Errorf("evidence: %w", err)
	}
	return ev[0], nil
}

func parseAdditionalRoute(raw json.RawMessage) (AdditionalRoute, error) {
	var v struct {
		Operation string `json:"operation"`
		Method    string `json:"method"`
		URI       string `json:"uri"`
		Query     []struct {
			Param  string `json:"param"`
			Member string `json:"member"`
		} `json:"query"`
		Reason   string          `json:"reason"`
		Evidence json.RawMessage `json:"evidence"`
	}
	if err := strictUnmarshal(raw, &v); err != nil {
		return AdditionalRoute{}, err
	}
	if !token.IsExported(v.Operation) || v.Method == "" || v.URI == "" || v.Reason == "" || len(v.Evidence) == 0 {
		return AdditionalRoute{}, errors.New(`an entry needs "operation", "method", "uri", the "reason" the modeled route does not serve and its "evidence"`)
	}
	hb, err := registry.ParseHTTPBinding(v.Method, v.URI)
	if err != nil {
		return AdditionalRoute{}, err
	}
	out := AdditionalRoute{Operation: v.Operation, Method: v.Method, URI: v.URI, Reason: v.Reason}
	for i, q := range v.Query {
		switch {
		case q.Param == "" || q.Member == "":
			return AdditionalRoute{}, fmt.Errorf(`query[%d]: a binding needs the query "param" and the input "member" it binds`, i)
		case slices.ContainsFunc(out.Query, func(b QueryBinding) bool { return b.Param == q.Param }):
			return AdditionalRoute{}, fmt.Errorf("query[%d]: the parameter %s is bound twice; remove one", i, q.Param)
		case slices.ContainsFunc(out.Query, func(b QueryBinding) bool { return b.Member == q.Member }):
			return AdditionalRoute{}, fmt.Errorf("query[%d]: the member %s is bound twice; remove one", i, q.Member)
		case slices.ContainsFunc(hb.Query, func(m registry.QueryMatch) bool { return queryKeyOf(m) == q.Param }):
			return AdditionalRoute{}, fmt.Errorf("query[%d]: the uri already requires the parameter %s as a literal; a literal is a matching condition, not a binding", i, q.Param)
		}
		out.Query = append(out.Query, QueryBinding{Param: q.Param, Member: q.Member})
	}
	if out.Evidence, err = parseEntryEvidence(v.Evidence); err != nil {
		return AdditionalRoute{}, err
	}
	return out, nil
}

func parseRawOperation(raw json.RawMessage) (RawOperation, error) {
	var v struct {
		Name string   `json:"name"`
		IAM  []string `json:"iam"`
	}
	if err := strictUnmarshal(raw, &v); err != nil {
		return RawOperation{}, err
	}
	if !token.IsExported(v.Name) {
		return RawOperation{}, fmt.Errorf("name %q must be an exported operation name such as InvokeFunctionUrl", v.Name)
	}
	op := RawOperation{Name: v.Name}
	for _, a := range v.IAM {
		act, err := parseIAMAction(a)
		if err != nil {
			return RawOperation{}, err
		}
		op.IAM = append(op.IAM, act)
	}
	return op, nil
}

// parseIAMAction reads prefix:Action.
func parseIAMAction(s string) (registry.IAMAction, error) {
	prefix, name, ok := strings.Cut(s, ":")
	if !ok || !isIAMPrefix(prefix) || !token.IsExported(name) {
		return registry.IAMAction{}, fmt.Errorf("%q is not an IAM action prefix:Action, such as lambda:InvokeFunctionUrl", s)
	}
	return registry.IAMAction{Prefix: prefix, Name: name}, nil
}

func parseRouteOverride(raw json.RawMessage) (RouteOverride, error) {
	var v RouteOverride
	var w struct {
		Operation string   `json:"operation"`
		Method    string   `json:"method"`
		URI       string   `json:"uri"`
		Headers   []string `json:"headers"`
		Reason    string   `json:"reason"`
	}
	if err := strictUnmarshal(raw, &w); err != nil {
		return v, err
	}
	v = RouteOverride(w)
	if v.Operation == "" || v.Method == "" || v.URI == "" || v.Reason == "" {
		return v, errors.New(`an override needs "operation", "method", "uri" and the "reason" the model's row does not serve`)
	}
	if _, err := registry.ParseHTTPBinding(v.Method, v.URI); err != nil {
		return v, err
	}
	return v, nil
}

// isIAMPrefix reports whether s has the shape of an IAM service prefix:
// lowercase letters, digits and hyphens, starting with a letter.
func isIAMPrefix(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, c := range []byte(s) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// protocolTraits maps protocol trait ids onto protocol ids.
func protocolTraits() map[string]ref.ProtocolID {
	return map[string]ref.ProtocolID{
		traitAWSJSON10: ref.AWSJSON10,
		traitAWSJSON11: ref.AWSJSON11,
		traitAWSQuery:  ref.AWSQuery,
		traitEC2Query:  ref.EC2Query,
		traitRESTJSON1: ref.RESTJSON1,
		traitRESTXML:   ref.RESTXML,
		traitRPCv2CBOR: ref.RPCv2CBOR,
	}
}
