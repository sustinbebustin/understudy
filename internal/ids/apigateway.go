package ids

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// API Gateway identifier types (apigateway-http.md 2.5). Their shapes are
// inferred from AWS's samples (UNVERIFIED, APIGW2-03).
type (
	// APIGatewayAPIID is an API Gateway API id: 10 lower-case letters and
	// digits, such as r3pmxmplak. HTTP and REST APIs share the namespace,
	// since an execute-api host names an API by its id alone.
	APIGatewayAPIID string
	// APIGatewayChildID is the id of a route, an integration or a
	// deployment of an API: lower-case letters and digits, 7 for a route
	// or an integration and 6 for a deployment.
	APIGatewayChildID string
	// APIGatewayRequestID is the apigw-requestid of an execute-api
	// request: 16 characters of the URL-safe base64 alphabet, the last
	// "=", such as LV7fzho-PHcEJPw=.
	APIGatewayRequestID string
)

const (
	// apigatewayAlphabet is the 36 characters of every API Gateway id.
	apigatewayAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

	apigatewayAPIIDLen        = 10 // r3pmxmplak
	apigatewayRouteIDLen      = 7  // 72jz1wk
	apigatewayDeploymentIDLen = 6  // 53lz9l
	// REST API resources (apigateway-rest.md 3.10).
	apigatewayRootResourceIDLen = 10 // svzr2028x8
	apigatewayResourceIDLen     = 6  // 6sxz2j
	// apigatewayRequestIDBytes encode, padded, to 16 base64 characters
	// ending in one "=".
	apigatewayRequestIDBytes = 11
	// apigatewayTraceIDBytes are the 24 hex digits that end a trace
	// header's Root.
	apigatewayTraceIDBytes = 12
)

// APIGatewayAPIID mints an API id from KindAPIGatewayAPIID. The caller
// redraws one an account already holds.
func (s *Source) APIGatewayAPIID() APIGatewayAPIID {
	return APIGatewayAPIID(s.apigatewayChars(KindAPIGatewayAPIID, apigatewayAPIIDLen))
}

// APIGatewayRouteID mints a route id from KindAPIGatewayChildID.
func (s *Source) APIGatewayRouteID() APIGatewayChildID {
	return APIGatewayChildID(s.apigatewayChars(KindAPIGatewayChildID, apigatewayRouteIDLen))
}

// APIGatewayIntegrationID mints an integration id from
// KindAPIGatewayChildID, as long as a route id: no AWS sample shows an
// integration id's length (UNVERIFIED, APIGW2-03).
func (s *Source) APIGatewayIntegrationID() APIGatewayChildID {
	return APIGatewayChildID(s.apigatewayChars(KindAPIGatewayChildID, apigatewayRouteIDLen))
}

// APIGatewayDeploymentID mints a deployment id from KindAPIGatewayChildID.
func (s *Source) APIGatewayDeploymentID() APIGatewayChildID {
	return APIGatewayChildID(s.apigatewayChars(KindAPIGatewayChildID, apigatewayDeploymentIDLen))
}

// APIGatewayRootResourceID mints the id of a REST API's root resource
// from KindAPIGatewayChildID: 10 characters, as the documented root ids
// (apigateway-rest.md 3.10; UNVERIFIED, APIGW1-02).
func (s *Source) APIGatewayRootResourceID() APIGatewayChildID {
	return APIGatewayChildID(s.apigatewayChars(KindAPIGatewayChildID, apigatewayRootResourceIDLen))
}

// APIGatewayResourceID mints the id of a REST API's child resource from
// KindAPIGatewayChildID: 6 characters, as the documented child ids
// (apigateway-rest.md 3.10; UNVERIFIED, APIGW1-02).
func (s *Source) APIGatewayResourceID() APIGatewayChildID {
	return APIGatewayChildID(s.apigatewayChars(KindAPIGatewayChildID, apigatewayResourceIDLen))
}

// APIGatewayRequestIDFor derives the apigw-requestid of an execute-api
// call from the call's request id, drawing nothing from any stream, as a
// Lambda invocation's request id is the call's own. It is the padded
// URL-safe base64 of the first 11 bytes of the SHA-256 of the call id's
// text, so the header and the event's requestContext.requestId agree and
// distinct calls get distinct values.
func APIGatewayRequestIDFor(call RequestID) APIGatewayRequestID {
	sum := sha256.Sum256([]byte(call))
	return APIGatewayRequestID(base64.URLEncoding.EncodeToString(sum[:apigatewayRequestIDBytes]))
}

// APIGatewayTraceIDFor derives the X-Amzn-Trace-Id header API Gateway adds
// to an execute-api request from the call's request id and its request
// time in epoch seconds, drawing nothing from any stream: the Root= part
// alone, Root=1-<8 hex>-<24 hex>, as every recorded proxy event carries it
// (APIGW1 16-get, APIGW2-07 01-get, recorded 2026-11-03;
// apigateway-rest.md 5.1, apigateway-http.md 5.1). The 8 digits are the
// low 32 bits of epoch, so the form holds whatever the emulator clock
// reads. The 24 are the 12 bytes of the SHA-256 of the call id's text
// after the 11 that APIGatewayRequestIDFor encodes, so a call's two
// derived values share none.
func APIGatewayTraceIDFor(call RequestID, epoch int64) string {
	sum := sha256.Sum256([]byte(call))
	id := sum[apigatewayRequestIDBytes : apigatewayRequestIDBytes+apigatewayTraceIDBytes]
	return fmt.Sprintf("Root=1-%08x-%x", epoch&0xffffffff, id)
}

// apigatewayChars draws n characters uniformly from apigatewayAlphabet.
// chars cannot, since 36 is no power of two, so this samples by rejection:
// a stream byte of 252 (7 x 36) or more is skipped, and an accepted one is
// taken mod 36, at the cost of an occasional extra draw.
func (s *Source) apigatewayChars(k Kind, n uint) string {
	const limit = 256 - 256%len(apigatewayAlphabet)
	out := make([]byte, 0, n)
	for uint(len(out)) < n {
		for _, r := range s.Draw(k, n-uint(len(out))) {
			if int(r) < limit {
				out = append(out, apigatewayAlphabet[int(r)%len(apigatewayAlphabet)])
			}
		}
	}
	return string(out)
}
