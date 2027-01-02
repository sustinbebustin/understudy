package dynamodb_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/service/dynamodb"
	"github.com/sustinbebustin/understudy/internal/store"
)

// seedTables creates Locks, with tags, TTL and PITR, and Jobs, keyed by a
// hash and a range key, each holding enough items to span Scan pages.
func seedTables(h *harness) {
	h.Helper()
	h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Locks",`+
		`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST","Tags":[{"Key":"team","Value":"core"}]}`)
	h.mustCall("UpdateTimeToLive", `{"TableName":"Locks","TimeToLiveSpecification":{"AttributeName":"exp","Enabled":true}}`)
	h.mustCall("UpdateContinuousBackups", `{"TableName":"Locks","PointInTimeRecoverySpecification":{"PointInTimeRecoveryEnabled":true,"RecoveryPeriodInDays":7}}`)
	h.mustCall("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"q","AttributeType":"S"},{"AttributeName":"n","AttributeType":"N"}],"TableName":"Jobs",`+
		`"KeySchema":[{"AttributeName":"q","KeyType":"HASH"},{"AttributeName":"n","KeyType":"RANGE"}],"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5}}`)
	for i := range 5 {
		h.mustCall("PutItem", fmt.Sprintf(`{"TableName":"Locks","Item":{"id":{"S":"lock-%d"},"exp":{"N":"99999999999"},"owner":{"M":{"pid":{"N":"%d.50"},"tags":{"SS":["a","b"]}}}}}`, 4-i, i))
		h.mustCall("PutItem", fmt.Sprintf(`{"TableName":"Jobs","Item":{"q":{"S":"main"},"n":{"N":"%d"},"body":{"B":"AAEC"},"done":{"BOOL":false},"note":{"NULL":true}}}`, 10-i))
	}
	h.settle()
}

// TestLateExportResetImportRestoresEverything: items exported through
// Local, a reset that deletes every table in Local, then an import of the
// items and the cell sections bring back every item and everything the
// shim records, and the export of the result is the same bytes.
func TestLateExportResetImportRestoresEverything(t *testing.T) {
	runStore(t, func(h *harness, fake *tableStore) {
		seedTables(h)
		read := func() []string {
			return []string{
				h.call("ListTagsOfResource", `{"ResourceArn":"arn:aws:dynamodb:us-east-1:111111111111:table/Locks"}`).Body,
				h.call("DescribeTimeToLive", `{"TableName":"Locks"}`).Body,
				h.call("DescribeContinuousBackups", `{"TableName":"Locks"}`).Body,
				h.call("DescribeTable", `{"TableName":"Jobs"}`).Body,
			}
		}
		before := read()
		items, err := h.svc.ExportLate(h.Context())
		if err != nil {
			h.Fatal(err)
		}
		cells, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		paths := make([]string, 0, len(items))
		for _, s := range items {
			paths = append(paths, s.Path)
		}
		if want := []string{"111111111111/us-east-1/Jobs.ndjson", "111111111111/us-east-1/Locks.ndjson"}; !slices.Equal(paths, want) {
			h.Fatalf("item sections = %v, want %v", paths, want)
		}
		locks := strings.Split(strings.TrimSuffix(string(items[1].Data), "\n"), "\n")
		if len(locks) != 6 || !strings.HasPrefix(locks[0], `{"AttributeDefinitions":`) || !strings.Contains(locks[0], `"BillingMode":"PAY_PER_REQUEST"`) {
			h.Fatalf("Locks section = %q, want the CreateTable request and 5 items", locks)
		}
		for i, line := range locks[1:] {
			if want := fmt.Sprintf(`{"exp":{"N":"99999999999"},"id":{"S":"lock-%d"},"owner":{"M":{"pid":{"N":"%d.50"},"tags":{"SS":["a","b"]}}}}`, i, 4-i); line != want {
				h.Errorf("Locks line %d = %s, want %s", i+2, line, want)
			}
		}

		if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if names := fake.tableNames(); len(names) != 0 {
			h.Fatalf("Local holds %v after the reset", names)
		}

		if err := h.svc.ImportLate(h.Context(), items); err != nil {
			h.Fatal(err)
		}
		if err := h.svc.Import(cells); err != nil {
			h.Fatal(err)
		}
		h.svc.Rearm(h.Clock.Now())
		h.settle()
		if after := read(); !slices.Equal(after, before) {
			h.Errorf("reads after the import differ:\n%v\nwant\n%v", after, before)
		}
		again, err := h.svc.ExportLate(h.Context())
		if err != nil {
			h.Fatal(err)
		}
		for i := range items {
			if !bytes.Equal(again[i].Data, items[i].Data) {
				h.Errorf("export after the import of %s =\n%s\nwant\n%s", items[i].Path, again[i].Data, items[i].Data)
			}
		}
		if n := len(fake.items("Jobs")); n != 5 {
			h.Errorf("Jobs holds %d items after the import, want 5", n)
		}
	})
}

