package lambda

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/policydoc"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/lambda/furl"
	"github.com/sustinbebustin/understudy/internal/service/lambda/runtimeapi"
	"github.com/sustinbebustin/understudy/internal/store"
)

// streamingNote is what the coverage notes of function URLs say about how
// a RESPONSE_STREAM URL is served (lambda-events.md 7.5).
const streamingNote = "a RESPONSE_STREAM URL answers buffered: the stream is sent whole once the function ends, is held to a buffered response's 6,291,556 bytes where AWS streams up to 200 MB, " +
	"and an error in the middle of it answers 502; a streaming handler behind a BUFFERED URL is read as a buffered response, and so is one that does not stream behind a RESPONSE_STREAM URL, unless its payload holds the 8 NUL bytes that end a stream's prelude, what AWS does being unrecorded"

const urlNote = streamingNote + "; AWS_IAM requires a SigV4 signature, verified under sigv4 verify, and no identity or resource policy is evaluated for it under any iam.enforce mode"

// functionURL is the URL a function URL configuration answers on:
// http://<url-id>.lambda-url.<region>.localhost:<port>/, on the port the
// client addressed (ARCHITECTURE.md 14.7). The edge routes the host form
// to InvokeFunctionUrl, which BindFunctionURLs binds.
func functionURL(e kernel.Endpoint, scope aws.Scope, id string) string {
	host := furl.Host(id, scope.Region.String())
	if _, port, err := net.SplitHostPort(e.Host); err == nil && port != "" {
		host = net.JoinHostPort(host, port)
	}
	return "http://" + host + "/"
}

// FunctionURLAuth is the auth vocabulary a function URL refuses
// credentials in under sigv4 verify (edge.Options.OperationAuth): the JSON
// family's identities and texts, with 403. Lambda's function URL front end
// answers its refusals 403 (lambda-events.md 7.2, AWS-recorded); for a
// signature it refuses, reports show 403 and AWS's mismatch text, but no
// recording does, so the status is inferred (differences.md "Function URL
// refusals").
func FunctionURLAuth() auth.Vocabulary {
	v, _ := auth.VocabularyFor(awserr.JSONFamily)
	return v.WithStatus(http.StatusForbidden)
}

// FunctionURLOptions configure the function URL data plane. The zero value
// reads credential scopes against AWS's region table. Signatures are the
// edge's to verify (sigv4 verify, kernel.Call.VerifiedAuth); the data
// plane only checks a verified credential's scope against the URL.
type FunctionURLOptions struct {
	// Regions is the credential-scope region table, as the edge's.
	Regions aws.Regions
}

// BindFunctionURLs binds InvokeFunctionUrl, the function URL data plane,
// to x: the raw operation the edge routes function URL requests to, so
// each request is journaled, faultable and recorded as
// lambda:InvokeFunctionUrl. d is the Lambda service's dependencies, as
// NewExecution took them.
func (x *Execution) BindFunctionURLs(d kernel.ServiceDeps, o FunctionURLOptions) {
	u := &urlServer{x: x, opts: o}
	lambdaapi.NewBinder(d.Binder).InvokeFunctionUrl(u.serve, partial(urlNote))
}

// urlServer serves function URLs for an Execution.
type urlServer struct {
	x    *Execution
	opts FunctionURLOptions
}

// served is a function URL configuration as serving it needs it, copied
// out of the state.
type served struct {
	ref      functionRef
	authType lambdaapi.FunctionUrlAuthType
	// invokeMode is empty when the caller set none, which is BUFFERED.
	invokeMode lambdaapi.InvokeMode
	cors       *furl.CORS
	// policy is the stored resource policy document of ref's qualifier;
	// empty when there is none. authorize parses it, so a corrupt one is
	// reported rather than read as no policy.
	policy string
}

