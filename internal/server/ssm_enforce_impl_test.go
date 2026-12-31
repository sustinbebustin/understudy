package server_test

import (
	"net/http"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/ssmapi"
	"github.com/sustinbebustin/understudy/internal/server"
)

// ssmCall sends one Parameter Store request signed by s.
func ssmCall(t *testing.T, s signer, endpoint, op, body string) wire {
	t.Helper()
	return jsonCall(t, s, endpoint, "ssm", "1.1", "AmazonSSM."+op, body)
}

// Under enforce, GetParameter by the ARN of another account's parameter is
// denied at step 8 with SSM's denial identity before any lookup: the
// resource is named by the request and SSM has no resource policy to grant
// it. AWS denies it whatever the caller's policies
// (ssm-parameters.md 3.3; SSM-29 step 01), so under off the handler denies
// it too, and another Region's ARN answers ValidationException in both
// modes (SSM-29 step 02).
func TestEnforceForeignParameterARN(t *testing.T) {
	const (
		foreignAccount = `{"Name":"arn:aws:ssm:us-east-1:111111111111:parameter/x"}`
		foreignRegion  = `{"Name":"arn:aws:ssm:eu-west-1:000000000000:parameter/x"}`
	)
	_, endpoint, u := enforced(t, server.IAMEnforceEnforce)
	putUserPolicy(t, endpoint, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:*","Resource":"*"}]}`)

	deny := ssmapi.DenialError()
	if w := ssmCall(t, u, endpoint, "GetParameter", foreignAccount); w.status != deny.Status || jsonType(w) != shortName(deny) {
		t.Errorf("enforce: GetParameter by another account's ARN = %d %q %s; want %d %q", w.status, jsonType(w), w.body, deny.Status, shortName(deny))
	}
	if w := ssmCall(t, u, endpoint, "GetParameter", foreignRegion); w.status != http.StatusBadRequest || jsonType(w) != "ValidationException" {
		t.Errorf("enforce: GetParameter by another Region's ARN = %d %q %s; want 400 ValidationException", w.status, jsonType(w), w.body)
	}

	_, offEndpoint, offUser := enforced(t, server.IAMEnforceOff)
	if w := ssmCall(t, offUser, offEndpoint, "GetParameter", foreignAccount); w.status != deny.Status || jsonType(w) != shortName(deny) {
		t.Errorf("off: GetParameter by another account's ARN = %d %q %s; want %d %q", w.status, jsonType(w), w.body, deny.Status, shortName(deny))
	}
}