// TestUnrecordedTablesSurviveSaveAndLoad: a table Local holds that the
// shim does not record, such as one kept under --persist, is exported with
// its items, so the load that deletes every table of the scope brings it
// back, and the first shim operation adopts it.
func TestUnrecordedTablesSurviveSaveAndLoad(t *testing.T) {
	runStore(t, func(h *harness, fake *tableStore) {
		seedTables(h)
		fake.serve("CreateTable", `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"TableName":"Kept",`+
			`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"}`)
		fake.serve("PutItem", `{"TableName":"Kept","Item":{"id":{"S":"a"},"n":{"N":"1"}}}`)
		items, err := h.svc.ExportLate(h.Context())
		if err != nil {
			h.Fatal(err)
		}
		cells, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.ImportLate(h.Context(), items); err != nil {
			h.Fatal(err)
		}
		if err := h.svc.Import(cells); err != nil {
			h.Fatal(err)
		}
		if names := fake.tableNames(); !slices.Equal(names, []string{"Jobs", "Kept", "Locks"}) {
			h.Fatalf("Local holds %v after the load, want the unrecorded table Kept back too", names)
		}
		if got := fake.items("Kept"); len(got) != 1 || string(got[`{"id":{"S":"a"}}`]["n"]) != `{"N":"1"}` {
			h.Errorf("Kept holds %v after the load, want its one item", got)
		}
		if got := h.mustCall("DescribeTimeToLive", `{"TableName":"Kept"}`); path(got, "TimeToLiveDescription", "TimeToLiveStatus") != "DISABLED" {
			h.Errorf("DescribeTimeToLive of the reloaded table = %v, want it adopted with TTL disabled", got)
		}
	})
}

