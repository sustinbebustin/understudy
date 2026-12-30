package dynamodb_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/kmsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/identity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
	"github.com/sustinbebustin/understudy/internal/ref"
)

// decode parses a JSON answer the test reads; an empty body, the answer of
// an operation without output, is an empty object.
func decode(h *harness, r response) map[string]any {
	h.Helper()
	out := map[string]any{}
	if r.Body == "" {
		return out
	}
	if err := json.Unmarshal([]byte(r.Body), &out); err != nil {
		h.Fatalf("answer %d %q: %v", r.Status, r.Body, err)
	}
	return out
}

// path reads a nested member of a decoded answer.
func path(v any, keys ...string) any {
	for _, k := range keys {
		m, isMap := v.(map[string]any)
		if !isMap {
			return nil
		}
		v = m[k]
	}
	return v
}

// mustCall sends op and fails the test unless it answers 200.
func (h *harness) mustCall(op, body string) map[string]any {
	h.Helper()
	got := h.call(op, body)
	if got.Status != http.StatusOK {
		h.Fatalf("%s %s = %d %s", op, body, got.Status, got.Body)
	}
	return decode(h, got)
}

// localSaw counts the requests of op Local received.
func (h *harness) localSaw(op string) int {
	n := 0
	for _, f := range h.local.requests() {
		if f.Op == op {
			n++
		}
	}
	return n
}

