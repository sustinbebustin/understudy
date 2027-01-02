//go:build docker

package dynamodb_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/kernel"
)

// TestIndexCapacityRoundTripOnTheRealImage: on the pinned image, a table
// with indexes goes on-demand and back at the same capacity, at another one,
// at a mix of the two, and after an export, a reset and an import made while
// it was on-demand, whose CreateTable replays no index capacity (recreate).
// Its indexes are described without capacity while it is on-demand
// (dynamodb-local.md 6.2).
func TestIndexCapacityRoundTripOnTheRealImage(t *testing.T) {
	k, svc := newRealKernel(t, startLocal(t))
	running(t, k)
	east := scopeOf(t, "111111111111", "us-east-1")
	describe := func() any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(realCall(t, k, east, dynamodbapi.OpDescribeTableRaw, `{"TableName":"Jobs"}`)), &out); err != nil {
			t.Fatal(err)
		}
		return out["Table"]
	}
	reload := func() {
		t.Helper()
		items, err := svc.ExportLate(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		cells, err := svc.Export()
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.ResetLate(t.Context(), kernel.ResetScope{}); err != nil {
			t.Fatal(err)
		}
		svc.Reset(kernel.ResetScope{})
		if err := svc.ImportLate(t.Context(), items); err != nil {
			t.Fatal(err)
		}
		if err := svc.Import(cells); err != nil {
			t.Fatal(err)
		}
	}
	realCall(t, k, east, dynamodbapi.OpCreateTableRaw, provisionedIndexedTable("Jobs"))
	owner := func(reads, writes int) string { return capacityUpdate("ByOwner", capacity(reads, writes)) }
	title := func(reads, writes int) string { return capacityUpdate("ByTitle", capacity(reads, writes)) }
	for _, trip := range []struct {
		name     string
		reloaded bool
		updates  []string
		want     map[string]string
	}{
		{"the same capacity", false, []string{owner(3, 2), title(1, 1)}, map[string]string{"ByOwner": "3/2", "ByTitle": "1/1"}},
		{"another capacity", false, []string{owner(7, 8), title(3, 1)}, map[string]string{"ByOwner": "7/8", "ByTitle": "3/1"}},
		{"one the same", false, []string{owner(7, 8), title(4, 4)}, map[string]string{"ByOwner": "7/8", "ByTitle": "4/4"}},
		{"the same after a reload", true, []string{owner(7, 8), title(4, 4)}, map[string]string{"ByOwner": "7/8", "ByTitle": "4/4"}},
	} {
		realCall(t, k, east, dynamodbapi.OpUpdateTableRaw, toOnDemand("Jobs"))
		if trip.reloaded {
			reload()
		}
		none := map[string]any{"ByOwner": noCapacity, "ByTitle": noCapacity}
		if got := indexMembers(describe(), "ProvisionedThroughput"); !equalJSON(got, none) {
			t.Errorf("%s: on-demand ProvisionedThroughput by index = %v, want %v", trip.name, got, none)
		}
		realCall(t, k, east, dynamodbapi.OpUpdateTableRaw, toProvisioned("Jobs", trip.updates...))
		if got := indexUnits(describe()); !equalJSON(got, trip.want) {
			t.Errorf("%s: capacity by index = %v, want %v", trip.name, got, trip.want)
		}
	}

	// The table's own capacity changes: Local refuses that repeated too, in
	// the same words.
	repeat := `{"TableName":"Jobs","BillingMode":"PROVISIONED",` + capacity(4, 4) + `,"GlobalSecondaryIndexUpdates":[` + owner(7, 8) + `]}`
	resp, aerr := send(t, k, east, dynamodbapi.OpUpdateTableRaw, repeat)
	if aerr != nil || resp.Status != http.StatusBadRequest || !strings.Contains(string(resp.Body), "The requested throughput value equals the current value") {
		t.Errorf("UpdateTable repeating a provisioned table's index capacity = %d %s %v, want Local's 400", resp.Status, resp.Body, aerr)
	}
}
