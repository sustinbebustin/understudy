package server_test

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/server"
)

// The configuration set these tests name and the ARNs a send through it is
// authorized on (iam-enforcement-surfaces.md 10.6).
const (
	sesSet      = "orders"
	sesSetARNs  = "arn:aws:ses:us-east-1:000000000000:configuration-set/"
	sesSetARN   = sesSetARNs + sesSet
	sesIdentity = "arn:aws:ses:us-east-1:000000000000:identity/"
)

// sesSetForm is one way a send names a configuration set: the operation,
// the content, and the member or the raw X-SES-CONFIGURATION-SET header.
// action is the action the send is authorized as. send names set, or no
// set when it is empty.
type sesSetForm struct {
	name, action string
	v2           bool
	send         func(t *testing.T, s signer, endpoint, set string) wire
}

// sesRawMessage is a raw message from sesSender to the simulator, base64,
// naming set in its X-SES-CONFIGURATION-SET header when set is not empty.
func sesRawMessage(set string) string {
	headers := "From: " + sesSender + "\r\nTo: " + sesSimulatorTo + "\r\nSubject: s\r\n"
	if set != "" {
		headers += "X-SES-CONFIGURATION-SET: " + set + "\r\n"
	}
	return base64.StdEncoding.EncodeToString([]byte(headers + "\r\nb\r\n"))
}

// sesSetForms are every send form that can name a configuration set; the
// templated ones send the template "t" sesSetServer stores.
func sesSetForms() []sesSetForm {
	v1 := func(members url.Values) func(*testing.T, signer, string, string) wire {
		return func(t *testing.T, s signer, endpoint, set string) wire {
			t.Helper()
			v := sesV1Values(sesShape{}, members)
			if set != "" {
				v.Set("ConfigurationSetName", set)
			}
			return queryCall(t, s, endpoint, "ses", v)
		}
	}
	v2 := func(content map[string]any) func(*testing.T, signer, string, string) wire {
		return func(t *testing.T, s signer, endpoint, set string) wire {
			t.Helper()
			body := map[string]any{
				"FromEmailAddress": sesSender, "Destination": map[string][]string{"ToAddresses": {sesSimulatorTo}}, "Content": content,
			}
			if set != "" {
				body["ConfigurationSetName"] = set
			}
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			return sesV2Send(t, s, endpoint, string(data))
		}
	}
	return []sesSetForm{
		{name: "v1 SendEmail", action: "ses:SendEmail", send: v1(url.Values{"Action": {"SendEmail"}, "Message.Subject.Data": {"s"}, "Message.Body.Text.Data": {"b"}})},
		{name: "v1 SendTemplatedEmail", action: "ses:SendTemplatedEmail", send: v1(url.Values{"Action": {"SendTemplatedEmail"}, "Template": {"t"}, "TemplateData": {"{}"}})},
		{name: "v1 SendRawEmail, the member", action: "ses:SendRawEmail", send: func(t *testing.T, s signer, endpoint, set string) wire {
			t.Helper()
			v := url.Values{"Action": {"SendRawEmail"}, "Version": {sesV1Version}, "RawMessage.Data": {sesRawMessage("")}}
			if set != "" {
				v.Set("ConfigurationSetName", set)
			}
			return queryCall(t, s, endpoint, "ses", v)
		}},
		{name: "v1 SendRawEmail, the header", action: "ses:SendRawEmail", send: func(t *testing.T, s signer, endpoint, set string) wire {
			t.Helper()
			return queryCall(t, s, endpoint, "ses", url.Values{"Action": {"SendRawEmail"}, "Version": {sesV1Version}, "RawMessage.Data": {sesRawMessage(set)}})
		}},
		{name: "v2 Simple", action: "ses:SendEmail", v2: true, send: v2(map[string]any{"Simple": map[string]any{
			"Subject": map[string]string{"Data": "s"}, "Body": map[string]any{"Text": map[string]string{"Data": "b"}},
		}})},
		{name: "v2 Template", action: "ses:SendEmail", v2: true, send: v2(map[string]any{"Template": map[string]string{"TemplateName": "t", "TemplateData": "{}"}})},
		{name: "v2 Raw, the member", action: "ses:SendRawEmail", v2: true, send: func(t *testing.T, s signer, endpoint, set string) wire {
			t.Helper()
			body := `{"Content":{"Raw":{"Data":"` + sesRawMessage("") + `"}}}`
			if set != "" {
				body = `{"ConfigurationSetName":"` + set + `","Content":{"Raw":{"Data":"` + sesRawMessage("") + `"}}}`
			}
			return sesV2Send(t, s, endpoint, body)
		}},
		{name: "v2 Raw, the header", action: "ses:SendRawEmail", v2: true, send: func(t *testing.T, s signer, endpoint, set string) wire {
			t.Helper()
			return sesV2Send(t, s, endpoint, `{"Content":{"Raw":{"Data":"`+sesRawMessage(set)+`"}}}`)
		}},
	}
}