// equalJSON compares decoded JSON values; numbers decode as float64.
func equalJSON(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// terraformProbe is one aws_dynamodb_table configuration the PROBE of
// tf-storage.md 3.1 created. The PROBE's index name g1 ran against moto,
// which skips the model's minimum length of 3, so the replay names it
// gsi1, as AWS would require.
type terraformProbe struct {
	name, table, create string
	// tags are what ListTagsOfResource answers after the create.
	tags []any
	// want are the members every description of the table carries, given
	// the AWS managed key's ARN; a nil value is a member left out.
	want func(managed string) map[string]any
	// index is the one global secondary index each description lists, in
	// the members given; nil for a table without one.
	index map[string]any
}

// created2000 is the instant a probe table is created: the bubble's clock
// starts frozen at 2000-01-01T00:00:00Z.
const created2000 = 946684800.0

// unchangedUnits is a ProvisionedThroughput description of units reads and
// writes that never changed on the emulator clock: AWS leaves out
// LastIncreaseDateTime and LastDecreaseDateTime, which Local writes as 0.
func unchangedUnits(units float64) map[string]any {
	return map[string]any{"NumberOfDecreasesToday": 0.0, "ReadCapacityUnits": units, "WriteCapacityUnits": units}
}

// warmDefault is the WarmThroughput description of a table or index nobody
// configured, in status.
func warmDefault(status string) map[string]any {
	return map[string]any{"ReadUnitsPerSecond": 12000.0, "WriteUnitsPerSecond": 4000.0, "Status": status}
}

var terraformProbes = []terraformProbe{
	{
		name: "on demand", table: "probe-locks",
		create: `{"AttributeDefinitions":[{"AttributeName":"LockID","AttributeType":"S"}],"BillingMode":"PAY_PER_REQUEST",` +
			`"KeySchema":[{"AttributeName":"LockID","KeyType":"HASH"}],"SSESpecification":{"Enabled":true},"TableClass":"STANDARD_INFREQUENT_ACCESS",` +
			`"TableName":"probe-locks","Tags":[{"Key":"Name","Value":"probe"},{"Key":"env","Value":"dev"}]}`,
		tags: []any{map[string]any{"Key": "Name", "Value": "probe"}, map[string]any{"Key": "env", "Value": "dev"}},
		want: func(managed string) map[string]any {
			return map[string]any{
				"TableClassSummary":  map[string]any{"TableClass": "STANDARD_INFREQUENT_ACCESS"},
				"SSEDescription":     map[string]any{"Status": "ENABLED", "SSEType": "KMS", "KMSMasterKeyArn": managed},
				"BillingModeSummary": map[string]any{"BillingMode": "PAY_PER_REQUEST", "LastUpdateToPayPerRequestDateTime": created2000},
			}
		},
	},
	{
		name: "provisioned with a global secondary index", table: "probe-indexed",
		create: `{"AttributeDefinitions":[{"AttributeName":"LockID","AttributeType":"S"},{"AttributeName":"Owner","AttributeType":"S"}],"BillingMode":"PROVISIONED",` +
			`"GlobalSecondaryIndexes":[{"IndexName":"gsi1","KeySchema":[{"AttributeName":"Owner","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"},` +
			`"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}],"KeySchema":[{"AttributeName":"LockID","KeyType":"HASH"}],` +
			`"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1},"TableName":"probe-indexed"}`,
		tags: []any{},
		want: func(string) map[string]any {
			return map[string]any{"TableClassSummary": nil, "SSEDescription": nil, "ProvisionedThroughput": unchangedUnits(1)}
		},
		index: map[string]any{
			"IndexName": "gsi1", "IndexStatus": "ACTIVE", "IndexArn": "arn:aws:dynamodb:us-east-1:111111111111:table/probe-indexed/index/gsi1",
			"KeySchema":             []any{map[string]any{"AttributeName": "Owner", "KeyType": "HASH"}},
			"Projection":            map[string]any{"ProjectionType": "ALL"},
			"ProvisionedThroughput": unchangedUnits(1),
			"WarmThroughput":        warmDefault("ACTIVE"),
		},
	},
}

// TestTerraformTableLifecycleReadsWithoutDiff replays the calls
// aws_dynamodb_table makes (tf-storage.md 3) against a fake Local, for
// each PROBE table: the CreateTable answer says CREATING for the table and
// its indexes and the UpdateTable answer UPDATING, as AWS's do, every
// member the provider reads is present, two reads in a row agree, tags, TTL
// and point-in-time recovery round-trip, an update of only the table class
// is answered without Local's "Nothing to update", and the delete reports
// DELETING then not found in the words the provider matches.
func TestTerraformTableLifecycleReadsWithoutDiff(t *testing.T) {
	for _, p := range terraformProbes {
		t.Run(p.name, func(t *testing.T) { runStore(t, func(h *harness, _ *tableStore) { replayTerraform(h, p) }, withKMS) })
	}
}

func replayTerraform(h *harness, p terraformProbe) {
	h.Helper()
	created := h.mustCall("CreateTable", p.create)
	arn := "arn:aws:dynamodb:us-east-1:111111111111:table/" + p.table
	named := `{"TableName":"` + p.table + `"}`
	// The provider's clearSSEDefaultKey compares KMSMasterKeyArn with
	// DescribeKey of alias/aws/dynamodb: the AWS managed key's ARN.
	managed := h.managedKeyARN()
	if !strings.HasPrefix(managed, "arn:aws:kms:us-east-1:111111111111:key/") {
		h.Errorf("alias/aws/dynamodb names %s, want a key ARN in the caller's account", managed)
	}
	active := map[string]any{
		"TableArn":         arn,
		"TableStatus":      "ACTIVE",
		"WarmThroughput":   warmDefault("ACTIVE"),
		"CreationDateTime": created2000,
	}
	maps.Copy(active, p.want(managed))
	// AWS's CreateTable answer has no WarmThroughput and no switch to
	// PAY_PER_REQUEST (testdata/parity/dynamodb/R04/01-create-table.json).
	creating := maps.Clone(active)
	creating["TableStatus"], creating["WarmThroughput"] = "CREATING", nil
	if billing, ok := creating["BillingModeSummary"].(map[string]any); ok {
		creating["BillingModeSummary"] = map[string]any{"BillingMode": billing["BillingMode"]}
	}
	want := creating
	// A table CREATING has its indexes CREATING too.
	wantIndex := maps.Clone(p.index)
	if wantIndex != nil {
		wantIndex["IndexStatus"], wantIndex["WarmThroughput"] = "CREATING", warmDefault("CREATING")
	}
	check := func(what string, desc any) {
		h.Helper()
		for k, v := range want {
			if got := path(desc, k); !equalJSON(got, v) {
				h.Errorf("%s: %s = %v, want %v", what, k, got, v)
			}
		}
		if id, isString := path(desc, "TableId").(string); !isString || len(id) != 36 {
			h.Errorf("%s: TableId = %v, want a UUID", what, path(desc, "TableId"))
		}
		indexes, listed := path(desc, "GlobalSecondaryIndexes").([]any)
		switch {
		case p.index == nil && listed:
			h.Errorf("%s: GlobalSecondaryIndexes = %v, want none", what, indexes)
		case p.index != nil && (!listed || len(indexes) != 1):
			h.Errorf("%s: GlobalSecondaryIndexes = %v, want one", what, indexes)
		case p.index != nil:
			for k, v := range wantIndex {
				if got := path(indexes[0], k); !equalJSON(got, v) {
					h.Errorf("%s: GlobalSecondaryIndexes[0].%s = %v, want %v", what, k, got, v)
				}
			}
		}
	}
	check("CreateTable", path(created, "TableDescription"))
	tableID := path(created, "TableDescription", "TableId")
	want, wantIndex = active, p.index

	// waitTableActive and waitTableWarmThroughputActive.
	for range 3 {
		check("DescribeTable", path(h.mustCall("DescribeTable", named), "Table"))
	}
	if ttl := h.mustCall("UpdateTimeToLive", `{"TableName":"`+p.table+`","TimeToLiveSpecification":{"AttributeName":"ExpiresAt","Enabled":true}}`); !equalJSON(
		path(ttl, "TimeToLiveSpecification"), map[string]any{"AttributeName": "ExpiresAt", "Enabled": true}) {
		h.Errorf("UpdateTimeToLive = %v", ttl)
	}
	pitr := h.mustCall("UpdateContinuousBackups", `{"PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true},"TableName":"`+p.table+`"}`)
	if s := path(pitr, "ContinuousBackupsDescription", "PointInTimeRecoveryDescription", "PointInTimeRecoveryStatus"); s != "ENABLED" {
		h.Errorf("UpdateContinuousBackups status = %v", s)
	}

	reads := []struct{ op, body string }{
		{"DescribeTable", named},
		{"DescribeContinuousBackups", named},
		{"DescribeTimeToLive", named},
		{"ListTagsOfResource", `{"ResourceArn":"` + arn + `"}`},
	}
	read := func() []string {
		bodies := make([]string, 0, len(reads))
		for _, c := range reads {
			got := h.call(c.op, c.body)
			if got.Status != http.StatusOK {
				h.Fatalf("%s = %d %s", c.op, got.Status, got.Body)
			}
			if got.Header.Get("X-Amz-Crc32") != crc(got.Body) {
				h.Errorf("%s: x-amz-crc32 %s does not match the body", c.op, got.Header.Get("X-Amz-Crc32"))
			}
			bodies = append(bodies, got.Body)
		}
		return bodies
	}
	first := read()
	if second := read(); !slices.Equal(first, second) {
		h.Errorf("two reads differ:\n%v\n%v", first, second)
	}
	answer := func(i int) map[string]any { return decode(h, response{Status: http.StatusOK, Body: first[i]}) }
	check("read DescribeTable", path(answer(0), "Table"))
	if got := path(answer(1), "ContinuousBackupsDescription"); !equalJSON(got, map[string]any{
		"ContinuousBackupsStatus": "ENABLED",
		"PointInTimeRecoveryDescription": map[string]any{
			"PointInTimeRecoveryStatus": "ENABLED", "RecoveryPeriodInDays": 35.0,
			"EarliestRestorableDateTime": created2000, "LatestRestorableDateTime": created2000,
		},
	}) {
		h.Errorf("DescribeContinuousBackups = %v", got)
	}
	if got := answer(2); !equalJSON(got, map[string]any{"TimeToLiveDescription": map[string]any{"TimeToLiveStatus": "ENABLED", "AttributeName": "ExpiresAt"}}) {
		h.Errorf("DescribeTimeToLive = %v", got)
	}
	if got := path(answer(3), "Tags"); !equalJSON(got, p.tags) {
		h.Errorf("ListTagsOfResource = %v", got)
	}

	// Update: tags through the shim, then the table class alone.
	h.mustCall("UntagResource", `{"ResourceArn":"`+arn+`","TagKeys":["env"]}`)
	h.mustCall("TagResource", `{"ResourceArn":"`+arn+`","Tags":[{"Key":"team","Value":"core"},{"Key":"Name","Value":"locks"}]}`)
	if got := path(h.mustCall("ListTagsOfResource", `{"ResourceArn":"`+arn+`"}`), "Tags"); !equalJSON(got,
		[]any{map[string]any{"Key": "Name", "Value": "locks"}, map[string]any{"Key": "team", "Value": "core"}}) {
		h.Errorf("tags after the update = %v", got)
	}
	updated := h.mustCall("UpdateTable", `{"TableName":"`+p.table+`","TableClass":"STANDARD"}`)
	if got := path(updated, "TableDescription", "TableClassSummary"); !equalJSON(got, map[string]any{"TableClass": "STANDARD", "LastUpdateDateTime": created2000}) {
		h.Errorf("UpdateTable TableClassSummary = %v", got)
	}
	if got := path(updated, "TableDescription", "TableId"); got != tableID {
		h.Errorf("UpdateTable TableId = %v, want %v", got, tableID)
	}
	if got := path(updated, "TableDescription", "TableStatus"); got != "UPDATING" {
		h.Errorf("UpdateTable TableStatus = %v, want UPDATING", got)
	}
	if got := path(updated, "TableDescription", "WarmThroughput", "Status"); got != "UPDATING" {
		h.Errorf("UpdateTable WarmThroughput.Status = %v, want UPDATING, the table's status", got)
	}
	if n := h.localSaw("UpdateTable"); n != 0 {
		h.Errorf("Local received %d UpdateTable requests; an update of only the table class is the shim's", n)
	}

	deleted := h.mustCall("DeleteTable", named)
	if s := path(deleted, "TableDescription", "TableStatus"); s != "DELETING" {
		h.Errorf("DeleteTable TableStatus = %v, want DELETING", s)
	}
	for _, c := range []struct{ op, body, typ, message string }{
		{"DescribeTable", named, "ResourceNotFoundException", "Requested resource not found: Table: " + p.table + " not found"},
		{"DescribeContinuousBackups", named, "TableNotFoundException", "Table not found: " + p.table},
		{"DescribeTimeToLive", named, "ResourceNotFoundException", "Requested resource not found: Table: " + p.table + " not found"},
		// testdata/parity/dynamodb/R04/07-list-tags-missing-table.json
		{"ListTagsOfResource", `{"ResourceArn":"` + arn + `"}`, "ResourceNotFoundException", "Requested resource not found: ResourceArn: " + arn + " not found"},
	} {
		got := h.call(c.op, c.body)
		if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Type != "com.amazonaws.dynamodb.v20120810#"+c.typ || e.Message != c.message {
			h.Errorf("%s after the delete = %d %s, want %s %q", c.op, got.Status, got.Body, c.typ, c.message)
		}
	}
	for _, op := range []string{"UpdateTimeToLive", "DescribeTimeToLive", "TagResource", "UntagResource", "ListTagsOfResource", "UpdateContinuousBackups", "DescribeContinuousBackups"} {
		if n := h.localSaw(op); n != 0 {
			h.Errorf("Local received %d %s requests; the shims answer it", n, op)
		}
	}
}

// managedKeyARN asks KMS, as the default caller, for the ARN of the key
// alias/aws/dynamodb names.
func (h *harness) managedKeyARN() string {
	h.Helper()
	account, err := aws.ParseAccountID(defaultCaller().Account)
	if err != nil {
		h.Fatal(err)
	}
	region, err := aws.KnownRegions().Parse(defaultCaller().Region)
	if err != nil {
		h.Fatal(err)
	}
	op := kmsapi.OpDescribeKey.Descriptor()
	c := h.Kernel.NewCall(kernel.ExternalCall{
		RequestID: h.Kernel.IDs().RequestID(), Operation: op.ID,
		Scope:     aws.Scope{Partition: aws.PartitionAWS(), Account: account, Region: region},
		Principal: identity.Root{Account: account},
		Origin:    ref.External{Protocol: ref.AWSJSON11, Listener: ref.ListenerMain},
		Admitted:  h.Clock.Now(), Endpoint: h.Endpoint,
	})
	out, aerr := kerneltest.Dispatch[kmsapi.DescribeKeyInput, kmsapi.DescribeKeyOutput](h.Context(), h.K, c, &kmsapi.DescribeKeyInput{KeyId: "alias/aws/dynamodb"})
	if aerr != nil || out.KeyMetadata == nil || out.KeyMetadata.Arn == nil {
		h.Fatalf("DescribeKey alias/aws/dynamodb = %+v, %v", out, aerr)
	}
	return *out.KeyMetadata.Arn
}

// TestUnknownKMSKeysAreRefused: an SSE specification naming a key KMS
// does not find is refused before Local creates or changes anything.
func TestUnknownKMSKeysAreRefused(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		got := h.call("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs",`+
			`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"SSESpecification":{"Enabled":true,"KMSMasterKeyId":"alias/missing"}}`)
		if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Type != "com.amazon.coral.validate#ValidationException" {
			h.Errorf("CreateTable with an unknown key = %d %s, want ValidationException", got.Status, got.Body)
		}
		if n := h.localSaw("CreateTable"); n != 0 {
			h.Errorf("Local received %d CreateTable requests for a refused key", n)
		}
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}]}`)
		got = h.call("UpdateTable", `{"TableName":"Jobs","SSESpecification":{"Enabled":true,"KMSMasterKeyId":"alias/missing"}}`)
		if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Type != "com.amazon.coral.validate#ValidationException" {
			h.Errorf("UpdateTable with an unknown key = %d %s, want ValidationException", got.Status, got.Body)
		}
		if n := h.localSaw("UpdateTable"); n != 0 {
			h.Errorf("Local received %d UpdateTable requests for a refused key", n)
		}
		if desc := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", "SSEDescription"); desc != nil {
			h.Errorf("SSEDescription after a refused update = %v, want none", desc)
		}
	}, withKMS)
}