// serve is InvokeFunctionUrl (lambda-events.md 7): it finds the URL the
// request names, applies its auth type and CORS configuration, invokes the
// function synchronously with the payload 2.0 event and answers with the
// response inferred from its output. Refusals AWS words itself are
// written here; failures of the emulator and throttles are returned for
// the edge to render in Lambda's error format.
func (u *urlServer) serve(ctx context.Context, c *kernel.Call, r *http.Request, w http.ResponseWriter) *awserr.Error {
	request := ids.LambdaRequestID(c.ID())
	w.Header().Set("X-Amzn-Requestid", string(request))
	addr, ok := furl.Resolve(r.Host, escapedPath(r))
	if !ok {
		furl.Write(w, r.Method, furl.UnknownURL())
		return nil
	}
	var s served
	switch found := u.x.svc.findURL(addr).(type) {
	case urlLive:
		s = found.served
	case urlRetired:
		furl.Write(w, r.Method, furl.Forbidden())
		return nil
	case urlUnknown:
		furl.Write(w, r.Method, furl.UnknownURL())
		return nil
	}
	touch(c, s.ref.qualifiedARN())
	// Browsers never sign a preflight, so it is answered before the auth
	// type applies (furl/doc.go); it never runs the function.
	if s.cors != nil {
		if resp, ok := s.cors.Preflight(r); ok {
			furl.Write(w, r.Method, resp)
			return nil
		}
	}
	body, err := readBody(r)
	if err != nil {
		return err
	}
	verdict, err := u.authorize(c, r, s, addr)
	if err != nil {
		return err
	}
	var caller furl.Caller
	switch v := verdict.(type) {
	case refused:
		furl.Write(w, r.Method, v.resp)
		return nil
	case authorized:
		caller = v.caller
	}
	resp, err := u.invoke(ctx, c, r, request, s, addr, caller, body)
	if err != nil {
		return err
	}
	if s.cors != nil {
		s.cors.Decorate(&resp, r.Header.Get("Origin"))
	}
	furl.Write(w, r.Method, resp)
	return nil
}

// invoke runs the function for a request with its payload 2.0 event and
// infers the response: a function error or a malformed response is 502.
// request is the invocation's request id.
func (u *urlServer) invoke(ctx context.Context, c *kernel.Call, r *http.Request, request ids.LambdaRequestID, s served, addr furl.Address, caller furl.Caller, body []byte) (furl.Response, *awserr.Error) {
	// Lambda's front end always adds x-amzn-trace-id: the client's trace,
	// or else one derived as runIn derives the invocation's, at
	// admission. The function runs under the same trace.
	trace := c.Trace()
	if trace == "" {
		trace = traceID(request, c.Admitted().Wire().Unix())
	}
	payload, perr := furl.Event(eventRequest(r, addr, body), furl.Context{
		URLID:      addr.ID,
		DomainName: addr.Domain(s.ref.scope.Region.String()),
		RequestID:  string(request),
		At:         c.Admitted().Wire(),
		TraceID:    trace,
		Caller:     caller,
	})
	if perr != nil {
		return furl.Response{}, errService("Lambda could not encode the function URL request event for " + s.ref.qualifiedARN() + ": " + perr.Error())
	}
	if len(payload) > maxSyncRequest {
		return furl.Response{}, errPayloadTooLarge(maxSyncRequest)
	}
	t, err := u.x.resolve(s.ref)
	if err != nil {
		return furl.Response{}, err
	}
	res, err := u.x.runSync(outliveCaller(ctx), c, t, syncRun{payload: payload, trace: trace})
	if err != nil {
		return furl.Response{}, err
	}
	success, ok := res.outcome.(runtimeapi.Success)
	if !ok {
		return furl.BadGateway(), nil
	}
	resp, ierr := s.infer(success)
	if ierr != nil {
		u.x.k.Log().LogAttrs(ctx, slog.LevelWarn, "function URL answered 502: the function's response is malformed",
			slog.String("function", s.ref.qualifiedARN()), slog.String("problem", ierr.Error()))
		return furl.BadGateway(), nil
	}
	return resp, nil
}