// TestSnapshotsReplayOnlySetOnDemandMaximums: the CreateTable request a
// section rebuilds its table with names no OnDemandThroughput that sets no
// maximum, which Local describes for an index UpdateTable added. It keeps
// the -1 beside a real maximum: Local refuses a CreateTable that names one
// maximum only (dynamodb-local.md 6.1), and a load that failed there would
// have deleted the table already. The descriptions after the load are the
// ones before it: the table's own maximums, which Local dropped when the
// indexes were added, come back from the shim's record.
func TestSnapshotsReplayOnlySetOnDemandMaximums(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		const attributes = `"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"owner","AttributeType":"S"}]`
		for _, name := range []string{"Capped", "Jobs"} {
			h.mustCall("CreateTable", onDemandTable(name, `,"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`))
		}
		for name, maximums := range map[string]string{
			"none":   "",
			"writes": `,"OnDemandThroughput":{"MaxWriteRequestUnits":2}`,
			"both":   `,"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`,
		} {
			h.mustCall("UpdateTable", `{"TableName":"Jobs",`+attributes+`,"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"`+name+`",`+
				`"KeySchema":[{"AttributeName":"owner","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}`+maximums+`}}]}`)
		}
		describe := func() (table any, indexes map[string]any) {
			desc := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table")
			return path(desc, "OnDemandThroughput"), indexMaximums(desc)
		}
		both := map[string]any{"MaxReadRequestUnits": 5.0, "MaxWriteRequestUnits": 6.0}
		tableBefore, indexesBefore := describe()
		if !equalJSON(tableBefore, both) {
			h.Errorf("OnDemandThroughput before the save = %v, want %v", tableBefore, both)
		}

		items, err := h.svc.ExportLate(h.Context())
		if err != nil {
			h.Fatal(err)
		}
		cells, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		if len(items) != 2 {
			h.Fatalf("ExportLate = %d sections, want those of Capped and Jobs", len(items))
		}
		replayed := func(section store.Section) any {
			line, _, _ := bytes.Cut(section.Data, []byte("\n"))
			var create any
			if err := json.Unmarshal(line, &create); err != nil {
				h.Fatalf("the first line of %s is not JSON: %v\n%s", section.Path, err, line)
			}
			return create
		}
		capped, jobs := replayed(items[0]), replayed(items[1])
		if got := path(capped, "OnDemandThroughput"); !equalJSON(got, both) {
			h.Errorf("the replayed CreateTable of Capped sets OnDemandThroughput to %v, want %v", got, both)
		}
		if got := path(jobs, "OnDemandThroughput"); got != nil {
			h.Errorf("the replayed CreateTable of Jobs sets OnDemandThroughput to %v, want none: Local dropped it", got)
		}
		want := map[string]any{"none": nil, "writes": map[string]any{"MaxReadRequestUnits": -1.0, "MaxWriteRequestUnits": 2.0}, "both": both}
		if got := indexMaximums(jobs); !equalJSON(got, want) {
			h.Errorf("the replayed CreateTable of Jobs sets OnDemandThroughput by index to %v, want %v", got, want)
		}

		if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.ImportLate(h.Context(), items); err != nil {
			h.Fatal(err)
		}
		if err := h.svc.Import(cells); err != nil {
			h.Fatal(err)
		}
		if table, indexes := describe(); !equalJSON(table, tableBefore) || !equalJSON(indexes, indexesBefore) {
			h.Errorf("OnDemandThroughput after the load = %v and by index %v, want %v and %v", table, indexes, tableBefore, indexesBefore)
		}
	})
}

// loadVersion4Jobs leaves h with the on-demand table Jobs, its maximums 5
// and 6, loaded from version 4 sections: Local was given the maximums, and
// the shim's record, whose TableId is x, holds none.
func loadVersion4Jobs(h *harness) {
	h.Helper()
	h.mustCall("CreateTable", onDemandTable("Jobs", `,"OnDemandThroughput":{"MaxReadRequestUnits":5,"MaxWriteRequestUnits":6}`))
	items, err := h.svc.ExportLate(h.Context())
	if err != nil {
		h.Fatal(err)
	}
	if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
		h.Fatal(err)
	}
	h.svc.Reset(kernel.ResetScope{})
	for i := range items {
		items[i].Version = 4
	}
	if err := h.svc.ImportLate(h.Context(), items); err != nil {
		h.Fatal(err)
	}
	if err := h.svc.Import([]store.Section{{Path: "111111111111/us-east-1.json", Version: 4, Data: []byte(
		`{"tables":{"Jobs":{"id":"x","created":"2000-01-01T00:00:00Z","billing":{"kind":"on-demand","since":"2000-01-01T00:00:00Z"}}}}`)}}); err != nil {
		h.Fatal(err)
	}
}