// unknownKMSKeyText is AWS's refusal of an SSE key KMS does not find
// (testdata/parity/dynamodb/R04/x-create-table-unknown-kms.json), with the
// key and the request id left as groups.
var unknownKMSKeyText = regexp.MustCompile(`^KMS validation error: com\.amazonaws\.services\.kms\.model\.NotFoundException: Key '(.+)' does not exist ` +
	`\(Service: AWSKMS; Status Code: 400; Error Code: NotFoundException; Request ID: ([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}); Proxy: null\)$`)

// TestUnknownKMSKeyRefusalIsInKMSsWords: CreateTable and UpdateTable naming
// a key ARN KMS does not find are refused with the text AWS recorded, the
// ARN as given and a uuid request id; an alias is named by its ARN.
func TestUnknownKMSKeyRefusalIsInKMSsWords(t *testing.T) {
	const keyARN = "arn:aws:kms:us-east-2:123456789012:key/00000000-0000-0000-0000-000000000000"
	runStore(t, func(h *harness, _ *tableStore) {
		check := func(what, body, wantKey string) {
			h.Helper()
			got := h.call(what, body)
			e := parseError(h, got.Body)
			m := unknownKMSKeyText.FindStringSubmatch(e.Message)
			if got.Status != http.StatusBadRequest || e.Type != "com.amazon.coral.validate#ValidationException" || m == nil {
				h.Fatalf("%s = %d %s, want ValidationException in KMS's words", what, got.Status, got.Body)
			}
			if wantKey != "" && m[1] != wantKey {
				h.Errorf("%s names key %q, want %q", what, m[1], wantKey)
			}
			if wantKey == "" && !strings.HasPrefix(m[1], "arn:aws:kms:") {
				h.Errorf("%s names key %q, want its ARN", what, m[1])
			}
		}
		create := `{"AttributeDefinitions":[{"AttributeName":"k","AttributeType":"S"}],"TableName":"Jobs","KeySchema":[{"AttributeName":"k","KeyType":"HASH"}],` +
			`"SSESpecification":{"Enabled":true,"SSEType":"KMS","KMSMasterKeyId":"`
		check("CreateTable", create+keyARN+`"}}`, keyARN)
		check("CreateTable", create+`alias/missing"}}`, "")
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"k","AttributeType":"S"}],"TableName":"Jobs","KeySchema":[{"AttributeName":"k","KeyType":"HASH"}]}`)
		check("UpdateTable", `{"TableName":"Jobs","SSESpecification":{"Enabled":true,"SSEType":"KMS","KMSMasterKeyId":"`+keyARN+`"}}`, keyARN)
	}, withKMS)
}

// TestDescribeContributorInsightsIsAlwaysDisabled: an existing table
// answers the recorded body (testdata/parity/dynamodb/R04/
// 02-describe-contributor-insights.json) without Local; a missing table
// gets the not-found answer of the TTL shim.
func TestDescribeContributorInsightsIsAlwaysDisabled(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}]}`)
		got := h.call("DescribeContributorInsights", `{"TableName":"Jobs"}`)
		if want := `{"ContributorInsightsStatus":"DISABLED","TableName":"Jobs"}`; got.Status != http.StatusOK || got.Body != want {
			h.Errorf("DescribeContributorInsights = %d %s, want %s", got.Status, got.Body, want)
		}
		got = h.call("DescribeContributorInsights", `{"TableName":"Absent"}`)
		if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Type != "com.amazonaws.dynamodb.v20120810#ResourceNotFoundException" || e.Message != "Requested resource not found: Table: Absent not found" {
			h.Errorf("DescribeContributorInsights of a missing table = %d %s", got.Status, got.Body)
		}
		if n := h.localSaw("DescribeContributorInsights"); n != 0 {
			h.Errorf("Local received %d DescribeContributorInsights requests; the shim answers it", n)
		}
	})
}

// TestUpdateTableAnswerAgreesWithDescribeOnAMovingClock: the UpdateTable
// answer and the DescribeTable after it report the same table class and
// throughput instants, the update's admission, though the clock moves
// while Local works; a throughput increase and a decrease are each stamped
// on the emulator clock, never Local's wall clock.
func TestUpdateTableAnswerAgreesWithDescribeOnAMovingClock(t *testing.T) {
	runStore(t, func(h *harness, store *tableStore) {
		h.local.answer = func(op, body string) reply {
			if op == "UpdateTable" {
				if _, err := h.Clock.Advance(time.Second); err != nil {
					h.Error(err)
				}
			}
			return store.serve(op, body)
		}
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs",`+
			`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5}}`)
		// A nil increased or decreased is a member left out: the throughput
		// never went that way.
		check := func(what, body string, class float64, increased, decreased any) {
			h.Helper()
			updated := path(h.mustCall("UpdateTable", body), "TableDescription")
			described := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table")
			for _, member := range []string{"TableClassSummary", "ProvisionedThroughput"} {
				if !equalJSON(path(updated, member), path(described, member)) {
					h.Errorf("%s: UpdateTable %s = %v, DescribeTable %v", what, member, path(updated, member), path(described, member))
				}
			}
			if got := path(described, "TableClassSummary", "LastUpdateDateTime"); got != class {
				h.Errorf("%s: LastUpdateDateTime = %v, want %v", what, got, class)
			}
			if got := path(described, "ProvisionedThroughput", "LastIncreaseDateTime"); got != increased {
				h.Errorf("%s: LastIncreaseDateTime = %v, want %v", what, got, increased)
			}
			if got := path(described, "ProvisionedThroughput", "LastDecreaseDateTime"); got != decreased {
				h.Errorf("%s: LastDecreaseDateTime = %v, want %v", what, got, decreased)
			}
		}
		check("increase", `{"TableName":"Jobs","TableClass":"STANDARD_INFREQUENT_ACCESS","ProvisionedThroughput":{"ReadCapacityUnits":10,"WriteCapacityUnits":5}}`,
			946684800, 946684800.0, nil)
		if _, err := h.Clock.Advance(time.Minute); err != nil {
			h.Fatal(err)
		}
		check("decrease", `{"TableName":"Jobs","ProvisionedThroughput":{"ReadCapacityUnits":3,"WriteCapacityUnits":5}}`,
			946684800, 946684800.0, 946684861.0)
	})
}

