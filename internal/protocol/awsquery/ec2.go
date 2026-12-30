package awsquery

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net/http"

	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/protocol/xmlw"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// EC2Codec is the codec for the ec2Query protocol, awsQuery with other
// request keys and envelopes (ADR 0021). The zero EC2Codec is ready to use.
type EC2Codec struct{}

// Protocol returns the protocol id the codec registers under.
func (EC2Codec) Protocol() ref.ProtocolID { return ref.EC2Query }

// Claim decides whether r is an ec2Query request: awsQuery's shape, a form
// body or a GET with Action, whose Version names a service that speaks
// ec2Query. The Version alone tells the two protocols apart, since their
// requests look alike; the signing name is not consulted. The body is put
// back as Codec.Claim puts it back.
func (EC2Codec) Claim(r *http.Request, reg *registry.Registry, _ string) Claim {
	action, version, reason := actionAndVersion(r)
	if reason != "" {
		return Declined{Reason: reason}
	}
	if op, ok := reg.ByQueryAction(ref.EC2Query, action, version); ok {
		return Claimed{Op: op}
	}
	svc, ok := reg.ByQueryVersion(ref.EC2Query, version)
	if !ok {
		return Declined{Reason: fmt.Sprintf("Version %q names no service that speaks ec2Query", version)}
	}
	return UnknownOperation{Service: svc, Operation: action}
}

// Decode is Codec.Decode with ec2Query's keys: a member's ec2QueryName,
// else its capitalized xmlName or name, and every list directly under N.
func (EC2Codec) Decode(r *http.Request, op *registry.Operation, in smithy.Deserializable) *awserr.Error {
	return decode(r, op, in, ec2)
}

// Encode serializes out into <OpResponse xmlns>members<requestId/></OpResponse>:
// the members sit in the response element itself, with no OpResult and no
// ResponseMetadata. An operation without output has the request id alone.
func (EC2Codec) Encode(op *registry.Operation, requestID string, out smithy.Serializable, status int) (Response, *awserr.Error) {
	var buf bytes.Buffer
	writeProlog(&buf, op.Service)
	s := newSerializer(xmlw.New(&buf))
	s.start(op.ID.Name+"Response", op.Service.XMLNamespace)
	if op.Output != nil && op.Output.Type != smithy.TypeUnit {
		out.Serialize(s)
	}
	err := s.done()
	if err == nil {
		s.leaf("requestId", requestID)
		s.end()
		err = s.w.Close()
	}
	if err != nil {
		return Response{}, awserr.Internalf(fmt.Errorf("encoding the %s output: %w", op.ID, err))
	}
	return Response{Status: status, Header: ec2Header(requestID, buf.Len()), Body: buf.Bytes()}, nil
}

// EncodeError renders e as
// <Response><Errors><Error><Code/><Message/></Error></Errors><RequestID/></Response>,
// the one place EC2's clients read a code and message from. There is no
// Type and no namespace. The code, the message, the members and the extra
// fields are chosen as Codec.EncodeError chooses them. svc may be nil for a
// request no service claimed.
func (c EC2Codec) EncodeError(svc *registry.Service, requestID string, e *awserr.Error) Response {
	body, err := ec2ErrorBody(svc, requestID, e, e.Fields)
	if members, ok := errors.AsType[*membersError](err); ok {
		return c.EncodeError(svc, requestID, awserr.Internalf(members))
	}
	if err != nil {
		body, _ = ec2ErrorBody(svc, requestID, e, nil) //nolint:errcheck // as in Codec.EncodeError: without the fields the document always forms
	}
	h := ec2Header(requestID, len(body))
	for _, x := range e.Headers {
		h.Add(x.Name, x.Value)
	}
	return Response{Status: errorStatus(e.ID), Header: h, Body: body}
}

func ec2ErrorBody(svc *registry.Service, requestID string, e *awserr.Error, fields []awserr.Field) ([]byte, error) {
	var buf bytes.Buffer
	writeProlog(&buf, svc)
	s := newSerializer(xmlw.New(&buf))
	s.start("Response", "")
	s.start("Errors", "")
	s.start("Error", "")
	s.leaf("Code", cmp.Or(e.ID.QueryCode, e.ID.Shape.Name()))
	if msg := e.MessageFor(ref.EC2Query); msg != "" {
		s.leaf("Message", msg)
	}
	if err := errorDetails(s, e, fields); err != nil {
		return nil, err
	}
	s.end()
	s.end()
	s.leaf("RequestID", requestID)
	s.end()
	if err := s.w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ec2Header is header with the charset EC2 names in its Content-Type, as
// every ec2Query case of the compliance corpus expects.
func ec2Header(requestID string, n int) http.Header {
	h := header(requestID, n)
	h.Set("Content-Type", "text/xml;charset=UTF-8")
	return h
}