// sesSetServer is a server under mode with sesSender verified, the
// template "t" and the configuration set sesSet, all made by the root.
func sesSetServer(t *testing.T, mode server.IAMEnforce) (c *admin.Client, endpoint string) {
	t.Helper()
	c, endpoint = adminServer(t, sesConfig(mode))
	for _, v := range []url.Values{
		{"Action": {"VerifyEmailIdentity"}, "EmailAddress": {sesSender}},
		{"Action": {"CreateTemplate"}, "Template.TemplateName": {"t"}, "Template.SubjectPart": {"s"}, "Template.TextPart": {"b"}},
		{"Action": {"CreateConfigurationSet"}, "ConfigurationSet.Name": {sesSet}},
	} {
		v.Set("Version", sesV1Version)
		if w := queryCall(t, dummy, endpoint, "ses", v); w.status != http.StatusOK {
			t.Fatalf("%s = %d %s", v.Get("Action"), w.status, w.body)
		}
	}
	return c, endpoint
}

// sesUser is a new IAM user named name holding the statements, a policy's
// Statement elements, and its access key.
func sesUser(t *testing.T, endpoint, name string, statements ...string) signer {
	t.Helper()
	s := accessKey(t, endpoint, name)
	doc := `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
	got := query(t, dummy, endpoint, "iam", url.Values{
		"Action": {"PutUserPolicy"}, "Version": {"2010-05-08"}, "UserName": {name}, "PolicyName": {"p"}, "PolicyDocument": {doc},
	})
	if got.status != http.StatusOK {
		t.Fatalf("PutUserPolicy for %s = %d %s", name, got.status, got.body)
	}
	return s
}

// sesSendsOn is a statement with effect on every send action over
// resources, which are ARNs or "*" and so need no JSON escaping.
func sesSendsOn(effect string, resources ...string) string {
	return `{"Effect":"` + effect + `","Action":"ses:Send*","Resource":["` + strings.Join(resources, `","`) + `"]}`
}

// sesRefusedOn is the resource w's SES send denial names, "" when w is a
// success. The denial is SES's own (SES-28): 403, v1 AccessDenied of Type
// Sender or v2 AccessDeniedException under "Message", in the send grammar
// "User '<user>' is not authorized to perform '<action>' on resource
// '<arn>'" naming f's action. Any other answer fails the test.
func sesRefusedOn(t *testing.T, f sesSetForm, user string, w wire) string {
	t.Helper()
	if w.status == http.StatusOK {
		return ""
	}
	head := "User 'arn:aws:iam::000000000000:user/" + user + "' is not authorized to perform '" + f.action + "' on resource '"
	var message string
	var identity bool
	if f.v2 {
		var body map[string]string
		if err := json.Unmarshal([]byte(w.body), &body); err != nil {
			t.Fatalf("%s as %s = %d %s, which is not a JSON object of strings: %v", f.name, user, w.status, w.body, err)
		}
		message, identity = body["Message"], jsonType(w) == "AccessDeniedException"
	} else {
		e := parseXMLError(t, w)
		message, identity = e.Message, e.Code == "AccessDenied" && e.Type == "Sender"
	}
	resource, quoted := strings.CutSuffix(strings.TrimPrefix(message, head), "'")
	if w.status != http.StatusForbidden || !identity || !strings.HasPrefix(message, head) || !quoted {
		t.Fatalf("%s as %s = %d %s, want 200 or the SES denial starting %q", f.name, user, w.status, w.body, head)
	}
	return resource
}

// Under enforce a send that names a configuration set needs its action on
// the sender's identity and on the set, configuration-set/<name>
// (iam-enforcement-surfaces.md 10.6). AWS's service reference lists
// configuration-set as a resource of ses:SendEmail, ses:SendTemplatedEmail
// and ses:SendRawEmail, and the developer guide's application policy
// grants ses:SendEmail on identity/* and on
// configuration-set/default-example_com (aws-doc); that a set the request
// names is the one evaluated follows from them (inferred, switch
// ses.authorize.configuration-set). For every form that names a set, by
// member or by the raw X-SES-CONFIGURATION-SET header:
//
//   - A policy on the identity alone is refused, and so is one on
//     everything with an explicit Deny on the set. The denial is SES's
//     send text (SES-28) naming the set; that text for a set is
//     unrecorded (SES-34).
//   - The guide's policy shape, the identity and the set, sends.
//   - The identity-only policy still sends when no set is named.
//   - A caller allowed nothing is refused on the identity: it is asked
//     first, and SES-28 recorded that text for such a caller naming no
//     set. The order is unrecorded (SES-34).
//   - A set that does not exist is asked about all the same, before the
//     handler looks for it, as every SES resource is (step 8): the
//     identity-only policy is refused on it, and a policy on every set
//     gets the set's not-found answer (ses.md 8). Unrecorded for a caller
//     without the grant (SES-34).
func TestSESSendsUnderEnforceNeedTheConfigurationSet(t *testing.T) {
	_, endpoint := sesSetServer(t, server.IAMEnforceEnforce)
	sesSenderID := sesIdentity + sesSender
	users := map[string]signer{
		"identity-only": sesUser(t, endpoint, "identity-only", sesSendsOn("Allow", sesIdentity+"*")),
		"deny-set":      sesUser(t, endpoint, "deny-set", sesSendsOn("Allow", "*"), sesSendsOn("Deny", sesSetARN)),
		"guide":         sesUser(t, endpoint, "guide", sesSendsOn("Allow", sesIdentity+"*", sesSetARN)),
		"every-set":     sesUser(t, endpoint, "every-set", sesSendsOn("Allow", sesIdentity+"*", sesSetARNs+"*")),
		"nothing":       sesUser(t, endpoint, "nothing", `{"Effect":"Allow","Action":"ses:ListIdentities","Resource":"*"}`),
	}
	for _, f := range sesSetForms() {
		t.Run(f.name, func(t *testing.T) {
			for _, c := range []struct {
				user, set string
				// refusedOn is the resource the denial names; "" for a send
				// that is not denied.
				refusedOn string
			}{
				{"identity-only", sesSet, sesSetARN},
				{"deny-set", sesSet, sesSetARN},
				{"guide", sesSet, ""},
				{"identity-only", "", ""},
				{"nothing", sesSet, sesSenderID},
				{"identity-only", "missing", sesSetARNs + "missing"},
			} {
				w := f.send(t, users[c.user], endpoint, c.set)
				if got := sesRefusedOn(t, f, c.user, w); got != c.refusedOn {
					t.Errorf("%s as %s naming set %q was refused on %q, want %q (\"\" is a 200); answer %d %s", f.name, c.user, c.set, got, c.refusedOn, w.status, w.body)
				}
			}
			w := f.send(t, users["every-set"], endpoint, "missing")
			if w.status == http.StatusOK || w.status == http.StatusForbidden || !strings.Contains(w.body, "Configuration set &lt;missing&gt; does not exist.") &&
				!strings.Contains(w.body, "Configuration set <missing> does not exist.") {
				t.Errorf("%s as every-set naming a missing set = %d %s, want the set's not-found answer", f.name, w.status, w.body)
			}
		})
	}
}

// GET /iam/policy after sends that name a configuration set grants each
// send action on the sender's identity and on the set, the two resources
// the sends were asked about (iam-enforcement-surfaces.md 10.6, 12.6), so
// the rendered policy is the shape AWS's guide gives an application. A
// send that names no set adds nothing.
func TestSESIAMPolicyNamesTheConfigurationSet(t *testing.T) {
	c, endpoint := sesSetServer(t, server.IAMEnforceAdvise)
	u := accessKey(t, endpoint, "u")
	for _, f := range sesSetForms() {
		for _, set := range []string{sesSet, ""} {
			if w := f.send(t, u, endpoint, set); w.status != http.StatusOK {
				t.Fatalf("%s naming set %q under advise = %d %s", f.name, set, w.status, w.body)
			}
		}
	}
	sends := []string{"ses:SendEmail", "ses:SendRawEmail", "ses:SendTemplatedEmail"}
	want := map[string][]string{sesIdentity + sesSender: sends, sesSetARN: sends}
	if got := granted(t, c, userU); !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("generated policy = %v\nwant %v", got, want)
	}
}

// A send whose ConfigurationSetName or X-SES-CONFIGURATION-SET header is
// empty names no configuration set (iam-enforcement-surfaces.md 10.6): it
// is asked about on its sender's identity alone, never on the nameless
// ARN configuration-set/. So under enforce a user holding the guide's
// policy gets the answer a set that does not exist gets (ses.md 8), as it
// did before sends were authorized on sets, and GET /iam/policy grants
// nothing on that ARN. What AWS answers to an empty name is unrecorded
// (SES-34).
func TestSESSendNamingAnEmptyConfigurationSetIsAskedOnTheIdentityAlone(t *testing.T) {
	c, endpoint := sesSetServer(t, server.IAMEnforceEnforce)
	u := sesUser(t, endpoint, "u", sesSendsOn("Allow", sesIdentity+"*", sesSetARN))
	emptyHeader := base64.StdEncoding.EncodeToString([]byte(
		"From: " + sesSender + "\r\nTo: " + sesSimulatorTo + "\r\nSubject: s\r\nX-SES-CONFIGURATION-SET: \r\n\r\nb\r\n"))
	for _, send := range []struct {
		name string
		do   func() wire
	}{
		{"v1 SendEmail, the member", func() wire {
			return queryCall(t, u, endpoint, "ses", sesV1Values(sesShape{}, url.Values{
				"Action": {"SendEmail"}, "Message.Subject.Data": {"s"}, "Message.Body.Text.Data": {"b"}, "ConfigurationSetName": {""},
			}))
		}},
		{"v1 SendRawEmail, the header", func() wire {
			return queryCall(t, u, endpoint, "ses", url.Values{"Action": {"SendRawEmail"}, "Version": {sesV1Version}, "RawMessage.Data": {emptyHeader}})
		}},
		{"v2 Simple, the member", func() wire {
			return sesV2Send(t, u, endpoint, `{"ConfigurationSetName":"",`+strings.TrimPrefix(sesV2SimpleBody, "{"))
		}},
		{"v2 Raw, the header", func() wire {
			return sesV2Send(t, u, endpoint, `{"Content":{"Raw":{"Data":"`+emptyHeader+`"}}}`)
		}},
	} {
		w := send.do()
		if w.status == http.StatusOK || w.status == http.StatusForbidden ||
			!strings.Contains(w.body, "Configuration set &lt;&gt; does not exist.") && !strings.Contains(w.body, "Configuration set <> does not exist.") {
			t.Errorf("%s naming an empty set = %d %s, want the set's not-found answer and no denial", send.name, w.status, w.body)
		}
	}
	want := map[string][]string{sesIdentity + sesSender: {"ses:SendEmail", "ses:SendRawEmail"}}
	if got := granted(t, c, userU); !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("generated policy = %v\nwant %v: nothing on %s", got, want, sesSetARNs)
	}
}

// Under enforce a send that names no set goes through its identity's
// default configuration set whatever the caller's policy says about that
// set, here an explicit Deny, since the default set is not asked about
// (switch ses.authorize.configuration-set; AWS's guide says SES checks it,
// iam-enforcement-surfaces.md 10.6). The send journals a check-not-run
// advisory naming the set, so the journal does not show it as authorized
// on a resource it lists, and GET /iam/policy grants the send on the
// identity alone. A send from an identity with no default journals none.
func TestSESSendThroughADefaultSetUnderEnforceJournalsCheckNotRun(t *testing.T) {
	c, endpoint := sesSetServer(t, server.IAMEnforceEnforce)
	u := sesUser(t, endpoint, "u", sesSendsOn("Allow", "*"), sesSendsOn("Deny", sesSetARN))
	unchecked := func() int {
		t.Helper()
		page, err := c.JournalEvents(t.Context(), admin.JournalQuery{Kind: "advisory", Resource: sesSetARN})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for i := range page.Events {
			var d struct{ Advisory, Text string }
			if json.Unmarshal(page.Events[i].Detail, &d) == nil && d.Advisory == "check-not-run" && strings.Contains(d.Text, "default configuration set") {
				n++
			}
		}
		return n
	}
	if w := sesV2Send(t, u, endpoint, sesV2SimpleBody); w.status != http.StatusOK {
		t.Fatalf("SendEmail naming no set, the identity having no default = %d %s", w.status, w.body)
	}
	if got := unchecked(); got != 0 {
		t.Fatalf("%d check-not-run advisories before the identity has a default set, want none", got)
	}

	const body = `{"ConfigurationSetName":"` + sesSet + `"}`
	put := newRequest(t, http.MethodPut, endpoint+"/v2/email/identities/"+url.PathEscape(sesSender)+"/configuration-set", body)
	put.Header.Set("Content-Type", "application/json")
	if w := signedCall(t, dummy, "ses", put, body); w.status != http.StatusOK {
		t.Fatalf("PutEmailIdentityConfigurationSetAttributes = %d %s", w.status, w.body)
	}
	if w := sesV2Send(t, u, endpoint, sesV2SimpleBody); w.status != http.StatusOK {
		t.Fatalf("SendEmail through the default set, as a user denied the send on it = %d %s, want 200: the default set is not asked about", w.status, w.body)
	}
	if got := unchecked(); got != 1 {
		t.Errorf("%d check-not-run advisories naming %s after one send through it as the default, want 1", got, sesSetARN)
	}
	want := map[string][]string{sesIdentity + sesSender: {"ses:SendEmail"}}
	if got := granted(t, c, userU); !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("generated policy = %v\nwant %v: the default set is not in it", got, want)
	}
}