// TestTagLimits: a table holds at most 50 tags of at most 10 KB in all,
// keys starting with aws: are AWS's, and keys and values hold only
// letters, digits, white space and + - = . _ : / (Tagging.html, tagging
// restrictions), on CreateTable as on TagResource; Local never sees a
// refused CreateTable, and a refused TagResource changes nothing.
func TestTagLimits(t *testing.T) {
	tags := func(prefix string, n int) string {
		out := make([]string, 0, n)
		for i := range n {
			out = append(out, fmt.Sprintf(`{"Key":"%s%d","Value":"v"}`, prefix, i))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	// large is n tags of 256 bytes each: a 128-byte key and value, the
	// longest key.
	large := func(n int) string {
		out := make([]string, 0, n)
		for i := range n {
			key := fmt.Sprintf("k%03d", i)
			out = append(out, fmt.Sprintf(`{"Key":%q,"Value":%q}`, key+strings.Repeat("k", 128-len(key)), strings.Repeat("v", 128)))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	const arn = "arn:aws:dynamodb:us-east-1:111111111111:table/Jobs"
	// The recorded texts: testdata/parity/dynamodb/R04/x-tag-51.json and
	// testdata/parity/dynamodb/R04/x-tag-aws-prefix.json.
	const tooMany = "Number of Tags exceed the current limit for the provided ResourceArn"
	for _, c := range []struct {
		name          string
		created, more string
		refused       bool
		// message, when set, is the refusal's recorded text.
		message string
	}{
		{name: "50 at creation", created: tags("k", 50), more: "[]"},
		{name: "51 at creation", created: tags("k", 51), refused: true},
		{name: "reserved at creation", created: `[{"Key":"AWS:owner","Value":"v"}]`, refused: true},
		{name: "51 by tagging", created: tags("k", 49), more: tags("n", 2), refused: true, message: tooMany},
		{name: "overwriting at 50", created: tags("k", 50), more: tags("k", 3)},
		{name: "reserved by tagging", created: "[]", more: `[{"Key":"aws:x","Value":"v"}]`, refused: true, message: "Tag Key cannot be prefixed with aws:, Key: aws:x"},
		{name: "every allowed character", created: `[{"Key":"Été 1 +-=._:/","Value":"日本 ok"}]`, more: `[{"Key":"k","Value":""}]`},
		{name: "a key outside the characters at creation", created: `[{"Key":"cost#center","Value":"v"}]`, refused: true},
		{name: "a value outside the characters by tagging", created: "[]", more: `[{"Key":"k","Value":"a*b"}]`, refused: true},
		{name: "10 KB at creation", created: large(40), more: "[]"},
		{name: "past 10 KB at creation", created: large(41), refused: true},
		{name: "past 10 KB by tagging", created: large(40), more: `[{"Key":"x","Value":"y"}]`, refused: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			runStore(t, func(h *harness, _ *tableStore) {
				create := h.call("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs",`+
					`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"Tags":`+c.created+`}`)
				if c.more == "" {
					if create.Status != http.StatusBadRequest || h.localSaw("CreateTable") != 0 {
						h.Errorf("CreateTable = %d %s, want ValidationException before Local", create.Status, create.Body)
					}
					return
				}
				if create.Status != http.StatusOK {
					h.Fatalf("CreateTable = %d %s", create.Status, create.Body)
				}
				before := h.mustCall("ListTagsOfResource", `{"ResourceArn":"`+arn+`"}`)
				got := h.call("TagResource", `{"ResourceArn":"`+arn+`","Tags":`+c.more+`}`)
				if refused := got.Status == http.StatusBadRequest; refused != c.refused {
					h.Errorf("TagResource = %d %s, want refused %v", got.Status, got.Body, c.refused)
				}
				if c.message != "" {
					if e := parseError(h, got.Body); e.Type != "com.amazon.coral.validate#ValidationException" || e.Message != c.message {
						h.Errorf("TagResource refusal = %s, want ValidationException %q", got.Body, c.message)
					}
				}
				if after := h.mustCall("ListTagsOfResource", `{"ResourceArn":"`+arn+`"}`); c.refused && !equalJSON(after, before) {
					h.Errorf("tags after a refused TagResource = %v, want %v", after, before)
				}
			})
		})
	}
}

// TestUnrecordedTablesAreAdopted: a table Local holds that the shim never
// saw created (one Local kept under --persist without the archive) answers
// the shim operations, and an UpdateTable of only the members the shim
// owns, as a fresh table does, as DescribeTable says it exists, and keeps
// what they set; a name Local does not hold is still not found.
func TestUnrecordedTablesAreAdopted(t *testing.T) {
	run(t, func(h *harness) {
		h.local.answer = func(op, body string) reply {
			if op == "DescribeTable" && strings.Contains(body, `"Old"`) {
				return reply{Status: http.StatusOK, Body: `{"Table":{"TableName":"Old","TableStatus":"ACTIVE","CreationDateTime":1791434323.298}}`}
			}
			return localErr("com.amazonaws.dynamodb.v20120810#ResourceNotFoundException", "Cannot do operations on a non-existent table")
		}
		const arn = "arn:aws:dynamodb:us-east-1:111111111111:table/Old"
		if got := h.mustCall("DescribeTimeToLive", `{"TableName":"Old"}`); !equalJSON(got, map[string]any{"TimeToLiveDescription": map[string]any{"TimeToLiveStatus": "DISABLED"}}) {
			h.Errorf("DescribeTimeToLive = %v", got)
		}
		if got := path(h.mustCall("ListTagsOfResource", `{"ResourceArn":"`+arn+`"}`), "Tags"); !equalJSON(got, []any{}) {
			h.Errorf("ListTagsOfResource = %v, want []", got)
		}
		if got := path(h.mustCall("DescribeContinuousBackups", `{"TableName":"Old"}`), "ContinuousBackupsDescription", "ContinuousBackupsStatus"); got != "ENABLED" {
			h.Errorf("ContinuousBackupsStatus = %v", got)
		}
		h.mustCall("TagResource", `{"ResourceArn":"`+arn+`","Tags":[{"Key":"team","Value":"core"}]}`)
		if got := path(h.mustCall("ListTagsOfResource", `{"ResourceArn":"`+arn+`"}`), "Tags"); !equalJSON(got, []any{map[string]any{"Key": "team", "Value": "core"}}) {
			h.Errorf("tags after tagging = %v", got)
		}
		desc := path(h.mustCall("DescribeTable", `{"TableName":"Old"}`), "Table")
		if id, isString := path(desc, "TableId").(string); !isString || len(id) != 36 || path(desc, "CreationDateTime") != 1791434323.298 {
			h.Errorf("DescribeTable of the adopted table = %v, want a TableId and Local's CreationDateTime", desc)
		}
		updated := h.mustCall("UpdateTable", `{"TableName":"Old","TableClass":"STANDARD_INFREQUENT_ACCESS"}`)
		if got := path(updated, "TableDescription", "TableClassSummary", "TableClass"); got != "STANDARD_INFREQUENT_ACCESS" {
			h.Errorf("UpdateTable of the adopted table: TableClassSummary = %v", path(updated, "TableDescription", "TableClassSummary"))
		}
		if n := h.localSaw("UpdateTable"); n != 0 {
			h.Errorf("Local received %d UpdateTable requests; an update of only the table class is the shim's", n)
		}
		for _, c := range []struct{ op, body string }{
			{"DescribeTimeToLive", `{"TableName":"Gone"}`},
			{"UpdateTable", `{"TableName":"Gone","TableClass":"STANDARD"}`},
		} {
			got := h.call(c.op, c.body)
			if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Message != "Requested resource not found: Table: Gone not found" {
				h.Errorf("%s of a table nobody holds = %d %s", c.op, got.Status, got.Body)
			}
		}
	})
}

// TestMalformedTableNamesAreTheClientsMistake: a table name outside AWS's
// naming rules passes the model's TableArn constraint, and Local refuses
// the shim's DescribeTable of it with a ValidationException
// (dynamodb-local.md 4.2); the shim operations and UpdateTable answer that
// 400, as AWS does, not a 500 the SDKs would retry.
func TestMalformedTableNamesAreTheClientsMistake(t *testing.T) {
	const invalid = "Invalid table/index name.  Table/index names must be between 3 and 255 characters long, and may contain only the characters a-z, A-Z, 0-9, '_', '-', and '.'"
	run(t, func(h *harness) {
		h.local.answer = func(string, string) reply {
			return localErr("com.amazon.coral.validate#ValidationException", invalid)
		}
		for _, c := range []struct{ op, body string }{
			{"DescribeTimeToLive", `{"TableName":"ab"}`},
			{"UpdateContinuousBackups", `{"TableName":"ab","PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true}}`},
			{"UpdateTable", `{"TableName":"ab","TableClass":"STANDARD"}`},
		} {
			got := h.call(c.op, c.body)
			e := parseError(h, got.Body)
			if got.Status != http.StatusBadRequest || e.Type != "com.amazon.coral.validate#ValidationException" || e.Message != invalid {
				h.Errorf("%s of table ab = %d %s, want 400 ValidationException %q", c.op, got.Status, got.Body, invalid)
			}
		}
	})
}

// TestDescriptionsOfUnrecordedTablesGetOnlyWarmThroughput: a table Local
// holds that the shim never saw created (one Local kept under --persist
// without the archive) is described as Local has it, with AWS's default
// WarmThroughput, so Terraform's waiter still completes.
func TestDescriptionsOfUnrecordedTablesGetOnlyWarmThroughput(t *testing.T) {
	run(t, func(h *harness) {
		h.local.answer = func(string, string) reply {
			return reply{Status: http.StatusOK, Body: `{"Table":{"TableName":"Old","TableStatus":"ACTIVE","CreationDateTime":1791434323.298}}`}
		}
		got := h.call("DescribeTable", `{"TableName":"Old"}`)
		want := `{"Table":{"TableName":"Old","TableStatus":"ACTIVE","CreationDateTime":1791434323.298` + defaultWarm
		if got.Body != want {
			h.Errorf("DescribeTable = %s, want %s", got.Body, want)
		}
	})
}

// TestShimFieldsFollowUpdates: an UpdateTable that also changes what Local
// owns is forwarded as sent, and the shim records the members it owns
// once Local accepts it; WarmThroughput keeps what was configured.
func TestShimFieldsFollowUpdates(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs",`+
			`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"WarmThroughput":{"ReadUnitsPerSecond":15000}}`)
		body := `{"TableName":"Jobs","BillingMode":"PAY_PER_REQUEST","SSESpecification":{"Enabled":true,"KMSMasterKeyId":"alias/jobs"}}`
		updated := h.mustCall("UpdateTable", body)
		if seen := h.local.requests(); seen[len(seen)-1].Op != "UpdateTable" || seen[len(seen)-1].Body != body {
			h.Errorf("Local received %+v, want the client's UpdateTable bytes", seen[len(seen)-1])
		}
		if got := path(updated, "TableDescription", "SSEDescription", "KMSMasterKeyArn"); got != "arn:aws:kms:us-east-1:111111111111:alias/jobs" {
			h.Errorf("SSEDescription.KMSMasterKeyArn = %v", got)
		}
		if got := path(updated, "TableDescription", "TableStatus"); got != "UPDATING" {
			h.Errorf("UpdateTable TableStatus = %v, want UPDATING, as AWS answers an update it has begun", got)
		}
		desc := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table")
		if got := path(desc, "WarmThroughput"); !equalJSON(got, map[string]any{"ReadUnitsPerSecond": 15000.0, "WriteUnitsPerSecond": 4000.0, "Status": "ACTIVE"}) {
			h.Errorf("WarmThroughput = %v", got)
		}
		if got := path(desc, "SSEDescription", "Status"); got != "ENABLED" {
			h.Errorf("SSEDescription after DescribeTable = %v", path(desc, "SSEDescription"))
		}
		h.mustCall("UpdateTable", `{"TableName":"Jobs","SSESpecification":{"Enabled":false}}`)
		if got := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", "SSEDescription"); got != nil {
			h.Errorf("SSEDescription after disabling = %v, want none", got)
		}
	})
}

// TestLastSwitchToPayPerRequestStaysOnTheEmulatorClock: AWS reports
// LastUpdateToPayPerRequestDateTime, when the table last became
// PAY_PER_REQUEST, in either billing mode. The emulator clock's instant
// replaces Local's wall-clock one after a switch back to PROVISIONED too,
// and survives a snapshot export and import.
func TestLastSwitchToPayPerRequestStaysOnTheEmulatorClock(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs",`+
			`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5}}`)
		billing := func(what string, want map[string]any) {
			h.Helper()
			if got := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", "BillingModeSummary"); !equalJSON(got, want) {
				h.Errorf("%s: BillingModeSummary = %v, want %v", what, got, want)
			}
		}
		if _, err := h.Clock.Advance(time.Minute); err != nil {
			h.Fatal(err)
		}
		h.mustCall("UpdateTable", `{"TableName":"Jobs","BillingMode":"PAY_PER_REQUEST"}`)
		const switched = created2000 + 60
		billing("on demand", map[string]any{"BillingMode": "PAY_PER_REQUEST", "LastUpdateToPayPerRequestDateTime": switched})
		if _, err := h.Clock.Advance(time.Minute); err != nil {
			h.Fatal(err)
		}
		h.mustCall("UpdateTable", `{"TableName":"Jobs","BillingMode":"PROVISIONED","ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5}}`)
		provisioned := map[string]any{"BillingMode": "PROVISIONED", "LastUpdateToPayPerRequestDateTime": switched}
		billing("back to provisioned", provisioned)
		sections, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.Import(sections); err != nil {
			h.Fatal(err)
		}
		billing("after export and import", provisioned)
	})
}

