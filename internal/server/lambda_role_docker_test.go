//go:build docker

package server_test

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/server"
)

// identityFunction reports who it is and whether it may write to the
// bucket the event names, and sends a message to the event's queue.
const identityFunction = `import boto3
from botocore.exceptions import ClientError


def handler(event, context):
    user_id = boto3.client("sts").get_caller_identity()["UserId"]
    boto3.client("sqs").send_message(QueueUrl=event["queue"], MessageBody="sent by the function")
    try:
        boto3.client("s3").put_object(Bucket=event["bucket"], Key=context.function_name, Body=b"x")
        put = "ok"
    except ClientError as err:
        put = err.response["Error"]["Code"]
    return {"UserID": user_id, "Put": put}
`

// createdRoleID creates the role name, which trusts Lambda and allows
// identityFunction's calls, and returns its unique id.
func createdRoleID(t *testing.T, endpoint, name string) string {
	t.Helper()
	got := query(t, dummy, endpoint, "iam", url.Values{
		"Action": {"CreateRole"}, "Version": {"2010-05-08"}, "RoleName": {name}, "AssumeRolePolicyDocument": {trustOf("lambda.amazonaws.com")},
	})
	var out struct {
		RoleID string `xml:"CreateRoleResult>Role>RoleId"`
	}
	if err := xml.Unmarshal([]byte(got.body), &out); err != nil || got.status != http.StatusOK || !strings.HasPrefix(out.RoleID, "AROA") {
		t.Fatalf("CreateRole %s = %d %s", name, got.status, got.body)
	}
	iamAsRoot(t, endpoint, url.Values{
		"Action": {"PutRolePolicy"}, "RoleName": {name}, "PolicyName": {"p"},
		"PolicyDocument": {`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["sqs:SendMessage","s3:PutObject","logs:*"],"Resource":"*"}]}`},
	})
	return out.RoleID
}

// A function's own calls carry <role id>:<function name> wherever AWS shows
// a role session's unique id: GetCallerIdentity's UserId (iam-sts-kms.md
// 4.1), SQS's SenderId, S3's principalId (recorded for a role session,
// testdata/parity/sqs/R17/02-events-1.json) and aws:userid. So a bucket
// policy that denies every principal but one role's sessions, the pattern
// "StringLike": {"aws:userId": "AROA1234567890EXAMPLE:*"} of the IAM User
// Guide's "IAM identifiers", lets that role's function in under enforce and
// keeps another role's out.
func TestFunctionCallsCarryTheRoleID(t *testing.T) {
	c, endpoint := adminServer(t, server.Config{Docker: dockerConfig(t), IAMEnforce: server.IAMEnforceEnforce})
	insider, outsider := createdRoleID(t, endpoint, "insider"), createdRoleID(t, endpoint, "outsider")

	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"sent"}`)
	mustSQS(t, endpoint, "CreateQueue", `{"QueueName":"records"}`)
	setQueuePolicy(t, endpoint, "records", accountPolicy("s3.amazonaws.com", "records", "000000000000"))
	mustS3(t, http.MethodPut, endpoint+"/locked", "", http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/locked?notification", `<NotificationConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><QueueConfiguration>`+
		`<Queue>arn:aws:sqs:us-east-1:000000000000:records</Queue><Event>s3:ObjectCreated:*</Event></QueueConfiguration></NotificationConfiguration>`, http.StatusOK)
	mustS3(t, http.MethodPut, endpoint+"/locked?policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:PutObject",`+
		`"Resource":"arn:aws:s3:::locked/*","Condition":{"StringNotLike":{"aws:userid":["`+insider+`:*"]}}}]}`, http.StatusNoContent)

	pkg := base64.StdEncoding.EncodeToString(packageOf(t, "app.py", identityFunction))
	sent := endpoint + "/000000000000/sent"
	for _, f := range []struct{ role, id, put string }{
		{"insider", insider, "ok"},
		{"outsider", outsider, "AccessDenied"},
	} {
		name := f.role + "-fn"
		want := f.id + ":" + name
		body := `{"FunctionName":"` + name + `","Runtime":"python3.13","Handler":"app.handler","Timeout":60,` +
			`"Role":"arn:aws:iam::000000000000:role/` + f.role + `","Code":{"ZipFile":"` + pkg + `"}}`
		if w := signedCall(t, dummy, "lambda", newRequest(t, http.MethodPost, endpoint+"/2015-03-31/functions", body), body); w.status != http.StatusCreated {
			t.Fatalf("CreateFunction %s = %d %s", name, w.status, w.body)
		}
		event := `{"queue":"` + sent + `","bucket":"locked"}`
		w := signedCall(t, dummy, "lambda", newRequest(t, http.MethodPost, endpoint+"/2015-03-31/functions/"+name+"/invocations", event), event)
		var got struct{ UserID, Put string }
		if err := json.Unmarshal([]byte(w.body), &got); err != nil || w.status != http.StatusOK || w.header.Get("X-Amz-Function-Error") != "" {
			t.Fatalf("Invoke %s = %d %s", name, w.status, w.body)
		}
		if got.UserID != want || got.Put != f.put {
			t.Errorf("%s: UserId %q and PutObject %q, want %q and %q", name, got.UserID, got.Put, want, f.put)
		}
		var messages struct {
			Messages []struct{ Attributes struct{ SenderID string } }
		}
		out := mustSQS(t, endpoint, "ReceiveMessage", `{"QueueUrl":"`+sent+`","AttributeNames":["SenderId"]}`)
		if err := json.Unmarshal([]byte(out), &messages); err != nil || len(messages.Messages) != 1 || messages.Messages[0].Attributes.SenderID != want {
			t.Errorf("%s sent %s, want one message with SenderId %s", name, out, want)
		}
	}

	records := strings.Join(queueBodies(t, c, endpoint, "records"), "\n")
	if want := `"principalId":"AWS:` + insider + `:insider-fn"`; !strings.Contains(records, want) {
		t.Errorf("S3's notifications = %s, want %s", records, want)
	}
}