// TestSnapshotReadsAVersion4Section: a version 4 section, which recorded no
// on-demand maximums, still loads, and its table is described with the ones
// Local was given (ADR 0009 amendment of 2026-12-28). The table keeps them
// through an UpdateTable that does not name them, which erases them in
// Local, until one removes them.
func TestSnapshotReadsAVersion4Section(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		loadVersion4Jobs(h)
		both := map[string]any{"MaxReadRequestUnits": 5.0, "MaxWriteRequestUnits": 6.0}
		desc := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table")
		if got := path(desc, "OnDemandThroughput"); !equalJSON(got, both) || path(desc, "TableId") != "x" {
			h.Errorf("DescribeTable after loading version 4 = %v, want TableId x and OnDemandThroughput %v", desc, both)
		}
		for _, step := range []struct {
			what, members string
			want          any
		}{
			{"an index", indexByOwner, both},
			{"deletion protection", `"DeletionProtectionEnabled":true`, both},
			{"both removed", `"OnDemandThroughput":{"MaxReadRequestUnits":-1,"MaxWriteRequestUnits":-1}`, nil},
			{"deletion protection after the removal", `"DeletionProtectionEnabled":false`, nil},
		} {
			updated := h.mustCall("UpdateTable", `{"TableName":"Jobs",`+step.members+`}`)
			if got := path(updated, "TableDescription", "OnDemandThroughput"); !equalJSON(got, step.want) {
				h.Errorf("UpdateTable of %s: OnDemandThroughput = %v, want %v", step.what, got, step.want)
			}
			if got := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", "OnDemandThroughput"); !equalJSON(got, step.want) {
				h.Errorf("DescribeTable after UpdateTable of %s: OnDemandThroughput = %v, want %v", step.what, got, step.want)
			}
		}
	})
}

// TestUpdateTableOutlivesAFailedReadOfTheMaximums: an UpdateTable of a
// table whose record holds no maximums is forwarded also when Local does
// not describe the table first; the maximums Local then drops are lost.
func TestUpdateTableOutlivesAFailedReadOfTheMaximums(t *testing.T) {
	for name, described := range map[string]reply{
		"refused":    {Status: http.StatusInternalServerError, Body: `{"__type":"com.amazonaws.dynamodb.v20120810#InternalFailure"}`},
		"unreadable": {Status: http.StatusOK, Body: `{"Table":3}`},
	} {
		t.Run(name, func(t *testing.T) {
			runStore(t, func(h *harness, fake *tableStore) {
				loadVersion4Jobs(h)
				describes := 0
				h.local.answer = func(op, body string) reply {
					if op == "DescribeTable" {
						describes++
						return described
					}
					return fake.serve(op, body)
				}
				updated := h.mustCall("UpdateTable", `{"TableName":"Jobs","DeletionProtectionEnabled":true}`)
				if describes != 1 || h.localSaw("UpdateTable") != 1 {
					h.Errorf("Local received %d DescribeTable and %d UpdateTable requests, want one each", describes, h.localSaw("UpdateTable"))
				}
				if got := path(updated, "TableDescription", "OnDemandThroughput"); got != nil {
					h.Errorf("OnDemandThroughput = %v, want none: Local dropped the maximums", got)
				}
			})
		})
	}
}

// TestSnapshotKeepsTheTTLChangeInterval: a snapshot taken within the hour
// after a TTL change and loaded still refuses the next change until the
// hour has passed (dynamodb/R04/03-ttl-disable.json).
func TestSnapshotKeepsTheTTLChangeInterval(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		seedTables(h)
		items, err := h.svc.ExportLate(h.Context())
		if err != nil {
			h.Fatal(err)
		}
		cells, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
			h.Fatal(err)
		}
		h.svc.Reset(kernel.ResetScope{})
		if err := h.svc.ImportLate(h.Context(), items); err != nil {
			h.Fatal(err)
		}
		if err := h.svc.Import(cells); err != nil {
			h.Fatal(err)
		}
		disable := `{"TableName":"Locks","TimeToLiveSpecification":{"AttributeName":"exp","Enabled":false}}`
		got := h.call("UpdateTimeToLive", disable)
		if e := parseError(h, got.Body); got.Status != http.StatusBadRequest || e.Message != "Time to live has been modified multiple times within a fixed interval" {
			h.Errorf("disable after the load = %d %s, want the interval refusal", got.Status, got.Body)
		}
		if _, err := h.Clock.Advance(time.Hour); err != nil {
			h.Fatal(err)
		}
		h.mustCall("UpdateTimeToLive", disable)
	})
}