// memberSet lists the members of v, a decoded table description, as dotted
// paths into its nested structures, sorted; lists are not entered.
func memberSet(v any) []string {
	var paths []string
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		m, isMap := v.(map[string]any)
		if !isMap {
			return
		}
		for k, child := range m {
			paths = append(paths, prefix+k)
			walk(prefix+k+".", child)
		}
	}
	walk("", v)
	slices.Sort(paths)
	return paths
}

// TestTableAnswersCarryAWSMembers replays R04's lock table against a fake
// Local: the CreateTable answer, the UpdateTable answer switching
// PAY_PER_REQUEST to PROVISIONED, the DescribeTable after it and the
// DeleteTable answer each carry the members AWS's does, leaving aside
// AWS's TableThroughputModeSummary, which the model lacks
// (testdata/parity/dynamodb/R04/01-create-table.json,
// x-billing-to-provisioned.json, x-describe-post-billing.json,
// 99-delete-table.json). Only the UpdateTable answer stamps
// LastIncreaseDateTime, with the update's instant.
func TestTableAnswersCarryAWSMembers(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		check := func(what string, desc any, want []string) {
			h.Helper()
			if got := memberSet(desc); !slices.Equal(got, want) {
				h.Errorf("%s members:\n got %v\nwant %v", what, got, want)
			}
		}
		created := h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"LockID","AttributeType":"S"}],"TableName":"usr-rec-20261014-lock",`+
			`"KeySchema":[{"AttributeName":"LockID","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"}`)
		check("CreateTable", path(created, "TableDescription"), []string{
			"AttributeDefinitions", "BillingModeSummary", "BillingModeSummary.BillingMode", "CreationDateTime", "DeletionProtectionEnabled",
			"ItemCount", "KeySchema", "ProvisionedThroughput", "ProvisionedThroughput.NumberOfDecreasesToday",
			"ProvisionedThroughput.ReadCapacityUnits", "ProvisionedThroughput.WriteCapacityUnits",
			"TableArn", "TableId", "TableName", "TableSizeBytes", "TableStatus",
		})
		if _, err := h.Clock.Advance(time.Minute); err != nil {
			h.Fatal(err)
		}
		const switched = created2000 + 60
		updated := path(h.mustCall("UpdateTable", `{"TableName":"usr-rec-20261014-lock","BillingMode":"PROVISIONED",`+
			`"ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}}`), "TableDescription")
		described := []string{
			"AttributeDefinitions", "BillingModeSummary", "BillingModeSummary.BillingMode", "BillingModeSummary.LastUpdateToPayPerRequestDateTime",
			"CreationDateTime", "DeletionProtectionEnabled", "ItemCount", "KeySchema", "ProvisionedThroughput",
			"ProvisionedThroughput.NumberOfDecreasesToday", "ProvisionedThroughput.ReadCapacityUnits", "ProvisionedThroughput.WriteCapacityUnits",
			"TableArn", "TableId", "TableName", "TableSizeBytes", "TableStatus",
			"WarmThroughput", "WarmThroughput.ReadUnitsPerSecond", "WarmThroughput.Status", "WarmThroughput.WriteUnitsPerSecond",
		}
		check("UpdateTable", updated, slices.Sorted(slices.Values(append(slices.Clone(described), "ProvisionedThroughput.LastIncreaseDateTime"))))
		if got := path(updated, "ProvisionedThroughput", "LastIncreaseDateTime"); got != switched {
			h.Errorf("UpdateTable LastIncreaseDateTime = %v, want %v, the update's instant", got, switched)
		}
		check("DescribeTable after the switch", path(h.mustCall("DescribeTable", `{"TableName":"usr-rec-20261014-lock"}`), "Table"), described)
		deleted := h.mustCall("DeleteTable", `{"TableName":"usr-rec-20261014-lock"}`)
		check("DeleteTable", path(deleted, "TableDescription"), []string{
			"BillingModeSummary", "BillingModeSummary.BillingMode", "BillingModeSummary.LastUpdateToPayPerRequestDateTime",
			"DeletionProtectionEnabled", "ItemCount", "ProvisionedThroughput",
			"ProvisionedThroughput.NumberOfDecreasesToday", "ProvisionedThroughput.ReadCapacityUnits", "ProvisionedThroughput.WriteCapacityUnits",
			"TableArn", "TableId", "TableName", "TableSizeBytes", "TableStatus",
		})
	})
}

