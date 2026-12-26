package s3_test

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/service/s3"
)

// The form of a lifecycle rule ID understudy generates: the base64 of a
// version 4 UUID's text, 48 characters. It is inferred (s3.md 4.2.8, switch
// s3.lifecycle.generated-rule-id): no recording reads back a lifecycle rule
// put without an ID, and S3 gave this form to the Id of a notification
// configuration sent without one
// (testdata/parity/s3/IAM-ENF/21-config.json).
var (
	generatedRuleID = regexp.MustCompile(`^[A-Za-z0-9+/]{48}$`)
	uuidV4Text      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// wantGeneratedRuleID fails the test unless id has the generated form.
func wantGeneratedRuleID(t *testing.T, id *string) {
	t.Helper()
	if id == nil || !generatedRuleID.MatchString(*id) {
		t.Errorf("rule ID = %v, want 48 base64 characters", deref(id))
		return
	}
	text, err := base64.StdEncoding.DecodeString(*id)
	if err != nil || !uuidV4Text.Match(text) {
		t.Errorf("rule ID %q decodes to %q (%v), want the text of a version 4 UUID", *id, text, err)
	}
}

// expireAfter is a rule without an ID that expires objects after days.
func expireAfter(days int32) s3api.LifecycleRule {
	return s3api.LifecycleRule{Status: s3api.ExpirationStatusEnabled, Expiration: &s3api.LifecycleExpiration{Days: new(days)}}
}

// putRules puts rules as b's lifecycle configuration.
func putRules(h *harness, b string, rules ...s3api.LifecycleRule) *awserr.Error {
	return errOnly(invoke(h, s3api.OpPutBucketLifecycleConfiguration, &s3api.PutBucketLifecycleConfigurationInput{
		Bucket: b, LifecycleConfiguration: &s3api.BucketLifecycleConfiguration{Rules: rules},
	}))
}

// readRules reads b's lifecycle rules.
func readRules(h *harness, b string) []s3api.LifecycleRule {
	h.Helper()
	return ok(h, who{}, s3api.OpGetBucketLifecycleConfiguration, &s3api.GetBucketLifecycleConfigurationInput{Bucket: b}).Rules
}

// A lifecycle rule's ID is optional (API_LifecycleRule: "ID ... Required:
// No"; the model's LifecycleRule$ID is not required), and S3 generates the
// ID of a rule sent without one (AWS SDK for Java v1, Rule.setId: "If you
// do not assign an ID, one will be generated"). The rule is stored and read
// back with a generated ID and every other member as sent, with a Filter
// and with the legacy Prefix alike, and a rule sent with an ID keeps it
// (s3.md 4.2.8). No recording shows this: the acceptance is aws-doc and
// the ID's form inferred.
func TestLifecycleRuleWithoutID(t *testing.T) {
	run(t, s3.Options{}, func(h *harness) {
		h.createBucket("rules")
		filtered, legacy, named := expireAfter(31), expireAfter(120), expireAfter(7)
		filtered.Filter = &s3api.LifecycleRuleFilter{Prefix: new("test1/")}
		legacy.Prefix = new("test2/")
		named.Filter, named.ID = &s3api.LifecycleRuleFilter{}, new("kept")
		if err := putRules(h, "rules", filtered, legacy, named); err != nil {
			h.Fatalf("PutBucketLifecycleConfiguration with two rules without an ID = %s (%s), want success: ID is optional (API_LifecycleRule)", err.ID.QueryCode, err.Message)
		}
		got := readRules(h, "rules")
		if len(got) != 3 {
			h.Fatalf("GetBucketLifecycleConfiguration returned %d rules, want the 3 put", len(got))
		}
		wantGeneratedRuleID(h.T, got[0].ID)
		wantGeneratedRuleID(h.T, got[1].ID)
		if got[0].ID != nil && got[1].ID != nil && *got[0].ID == *got[1].ID {
			h.Errorf("both rules got the ID %q, want an ID of its own for each", *got[0].ID)
		}
		want := []s3api.LifecycleRule{filtered, legacy, named}
		want[0].ID, want[1].ID = got[0].ID, got[1].ID
		if !reflect.DeepEqual(got, want) {
			h.Errorf("GetBucketLifecycleConfiguration = %+v\nwant the rules as put, two with a generated ID and the third with its own: %+v", got, want)
		}
		if again := readRules(h, "rules"); !reflect.DeepEqual(again, got) {
			h.Errorf("a second GetBucketLifecycleConfiguration = %+v, want the stored IDs again: %+v", again, got)
		}
	})
}

// What stays refused next to the optional ID. A rule with neither Filter
// nor Prefix is MalformedXML with an ID (LocalStack
// test_put_bucket_lifecycle_conf_exc, step missing-filter) and so without
// one (step missing-id, which lacks both). An empty <ID></ID> is refused as
// it was before the absent ID was accepted: what AWS answers to it is
// unrecorded, so this is inferred (s3.md 4.2.8, switch
// s3.lifecycle.rule-without-id). Rules sharing an ID stay refused, and a
// rule without an ID never collides with one.
func TestLifecycleRuleIDRefusals(t *testing.T) {
	run(t, s3.Options{}, func(h *harness) {
		h.createBucket("rules")
		filter := &s3api.LifecycleRuleFilter{}
		empty, bare, same := expireAfter(1), expireAfter(1), expireAfter(1)
		empty.Filter, empty.ID = filter, new("")
		same.Filter, same.ID = filter, new("same")
		for name, tc := range map[string]struct {
			rules []s3api.LifecycleRule
			code  string
		}{
			"empty ID":                          {[]s3api.LifecycleRule{empty}, "MalformedXML"},
			"neither ID nor Filter nor Prefix":  {[]s3api.LifecycleRule{bare}, "MalformedXML"},
			"two rules sharing an ID":           {[]s3api.LifecycleRule{same, same}, "InvalidArgument"},
			"an empty ID beside a rule with ID": {[]s3api.LifecycleRule{same, empty}, "MalformedXML"},
		} {
			err := putRules(h, "rules", tc.rules...)
			if err == nil || err.ID.QueryCode != tc.code || err.ID.Status != http.StatusBadRequest {
				h.Errorf("%s: PutBucketLifecycleConfiguration = %v, want 400 %s", name, err, tc.code)
			}
		}
		without := expireAfter(1)
		without.Filter = filter
		if err := putRules(h, "rules", without, without, same); err != nil {
			h.Errorf("two identical rules without an ID beside a named one = %s (%s), want success: each gets its own ID", err.ID.QueryCode, err.Message)
		}
	})
}

// seededRuleIDs runs puts against an S3 service whose id source is seeded
// with seed, and returns the rule IDs of the bucket "seeded" afterwards.
func seededRuleIDs(t *testing.T, seed uint64, puts func(h *harness)) []string {
	t.Helper()
	var ids []string
	kerneltest.Run(t, func(k *kerneltest.K) {
		d := k.Deps(s3api.Service())
		d.Log = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
		h := &harness{K: k, svc: s3.New(d, s3.Options{})}
		h.createBucket("seeded")
		puts(h)
		for _, r := range readRules(h, "seeded") {
			ids = append(ids, smithy.Deref(r.ID))
		}
	}, kerneltest.Services(s3api.Service()), kerneltest.Seed(seed))
	return ids
}

// Generated rule IDs come from the seeded id source (ADR 0018): the same
// seed and the same calls give the same IDs, another seed gives others, and
// a put that is refused draws none, so it does not shift the IDs of the
// puts after it. A generated ID never repeats one the request carries: a
// client that sends back an ID a run of the same seed minted, beside a rule
// without one, gets the next ID of the stream for that rule.
func TestGeneratedLifecycleRuleIDsAreSeeded(t *testing.T) {
	rule := expireAfter(1)
	rule.Filter = &s3api.LifecycleRuleFilter{}
	twoWithout := func(h *harness) {
		if err := putRules(h, "seeded", rule, rule); err != nil {
			h.Fatalf("PutBucketLifecycleConfiguration without IDs = %s (%s), want success", err.ID.QueryCode, err.Message)
		}
	}
	first := seededRuleIDs(t, 7, twoWithout)
	if len(first) != 2 {
		t.Fatalf("seed 7 gave the IDs %v, want two", first)
	}
	if again := seededRuleIDs(t, 7, twoWithout); !slices.Equal(again, first) {
		t.Errorf("seed 7 gave %v, then %v: want the same IDs from the same seed", first, again)
	}
	if other := seededRuleIDs(t, 8, twoWithout); slices.Equal(other, first) {
		t.Errorf("seeds 7 and 8 both gave %v, want different IDs", first)
	}
	after := seededRuleIDs(t, 7, func(h *harness) {
		zero := expireAfter(0)
		zero.Filter = rule.Filter
		if err := putRules(h, "seeded", rule, zero); err == nil || err.ID.QueryCode != "InvalidArgument" {
			h.Fatalf("a rule expiring after 0 days = %v, want InvalidArgument", err)
		}
		if err := putRules(h, "missing", rule); err == nil || err.ID.QueryCode != "NoSuchBucket" {
			h.Fatalf("a put to a missing bucket = %v, want NoSuchBucket", err)
		}
		twoWithout(h)
	})
	if !slices.Equal(after, first) {
		t.Errorf("seed 7 gave %v after two refused puts, want %v: a refused put draws no ID", after, first)
	}
	taken := seededRuleIDs(t, 7, func(h *harness) {
		sentBack := rule
		sentBack.ID = &first[0]
		if err := putRules(h, "seeded", sentBack, rule); err != nil {
			h.Fatalf("a rule with a minted ID beside one without = %s (%s), want success", err.ID.QueryCode, err.Message)
		}
	})
	if !slices.Equal(taken, first) {
		t.Errorf("the rules read %v, want %v: the rule without an ID gets the stream's next ID, not the one its neighbour carries", taken, first)
	}
}

// The same over HTTP, with the bodies clients send: a rule with a Filter
// and no <ID> element, two legacy Prefix rules without one (ceph/s3-tests
// test_lifecycle_get_no_id), and the two bodies that stay MalformedXML, an
// empty <ID></ID> (inferred) and a rule with an ID and neither Filter nor
// Prefix (LocalStack test_put_bucket_lifecycle_conf_exc, missing-filter).
func TestLifecycleRuleWithoutIDOverHTTP(t *testing.T) {
	const (
		open       = `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`
		shut       = `</LifecycleConfiguration>`
		expiration = `<Status>Enabled</Status><Expiration><Days>31</Days></Expiration>`
	)
	id := regexp.MustCompile(`<ID>([^<]*)</ID>`)
	kerneltest.Run(t, func(k *kerneltest.K) {
		t := k.T
		send := edgeExchangeAs(k)
		account := aws.DefaultAccount().String()
		if code, _, body := send(account, http.MethodPut, s3Host, "/idless", ""); code != http.StatusOK {
			t.Fatalf("CreateBucket = %d %s, want 200", code, body)
		}
		for _, tc := range []struct {
			name, rules string
			ids         int
		}{
			{"a Filter and no ID", `<Rule><Filter><Prefix>test1/</Prefix></Filter>` + expiration + `</Rule>`, 1},
			{"two legacy Prefix rules and no ID", `<Rule><Prefix>test1/</Prefix>` + expiration + `</Rule><Rule><Prefix>test2/</Prefix>` + expiration + `</Rule>`, 2},
		} {
			if code, _, body := send(account, http.MethodPut, s3Host, "/idless?lifecycle", open+tc.rules+shut); code != http.StatusOK {
				t.Errorf("%s: PutBucketLifecycleConfiguration = %d %s, want 200: ID is optional (API_LifecycleRule)", tc.name, code, body)
				continue
			}
			code, _, body := send(account, http.MethodGet, s3Host, "/idless?lifecycle", "")
			found := id.FindAllStringSubmatch(body, -1)
			if code != http.StatusOK || len(found) != tc.ids {
				t.Errorf("%s: GetBucketLifecycleConfiguration = %d %s, want 200 with %d rule IDs", tc.name, code, body, tc.ids)
				continue
			}
			seen := map[string]bool{}
			for _, m := range found {
				wantGeneratedRuleID(t, &m[1])
				seen[m[1]] = true
			}
			if len(seen) != tc.ids {
				t.Errorf("%s: GetBucketLifecycleConfiguration = %s, want %d different IDs", tc.name, body, tc.ids)
			}
		}
		for _, tc := range []struct{ name, rules string }{
			{"an empty ID", `<Rule><ID></ID><Filter><Prefix>test1/</Prefix></Filter>` + expiration + `</Rule>`},
			{"an ID and neither Filter nor Prefix", `<Rule><ID>r1</ID>` + expiration + `</Rule>`},
		} {
			if code, _, body := send(account, http.MethodPut, s3Host, "/idless?lifecycle", open+tc.rules+shut); code != http.StatusBadRequest || !bytes.Contains([]byte(body), []byte("<Code>MalformedXML</Code>")) {
				t.Errorf("%s: PutBucketLifecycleConfiguration = %d %s, want 400 MalformedXML", tc.name, code, body)
			}
		}
	}, kerneltest.Services(s3api.Service()))
}