// infer reads the function's response as the URL's InvokeMode has it. Behind
// a RESPONSE_STREAM URL, a response its runtime streamed or posted with a
// prelude is a stream (lambda-events.md 7.5); aws-lambda-go posts a prelude
// without the streaming header, so either is enough. What AWS answers for
// the other two pairs is unrecorded: a handler that does not stream behind
// a RESPONSE_STREAM URL is read as a buffered response unless the payload
// itself shows a prelude, and a stream behind a BUFFERED one always is.
func (s served) infer(o runtimeapi.Success) (furl.Response, error) {
	switch {
	case s.invokeMode != lambdaapi.InvokeModeResponseStream:
		return furl.Infer(o.Payload)
	case o.Mode == runtimeapi.ModeStreaming, furl.HasPrelude(o.ContentType):
		return furl.InferStream(o.ContentType, o.Payload)
	default:
		return furl.InferUnmarked(o.Payload)
	}
}

// urlSwitches are the choices about a RESPONSE_STREAM URL made without a
// recording of one (lambda-events.md 7.5): R13 recorded BUFFERED URLs only.
// furl.InferStream implements each Value.
func urlSwitches() []fidelity.Switch[string] {
	choice := func(name, value string, label evidence.Label, reason string) fidelity.Switch[string] {
		return fidelity.Switch[string]{
			Name: name, Value: value, Label: label,
			Ref: "docs/research/lambda-events.md#75-response-streaming", Record: "R13", Ops: []string{"lambda.InvokeFunctionUrl"},
			Settles: fidelity.NoScenario{Reason: "unrecorded: no RESPONSE_STREAM URL is recorded; " + reason},
		}
	}
	return []fidelity.Switch[string]{
		choice("lambda.url.stream-prelude", "status-headers-cookies-then-body", evidence.AWSDoc,
			"the Lambda guide's response streaming tutorial shows the answer"),
		choice("lambda.url.stream-without-prelude", "200-with-posted-content-type", evidence.Inferred,
			"AWS documents that the runtime's Content-Type is sent to the client, not the status"),
		choice("lambda.url.stream-prelude-defaults", "200,application/octet-stream", evidence.Inferred,
			"every documented prelude for one has a statusCode and a Content-Type"),
		choice("lambda.url.stream-never-written", "200-without-metadata", evidence.Inferred,
			"a user of AWS's Node.js runtime client reports the 200 (its issue 97), without a capture"),
		choice("lambda.url.stream-malformed-prelude", "502", evidence.Inferred,
			"a BUFFERED one answers a malformed response 502 (lambda/R13/02-resp-sc99.json)"),
	}
}

// authorization is authorize's verdict on a request.
//
//sumtype:decl
type authorization interface{ isAuthorization() }

// authorized lets the request run the function as caller.
type authorized struct{ caller furl.Caller }

// refused answers the request with resp, a 403, without running the
// function.
type refused struct{ resp furl.Response }

func (authorized) isAuthorization() {}
func (refused) isAuthorization()    {}

// authorize applies the URL's auth type (lambda-events.md 7.2). NONE
// evaluates the resource policy (public); AWS_IAM requires a SigV4
// signature (signed). The error is a URL configuration understudy stored
// but cannot apply: an unknown auth type or a resource policy it cannot
// parse.
func (u *urlServer) authorize(c *kernel.Call, r *http.Request, s served, addr furl.Address) (authorization, *awserr.Error) {
	switch s.authType {
	case lambdaapi.FunctionUrlAuthTypeNone:
		return public(s)
	case lambdaapi.FunctionUrlAuthTypeAwsIam:
		return u.signed(c, r, addr), nil
	}
	return nil, errService("Lambda cannot apply the function URL of " + s.ref.qualifiedARN() + ": its stored AuthType " + strconv.Quote(string(s.authType)) +
		" is neither NONE nor AWS_IAM. This is an understudy bug; the function did not run. UpdateFunctionUrlConfig with a valid AuthType rewrites it.")
}