// TestAddedIndexesReportWarmThroughput: an index an UpdateTable adds is
// described with a WarmThroughput in the index's status, which Terraform
// waits on after adding one, though Local describes none: what the
// request configured, or AWS's default.
func TestAddedIndexesReportWarmThroughput(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		const attributes = `"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"owner","AttributeType":"S"}]`
		h.mustCall("CreateTable", `{`+attributes+`,"TableName":"Jobs","BillingMode":"PAY_PER_REQUEST","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}]}`)
		add := func(index, warm string) {
			h.Helper()
			h.mustCall("UpdateTable", `{"TableName":"Jobs",`+attributes+`,"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"`+index+`",`+
				`"KeySchema":[{"AttributeName":"owner","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}`+warm+`}}]}`)
		}
		add("configured", `,"WarmThroughput":{"ReadUnitsPerSecond":15000}`)
		add("default", "")
		indexes, listed := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", "GlobalSecondaryIndexes").([]any)
		if !listed {
			h.Fatal("DescribeTable lists no GlobalSecondaryIndexes")
		}
		want := map[string]any{
			"configured": map[string]any{"ReadUnitsPerSecond": 15000.0, "WriteUnitsPerSecond": 4000.0, "Status": "CREATING"},
			"default":    warmDefault("CREATING"),
		}
		for _, index := range indexes {
			name := fmt.Sprint(path(index, "IndexName"))
			if got := path(index, "WarmThroughput"); !equalJSON(got, want[name]) {
				h.Errorf("index %s: WarmThroughput = %v, want %v", name, got, want[name])
			}
			delete(want, name)
		}
		if len(want) != 0 {
			h.Errorf("DescribeTable lists no index %v", slices.Sorted(maps.Keys(want)))
		}
	})
}

// indexMembers is the member name of each global secondary index desc, a
// decoded table description, lists, nil for an index without one.
func indexMembers(desc any, name string) map[string]any {
	indexes, listed := path(desc, "GlobalSecondaryIndexes").([]any)
	if !listed {
		return nil
	}
	out := map[string]any{}
	for _, index := range indexes {
		out[fmt.Sprint(path(index, "IndexName"))] = path(index, name)
	}
	return out
}

// indexMaximums is the OnDemandThroughput of each global secondary index.
func indexMaximums(desc any) map[string]any { return indexMembers(desc, "OnDemandThroughput") }

// TestDescriptionsLeaveOutUnsetOnDemandMaximums: a table or an index with
// no on-demand maximum for reads, for writes or for either is described
// without it, where Local answers -1, the request's word for none. The
// evidence is the Terraform provider's acceptance tests, not a recording
// (dynamodb-local.md 6.1, which cites the posted passes): an index
// UpdateTable adds without maximums reads back with no OnDemandThroughput
// (TestAccDynamoDBGlobalSecondaryIndex_billingPayPerRequest_basic), and one
// whose read maximum was removed with the write maximum alone
// (TestAccDynamoDBGlobalSecondaryIndex_billingPayPerRequest_onDemandThroughput_unset_read).
// How AWS describes an index whose CreateTable sent -1 is unknown.
func TestDescriptionsLeaveOutUnsetOnDemandMaximums(t *testing.T) {
	const attributes = `"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"owner","AttributeType":"S"}]`
	index := func(name, maximums string) string {
		return `{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"owner","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}` + maximums + `}`
	}
	writesOnly := map[string]any{"MaxWriteRequestUnits": 2.0}
	readsOnly := map[string]any{"MaxReadRequestUnits": 5.0}
	both := map[string]any{"MaxReadRequestUnits": 5.0, "MaxWriteRequestUnits": 6.0}

	t.Run("indexes", func(t *testing.T) {
		runStore(t, func(h *harness, _ *tableStore) {
			check := func(what string, desc any, want map[string]any) {
				h.Helper()
				if got := indexMaximums(desc); !equalJSON(got, want) {
					h.Errorf("%s: OnDemandThroughput by index = %v, want %v", what, got, want)
				}
			}
			want := map[string]any{"none": nil, "removed": nil, "writes": writesOnly, "both": both}
			created := h.mustCall("CreateTable", `{`+attributes+`,"TableName":"Jobs","BillingMode":"PAY_PER_REQUEST","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],`+
				`"GlobalSecondaryIndexes":[`+index("none", "")+`,`+
				index("removed", `,"OnDemandThroughput":{"MaxReadRequestUnits":-1,"MaxWriteRequestUnits":-1}`)+`,`+
				index("writes", `,"OnDemandThroughput":{"MaxReadRequestUnits":-1,"MaxWriteRequestUnits":2}`)+`,`+
				index("both", `,"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`)+`]}`)
			check("CreateTable", path(created, "TableDescription"), want)

			for _, added := range []struct {
				name, maximums string
				want           any
			}{
				{"added-none", "", nil},
				{"added-writes", `,"OnDemandThroughput":{"MaxWriteRequestUnits":2}`, writesOnly},
				{"added-reads", `,"OnDemandThroughput":{"MaxReadRequestUnits":5}`, readsOnly},
				{"added-both", `,"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`, both},
			} {
				want[added.name] = added.want
				updated := h.mustCall("UpdateTable", `{"TableName":"Jobs",`+attributes+`,"GlobalSecondaryIndexUpdates":[{"Create":`+index(added.name, added.maximums)+`}]}`)
				check("UpdateTable adding "+added.name, path(updated, "TableDescription"), want)
			}
			check("DescribeTable", path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table"), want)
			check("DeleteTable", path(h.mustCall("DeleteTable", `{"TableName":"Jobs"}`), "TableDescription"), want)
		})
	})

	// Local's description of a table the shim does not record follows the
	// rule of an index's. Local 3.3.1 leaves out the whole member when
	// either maximum is -1, so these answers are ones a later Local might
	// give.
	for name, tt := range map[string]struct {
		local string
		want  any
	}{
		"table with none":        {`{"MaxReadRequestUnits":-1,"MaxWriteRequestUnits":-1}`, nil},
		"table with writes only": {`{"MaxReadRequestUnits":-1,"MaxWriteRequestUnits":2}`, writesOnly},
		"table with both":        {`{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`, both},
	} {
		t.Run(name, func(t *testing.T) {
			run(t, func(h *harness) {
				h.local.answer = func(string, string) reply {
					return reply{Status: http.StatusOK, Body: `{"Table":{"TableName":"Jobs","OnDemandThroughput":` + tt.local + `}}`}
				}
				if got := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", "OnDemandThroughput"); !equalJSON(got, tt.want) {
					h.Errorf("OnDemandThroughput = %v, want %v", got, tt.want)
				}
			})
		})
	}
}