// TestImportRefusesATableWithoutBilling: a table's Billing is never nil, so
// a snapshot section whose table carries no billing, or a null one, is
// refused and the tables already recorded stay as they were.
func TestImportRefusesATableWithoutBilling(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		seedTables(h)
		cells, err := h.svc.Export()
		if err != nil {
			h.Fatal(err)
		}
		before := h.mustCall("DescribeTable", `{"TableName":"Jobs"}`)
		for name, data := range map[string]string{
			"missing": `{"tables":{"Jobs":{"id":"x"}}}`,
			"null":    `{"tables":{"Jobs":{"id":"x","billing":null}}}`,
		} {
			err := h.svc.Import([]store.Section{{Path: cells[0].Path, Version: cells[0].Version, Data: []byte(data)}})
			var missing *dynamodb.MissingBillingError
			if !errors.As(err, &missing) || missing.Table != "Jobs" {
				h.Errorf("%s: Import = %v, want a *dynamodb.MissingBillingError naming Jobs", name, err)
			}
		}
		if after := h.mustCall("DescribeTable", `{"TableName":"Jobs"}`); fmt.Sprint(after) != fmt.Sprint(before) {
			h.Errorf("DescribeTable after the refused imports = %v, want %v", after, before)
		}
	})
}

// TestImportLateRefusesUnreadableSectionsFirst: a section of another
// schema version, a path that names no table, an item that is not one,
// a first line that is no valid CreateTable request, or one creating
// another table than the path names is refused before any table in Local
// is deleted.
func TestImportLateRefusesUnreadableSectionsFirst(t *testing.T) {
	runStore(t, func(h *harness, fake *tableStore) {
		seedTables(h)
		good, err := h.svc.ExportLate(h.Context())
		if err != nil {
			h.Fatal(err)
		}
		for name, bad := range map[string]store.Section{
			"version": {Path: good[0].Path, Version: good[0].Version + 1, Data: good[0].Data},
			"path":    {Path: "111111111111/Jobs.ndjson", Version: good[0].Version, Data: good[0].Data},
			"suffix":  {Path: "111111111111/us-east-1/Jobs.json", Version: good[0].Version, Data: good[0].Data},
			"item":    {Path: good[0].Path, Version: good[0].Version, Data: append(bytes.Clone(good[0].Data), "[1]\n"...)},
			"empty":   {Path: good[0].Path, Version: good[0].Version},
			"create":  {Path: good[0].Path, Version: good[0].Version, Data: []byte("{\"TableName\":\"Jobs\"}\n")},
			"json":    {Path: good[0].Path, Version: good[0].Version, Data: []byte("CreateTable Jobs\n")},
			"other":   {Path: good[0].Path, Version: good[0].Version, Data: good[1].Data},
		} {
			err := h.svc.ImportLate(h.Context(), []store.Section{bad})
			if err == nil {
				h.Errorf("%s: ImportLate accepted %+v", name, bad)
			}
			var mismatch *store.VersionMismatchError
			if name == "version" && !errors.As(err, &mismatch) {
				h.Errorf("version: ImportLate = %v, want a *store.VersionMismatchError", err)
			}
			var section *dynamodb.SectionError
			if name != "version" && !errors.As(err, &section) {
				h.Errorf("%s: ImportLate = %v, want a *dynamodb.SectionError", name, err)
			}
		}
		if names := fake.tableNames(); !slices.Equal(names, []string{"Jobs", "Locks"}) {
			h.Errorf("Local holds %v after refused imports, want both tables kept", names)
		}
	})
}

// TestResetWithoutTablesNeverStartsLocal: a reset of a scope the shim
// recorded no table in sends Local nothing, so a server whose DynamoDB
// Local cannot run resets cleanly.
func TestResetWithoutTablesNeverStartsLocal(t *testing.T) {
	runWith(t, nil, func(h *harness) {
		if err := h.svc.ResetLate(h.Context(), kernel.ResetScope{}); err != nil {
			h.Errorf("ResetLate = %v", err)
		}
		if ss, err := h.svc.ExportLate(h.Context()); err != nil || len(ss) != 0 {
			h.Errorf("ExportLate = %v, %v; want nothing", ss, err)
		}
		if err := h.svc.ImportLate(h.Context(), nil); err != nil {
			h.Errorf("ImportLate of nothing = %v", err)
		}
		if n, err := h.svc.SweepTTL(h.Context()); n != 0 || err != nil {
			h.Errorf("SweepTTL = %d, %v", n, err)
		}
	})
}