// public authorizes a request to an AuthType NONE URL. Its resource policy
// must allow the public principal both lambda:InvokeFunctionUrl and
// lambda:InvokeFunction, in a request made through the URL: with
// lambda:FunctionUrlAuthType NONE and lambda:InvokedViaFunctionUrl true.
// That is the rule AWS applies since October 2025 (lambda-api.md finding
// 7); the recorded fixtures, which add only the first statement, predate
// it, and Terraform's aws_lambda_function_url adds both. The error is a
// stored policy that cannot be parsed, reported rather than read as no
// policy. The check is authz.CheckResource, which applies under every
// iam.enforce mode, as AWS's does (iam-enforcement-surfaces.md 7).
func public(s served) (authorization, *awserr.Error) {
	var doc *policydoc.Document // nil: no resource policy, which allows nothing
	if s.policy != "" {
		parsed, perr := policydoc.Parse([]byte(s.policy))
		if perr != nil {
			return nil, errService("Lambda could not read the stored resource policy of " + s.ref.qualifiedARN() + ": " + perr.Error() +
				". This is an understudy bug; the function did not run. GetPolicy returns the stored document, and RemovePermission and AddPermission rewrite it.")
		}
		doc = &parsed
	}
	keys := map[string]string{
		"lambda:FunctionUrlAuthType":   string(lambdaapi.FunctionUrlAuthTypeNone),
		"lambda:InvokedViaFunctionUrl": "true",
	}
	for _, action := range []registry.IAMAction{lambdaAction("InvokeFunctionUrl"), lambdaAction("InvokeFunction")} {
		r := authz.ResourceRequest{Caller: policydoc.Anonymous{}, Action: action, Resource: s.ref.qualifiedARN(), Keys: keys}
		if _, ok := authz.CheckResource(doc, r).(policydoc.Allowed); !ok {
			return refused{furl.Forbidden()}, nil
		}
	}
	return authorized{furl.Public{}}, nil
}

// signed authorizes a request to an AuthType AWS_IAM URL: it must carry a
// SigV4 signature. Under sigv4 verify the edge has verified the signature,
// the session token and a presigned URL's expiry on the emulator timeline
// (kernel.Call.VerifiedAuth), and only the credential's scope is the URL's
// to check; under sigv4 parse nothing is checked, as for any request.
func (u *urlServer) signed(c *kernel.Call, r *http.Request, addr furl.Address) authorization {
	a, perr := auth.Parse(r, u.opts.Regions)
	if perr != nil {
		return refused{furl.Forbidden()}
	}
	var cred auth.Credential
	switch a := a.(type) {
	case auth.SigV4Header:
		cred = a.Credential
	case auth.SigV4Query:
		cred = a.Credential
	case auth.SigV2Header, auth.SigV2Query, auth.Anonymous:
		return refused{furl.Forbidden()}
	}
	if _, verified := c.VerifiedAuth(); verified {
		if refusal := scoped(cred, addr); refusal != nil {
			return refused{*refusal}
		}
	}
	return authorized{iamCaller(c.Principal(), cred.Key)}
}

// scoped refuses a SigV4 credential not scoped to lambda or, for the host
// form, to another region than the URL's; the path fallback names no
// region. The wording follows AWS's SigV4 front end and is UNVERIFIED for
// function URLs (furl/doc.go).
func scoped(cred auth.Credential, addr furl.Address) *furl.Response {
	if cred.Service != "lambda" {
		return new(furl.Denied("InvalidSignatureException", "Credential should be scoped to correct service: 'lambda'. "))
	}
	if addr.Region != "" && cred.Region.String() != addr.Region {
		return new(furl.Denied("InvalidSignatureException", "Credential should be scoped to a valid region, not '"+cred.Region.String()+"'. "))
	}
	return nil
}

// iamCaller is the signer of an AWS_IAM request, as the event reports it
// under requestContext.authorizer.iam.
func iamCaller(p identity.Principal, key string) furl.IAMCaller {
	account, _ := identity.AccountOf(p)
	c := furl.IAMCaller{AccessKey: key, AccountID: account.String(), UserARN: identity.Render(p)}
	switch p := p.(type) {
	case identity.User:
		c.ID = p.ID
	case identity.AssumedRole:
		c.ID = p.Role.ID + ":" + p.Session
	case identity.Root:
		c.ID = account.String()
	case identity.ServicePrincipal, identity.Anonymous:
	}
	return c
}