// onDemandTable is a CreateTable request for the on-demand table name with
// the hash key id; members adds to it.
func onDemandTable(name, members string) string {
	return `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"` + name + `",` +
		`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"` + members + `}`
}

// indexByOwner is the UpdateTable members that add the global secondary
// index ByOwner to a table with the hash key id.
const indexByOwner = `"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"owner","AttributeType":"S"}],` +
	`"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"ByOwner","KeySchema":[{"AttributeName":"owner","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}}]`

// TestTableMaximumsOutliveOtherUpdates: a table keeps its on-demand
// maximums until a request changes them (-1 removes one, in the model's
// words) or it stops being on-demand, and a maximum beside a -1 is set, as
// the Terraform provider's acceptance test TestAccDynamoDBTable_onDemandThroughput
// expects of AWS. Local drops both in each case (dynamodb-local.md 6.1), so
// adding an index to a table with maximums left Terraform a change to plan.
func TestTableMaximumsOutliveOtherUpdates(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		described := func(what string, answer any, member string, want any) {
			h.Helper()
			if got := path(answer, member, "OnDemandThroughput"); !equalJSON(got, want) {
				h.Errorf("%s: OnDemandThroughput = %v, want %v", what, got, want)
			}
		}
		both := map[string]any{"MaxReadRequestUnits": 5.0, "MaxWriteRequestUnits": 6.0}
		readsOnly := map[string]any{"MaxReadRequestUnits": 7.0}
		h.mustCall("CreateTable", onDemandTable("Jobs", `,"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`))
		for _, step := range []struct {
			what, members string
			want          any
		}{
			{"deletion protection", `"DeletionProtectionEnabled":true`, both},
			{"an index", indexByOwner, both},
			{"the table class", `"TableClass":"STANDARD"`, both},
			{"reads 7, writes removed", `"OnDemandThroughput":{"MaxReadRequestUnits":7,"MaxWriteRequestUnits":-1}`, readsOnly},
			{"deletion protection after one maximum", `"DeletionProtectionEnabled":false`, readsOnly},
			{"both removed", `"OnDemandThroughput":{"MaxReadRequestUnits":-1,"MaxWriteRequestUnits":-1}`, nil},
			{"both set", `"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`, both},
			{"PROVISIONED", `"BillingMode":"PROVISIONED","ProvisionedThroughput":{"ReadCapacityUnits":1,"WriteCapacityUnits":1}`, nil},
			{"maximums of a provisioned table", `"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`, nil},
			{"PAY_PER_REQUEST", `"BillingMode":"PAY_PER_REQUEST"`, nil},
		} {
			described("UpdateTable of "+step.what, h.mustCall("UpdateTable", `{"TableName":"Jobs",`+step.members+`}`), "TableDescription", step.want)
			described("DescribeTable after "+step.what, h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", step.want)
		}

		created := h.mustCall("CreateTable", onDemandTable("Reads", `,"OnDemandThroughput":{"MaxReadRequestUnits":7,"MaxWriteRequestUnits":-1}`))
		described("CreateTable with reads alone", created, "TableDescription", readsOnly)
		if got := h.call("UpdateTable", `{"TableName":"Reads","OnDemandThroughput":{"MaxReadRequestUnits":9}}`); got.Status != http.StatusInternalServerError {
			h.Fatalf("UpdateTable naming one maximum = %d %s, want Local's 500", got.Status, got.Body)
		}
		described("DescribeTable after the failed update", h.mustCall("DescribeTable", `{"TableName":"Reads"}`), "Table", readsOnly)
		described("DeleteTable", h.mustCall("DeleteTable", `{"TableName":"Reads"}`), "TableDescription", readsOnly)
	})
}

// TestAdoptedTablesKeepTheirMaximums: a table the shim never saw created
// keeps the maximums Local describes through the UpdateTable that adopts
// it, which erases them in Local.
func TestAdoptedTablesKeepTheirMaximums(t *testing.T) {
	runStore(t, func(h *harness, fake *tableStore) {
		fake.serve("CreateTable", onDemandTable("Kept", `,"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`))
		h.mustCall("UpdateTable", `{"TableName":"Kept",`+indexByOwner+`}`)
		want := map[string]any{"MaxReadRequestUnits": 5.0, "MaxWriteRequestUnits": 6.0}
		if got := path(h.mustCall("DescribeTable", `{"TableName":"Kept"}`), "Table", "OnDemandThroughput"); !equalJSON(got, want) {
			h.Errorf("OnDemandThroughput = %v, want %v", got, want)
		}
	})
}

// TestDescriptionSwitchesAreListed: the service lists each choice its
// descriptions make without a recording, inferred, for the four operations
// that describe a table, with the recording that would settle it
// (dynamodb-local.md 6.1, 6.2).
func TestDescriptionSwitchesAreListed(t *testing.T) {
	run(t, func(h *harness) {
		for _, tt := range []struct{ name, value, record string }{
			{"dynamodb.on-demand-throughput.unset", "left-out", "DDB-ODT-01"},
			{"dynamodb.on-demand-index.provisioned-throughput", "zero", "DDB-GSI-01"},
		} {
			entries := slices.DeleteFunc(h.svc.Switches(), func(e fidelity.Entry) bool { return e.Name != tt.name })
			if len(entries) != 1 {
				h.Errorf("switch %s is listed %d times, want once", tt.name, len(entries))
				continue
			}
			e := entries[0]
			reason, unsettled := e.Settles.(fidelity.NoScenario)
			if e.Value != tt.value || e.Label != evidence.Inferred || e.Record != tt.record ||
				!unsettled || !strings.Contains(reason.Reason, tt.record+" waits in the recording queue") {
				h.Errorf("switch = %+v, want %s, inferred, waiting for %s", e, tt.value, tt.record)
			}
			if want := []string{"dynamodb.CreateTable", "dynamodb.DeleteTable", "dynamodb.DescribeTable", "dynamodb.UpdateTable"}; !slices.Equal(e.Ops, want) {
				h.Errorf("switch %s governs %v, want %v", tt.name, e.Ops, want)
			}
		}
	})
}

// TestTagOperationsCheckTheARN: a ResourceArn that is no table's is a
// ValidationException; a table of another account or region, or a case
// twin, is not found.
func TestTagOperationsCheckTheARN(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}]}`)
		for arn, typ := range map[string]string{
			"arn:aws:sqs:us-east-1:111111111111:Jobs":                    "com.amazon.coral.validate#ValidationException",
			"arn:aws:dynamodb:us-east-1:111111111111:table/Jobs/index/x": "com.amazon.coral.validate#ValidationException",
			"arn:aws:dynamodb:eu-west-1:111111111111:table/Jobs":         "com.amazonaws.dynamodb.v20120810#ResourceNotFoundException",
			"arn:aws:dynamodb:us-east-1:222222222222:table/Jobs":         "com.amazonaws.dynamodb.v20120810#ResourceNotFoundException",
			"arn:aws:dynamodb:us-east-1:111111111111:table/jobs":         "com.amazonaws.dynamodb.v20120810#ResourceNotFoundException",
		} {
			got := h.call("ListTagsOfResource", `{"ResourceArn":"`+arn+`"}`)
			if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Type != typ {
				h.Errorf("ListTagsOfResource %s = %d %s, want %s", arn, got.Status, got.Body, typ)
			}
		}
		if got := path(h.mustCall("ListTagsOfResource", `{"ResourceArn":"arn:aws:dynamodb:us-east-1:111111111111:table/Jobs"}`), "Tags"); !equalJSON(got, []any{}) {
			h.Errorf("ListTagsOfResource of an untagged table = %v, want []", got)
		}
	})
}

// TestTimeToLiveChangesFollowLocalsRules: enabling twice, enabling another
// attribute and disabling twice are refused with the texts Local gives
// (dynamodb-local.md 5.2), the second naming the enabled attribute as AWS's
// does (celery t/unit/backends/test_dynamodb.py L314-L320, recorded
// against the service), and a disabled table describes no attribute.
func TestTimeToLiveChangesFollowLocalsRules(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}]}`)
		spec := func(attr string, on bool) string {
			enabled := "false"
			if on {
				enabled = "true"
			}
			return `{"TableName":"Jobs","TimeToLiveSpecification":{"AttributeName":"` + attr + `","Enabled":` + enabled + `}}`
		}
		disabled := map[string]any{"TimeToLiveDescription": map[string]any{"TimeToLiveStatus": "DISABLED"}}
		if got := h.mustCall("DescribeTimeToLive", `{"TableName":"Jobs"}`); !equalJSON(got, disabled) {
			h.Errorf("DescribeTimeToLive of a new table = %v", got)
		}
		h.mustCall("UpdateTimeToLive", spec("ExpiresAt", true))
		for body, message := range map[string]string{
			spec("ExpiresAt", true): "TimeToLive is already enabled",
			spec("Other", true):     "TimeToLive is active on a different AttributeName: current AttributeName is ExpiresAt",
		} {
			got := h.call("UpdateTimeToLive", body)
			if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Message != message {
				h.Errorf("UpdateTimeToLive %s = %d %s, want %q", body, got.Status, got.Body, message)
			}
		}
		if _, err := h.Clock.Advance(time.Hour); err != nil {
			h.Fatal(err)
		}
		h.mustCall("UpdateTimeToLive", spec("ExpiresAt", false))
		if got := h.call("UpdateTimeToLive", spec("ExpiresAt", false)); parseError(h, got.Body).Message != "TimeToLive is already disabled" {
			h.Errorf("disabling twice = %d %s", got.Status, got.Body)
		}
		if got := h.mustCall("DescribeTimeToLive", `{"TableName":"Jobs"}`); !equalJSON(got, disabled) {
			h.Errorf("DescribeTimeToLive after disabling = %v", got)
		}
	})
}

// ttlUpdate is one UpdateTimeToLive and AWS's answer to it.
type ttlUpdate struct {
	step, body string
	status     int
	answer     string
}

// r04TTLChanges are the R04 rows 03 UpdateTimeToLive calls in order, with
// AWS's answers (dynamodb/R04/03-ttl-*.json): a change inside the one-hour
// interval is refused after the same-state checks, so the refused disable
// leaves TTL enabled.
var r04TTLChanges = []ttlUpdate{
	{
		"03-ttl-enable", `{"TableName":"Jobs","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"ExpiresAt"}}`,
		http.StatusOK, `{"TimeToLiveSpecification":{"AttributeName":"ExpiresAt","Enabled":true}}`,
	},
	{
		"03-ttl-enable-again", `{"TableName":"Jobs","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"ExpiresAt"}}`,
		http.StatusBadRequest, `{"__type":"com.amazon.coral.validate#ValidationException","message":"TimeToLive is already enabled"}`,
	},
	{
		"03-ttl-disable", `{"TableName":"Jobs","TimeToLiveSpecification":{"Enabled":false,"AttributeName":"ExpiresAt"}}`,
		http.StatusBadRequest, `{"__type":"com.amazon.coral.validate#ValidationException","message":"Time to live has been modified multiple times within a fixed interval"}`,
	},
	{
		"03-ttl-disable-again", `{"TableName":"Jobs","TimeToLiveSpecification":{"Enabled":false,"AttributeName":"ExpiresAt"}}`,
		http.StatusBadRequest, `{"__type":"com.amazon.coral.validate#ValidationException","message":"Time to live has been modified multiple times within a fixed interval"}`,
	},
	{
		"03-ttl-enable-after-disable", `{"TableName":"Jobs","TimeToLiveSpecification":{"Enabled":true,"AttributeName":"ExpiresAt"}}`,
		http.StatusBadRequest, `{"__type":"com.amazon.coral.validate#ValidationException","message":"TimeToLive is already enabled"}`,
	},
}

// replayTTL makes each call of updates and checks AWS's answer.
func replayTTL(h *harness, updates []ttlUpdate) {
	h.Helper()
	for _, u := range updates {
		got := h.call("UpdateTimeToLive", u.body)
		var gotBody, wantBody any
		if err := json.Unmarshal([]byte(got.Body), &gotBody); err != nil {
			h.Fatalf("%s: body %q: %v", u.step, got.Body, err)
		}
		if err := json.Unmarshal([]byte(u.answer), &wantBody); err != nil {
			h.Fatal(err)
		}
		if got.Status != u.status || !equalJSON(gotBody, wantBody) {
			h.Errorf("%s = %d %s, want %d %s", u.step, got.Status, got.Body, u.status, u.answer)
		}
	}
}

// TestTimeToLiveChangesOncePerHour: after a change, a further change to
// the table's TTL within one hour of emulator time is refused, and one
// after the hour is served (the UpdateTimeToLive documentation: "Any
// additional UpdateTimeToLive calls for the same table during this one
// hour duration result in a ValidationException").
func TestTimeToLiveChangesOncePerHour(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Jobs","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}]}`)
		replayTTL(h, r04TTLChanges)
		if _, err := h.Clock.Advance(time.Hour - time.Second); err != nil {
			h.Fatal(err)
		}
		replayTTL(h, r04TTLChanges[2:3])
		if _, err := h.Clock.Advance(time.Second); err != nil {
			h.Fatal(err)
		}
		h.mustCall("UpdateTimeToLive", `{"TableName":"Jobs","TimeToLiveSpecification":{"Enabled":false,"AttributeName":"ExpiresAt"}}`)
		if got := h.mustCall("DescribeTimeToLive", `{"TableName":"Jobs"}`); !equalJSON(got, map[string]any{"TimeToLiveDescription": map[string]any{"TimeToLiveStatus": "DISABLED"}}) {
			h.Errorf("DescribeTimeToLive after the hour's disable = %v", got)
		}
	})
}