// urlLookup is what a url id names.
//
//sumtype:decl
type urlLookup interface{ isURLLookup() }

// urlLive is a function URL configuration that exists.
type urlLive struct{ served served }

// urlRetired is the id of a deleted function URL configuration.
type urlRetired struct{}

// urlUnknown is an id no function URL configuration ever had.
type urlUnknown struct{}

func (urlLive) isURLLookup()    {}
func (urlRetired) isURLLookup() {}
func (urlUnknown) isURLLookup() {}

// findURL finds the function URL configuration addr names, in any scope
// of the region addr's host names, or of any region for the path fallback.
func (s *Service) findURL(addr furl.Address) urlLookup {
	var found urlLookup = urlUnknown{}
	for _, scope := range s.cells.Keys(store.ScopeKeys()) {
		if addr.Region != "" && scope.Region.String() != addr.Region {
			continue
		}
		cell, ok := s.cells.Lookup(scope)
		if !ok {
			continue
		}
		switch got := store.Read(cell, func(st *State) urlLookup { return st.urlByID(scope, addr.ID) }).(type) {
		case urlLive:
			return got
		case urlRetired:
			found = got
		case urlUnknown:
		}
	}
	return found
}

// urlByID finds the URL configuration whose id is id, copied so it shares
// nothing with the state, or the deleted one that had it.
func (st *State) urlByID(scope aws.Scope, id string) urlLookup {
	if st.RetiredURLs[id] {
		return urlRetired{}
	}
	for name := range st.Functions {
		f := st.Functions[name]
		for qualifier, u := range f.URLs {
			if u.ID != id {
				continue
			}
			s := served{
				ref:        functionRef{scope: scope, name: name, qualifier: qualifier},
				authType:   lambdaapi.FunctionUrlAuthType(u.AuthType),
				invokeMode: lambdaapi.InvokeMode(u.InvokeMode),
				cors:       u.Cors.forURL(),
			}
			if p, ok := f.Policies[qualifier]; ok {
				s.policy = p.document()
			}
			return urlLive{served: s}
		}
	}
	return urlUnknown{}
}

// forURL is the CORS configuration as the URL applies it, sharing nothing
// with c; nil when none is configured.
func (c *Cors) forURL() *furl.CORS {
	if c == nil {
		return nil
	}
	out := &furl.CORS{
		AllowCredentials: c.AllowCredentials != nil && *c.AllowCredentials,
		AllowHeaders:     slices.Clone(c.AllowHeaders), AllowMethods: slices.Clone(c.AllowMethods),
		AllowOrigins: slices.Clone(c.AllowOrigins), ExposeHeaders: slices.Clone(c.ExposeHeaders),
	}
	if c.MaxAge != nil {
		out.MaxAge = new(*c.MaxAge)
	}
	return out
}

// readBody reads a request's body within the synchronous invocation limit.
func readBody(r *http.Request) ([]byte, *awserr.Error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSyncRequest+1))
	if err != nil {
		return nil, awserr.RequestAborted()
	}
	if len(body) > maxSyncRequest {
		return nil, errPayloadTooLarge(maxSyncRequest)
	}
	return body, nil
}

// eventRequest is r as the request event reports it.
func eventRequest(r *http.Request, addr furl.Address, body []byte) furl.Request {
	scheme, port := "http", "80"
	if r.TLS != nil {
		scheme, port = "https", "443"
	}
	if _, p, err := net.SplitHostPort(r.Host); err == nil && p != "" {
		port = p
	}
	source := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		source = host
	}
	return furl.Request{
		Method: r.Method, RawPath: addr.RawPath, RawQuery: r.URL.RawQuery, Protocol: r.Proto,
		Host: r.Host, Header: r.Header, SourceIP: source, Scheme: scheme, Port: port, Body: body,
	}
}

// escapedPath is the escaped path exactly as the client sent it: the
// request target up to its query.
func escapedPath(r *http.Request) string {
	if strings.HasPrefix(r.RequestURI, "/") {
		path, _, _ := strings.Cut(r.RequestURI, "?")
		return path
	}
	return r.URL.EscapedPath()
}
