package dynamodb_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
)

// capacity is a ProvisionedThroughput of a request, and the two members of
// one a description carries.
func capacity(reads, writes int) string {
	return fmt.Sprintf(`"ProvisionedThroughput":{"ReadCapacityUnits":%d,"WriteCapacityUnits":%d}`, reads, writes)
}

// indexedTable is a CreateTable request for the table name with the global
// secondary indexes ByOwner and ByTitle; members sets the table's billing,
// owner and title each index's own members.
func indexedTable(name, members, owner, title string) string {
	index := func(name, key, members string) string {
		return `{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"` + key + `","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}` + members + `}`
	}
	return `{"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"owner","AttributeType":"S"},{"AttributeName":"title","AttributeType":"S"}],` +
		`"TableName":"` + name + `","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],` + members + `,` +
		`"GlobalSecondaryIndexes":[` + index("ByOwner", "owner", owner) + `,` + index("ByTitle", "title", title) + `]}`
}

// provisionedIndexedTable is indexedTable with the table and ByOwner at
// 3/2 and ByTitle at 1/1.
func provisionedIndexedTable(name string) string {
	return indexedTable(name, `"BillingMode":"PROVISIONED",`+capacity(3, 2), `,`+capacity(3, 2), `,`+capacity(1, 1))
}

// capacityUpdate is a GlobalSecondaryIndexUpdates element that sets members
// of the index name.
func capacityUpdate(name, members string) string {
	return `{"Update":{"IndexName":"` + name + `",` + members + `}}`
}

// toOnDemand and toProvisioned are the UpdateTable requests that switch the
// table name; the second sets the table's capacity to 3/2 and makes
// updates, the elements of GlobalSecondaryIndexUpdates, nil for none.
func toOnDemand(name string) string {
	return `{"TableName":"` + name + `","BillingMode":"PAY_PER_REQUEST"}`
}

func toProvisioned(name string, updates ...string) string {
	members := ""
	if updates != nil {
		members = `,"GlobalSecondaryIndexUpdates":[` + strings.Join(updates, ",") + `]`
	}
	return `{"TableName":"` + name + `","BillingMode":"PROVISIONED",` + capacity(3, 2) + members + `}`
}

// noCapacity is how AWS describes the capacity of an on-demand table's
// index (dynamodb-local.md 6.2).
var noCapacity = map[string]any{"NumberOfDecreasesToday": 0.0, "ReadCapacityUnits": 0.0, "WriteCapacityUnits": 0.0}

// indexUnits is the described capacity of each global secondary index of
// desc as reads/writes.
func indexUnits(desc any) map[string]string {
	out := map[string]string{}
	for name, pt := range indexMembers(desc, "ProvisionedThroughput") {
		out[name] = fmt.Sprintf("%v/%v", path(pt, "ReadCapacityUnits"), path(pt, "WriteCapacityUnits"))
	}
	return out
}

// TestOnDemandIndexesAreDescribedWithoutCapacity: "For a table or global
// secondary index that uses on-demand capacity mode (PAY_PER_REQUEST), this
// value is 0" (API reference, ProvisionedThroughputDescription), and AWS
// writes the whole object, NumberOfDecreasesToday included, on every index
// (dynamodb-local.md 6.2, which cites three DescribeTable outputs saved from
// AWS). Those tables were on-demand from the start; that a switched one, and
// the answers of the other operations, read the same is inferred. Local
// keeps an index's old capacity through the switch and describes none for
// an index created on demand.
func TestOnDemandIndexesAreDescribedWithoutCapacity(t *testing.T) {
	none := map[string]any{"ByOwner": noCapacity, "ByTitle": noCapacity}
	check := func(h *harness, what string, desc any, want map[string]any) {
		h.Helper()
		if got := indexMembers(desc, "ProvisionedThroughput"); !equalJSON(got, want) {
			h.Errorf("%s: ProvisionedThroughput by index = %v, want %v", what, got, want)
		}
	}
	t.Run("switched", func(t *testing.T) {
		runStore(t, func(h *harness, _ *tableStore) {
			h.mustCall("CreateTable", provisionedIndexedTable("Jobs"))
			described := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table")
			if got, want := indexUnits(described), map[string]string{"ByOwner": "3/2", "ByTitle": "1/1"}; !equalJSON(got, want) {
				h.Errorf("DescribeTable of the provisioned table: capacity by index = %v, want %v", got, want)
			}
			check(h, "UpdateTable", path(h.mustCall("UpdateTable", toOnDemand("Jobs")), "TableDescription"), none)
			check(h, "DescribeTable", path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table"), none)
			check(h, "DeleteTable", path(h.mustCall("DeleteTable", `{"TableName":"Jobs"}`), "TableDescription"), none)
		})
	})
	t.Run("created on demand", func(t *testing.T) {
		runStore(t, func(h *harness, _ *tableStore) {
			created := h.mustCall("CreateTable", indexedTable("Jobs", `"BillingMode":"PAY_PER_REQUEST"`, "", ""))
			check(h, "CreateTable", path(created, "TableDescription"), none)
			check(h, "DescribeTable", path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table"), none)
		})
	})
	t.Run("added on demand", func(t *testing.T) {
		runStore(t, func(h *harness, _ *tableStore) {
			h.mustCall("CreateTable", onDemandTable("Jobs", ""))
			added := h.mustCall("UpdateTable", `{"TableName":"Jobs",`+indexByOwner+`}`)
			check(h, "UpdateTable", path(added, "TableDescription"), map[string]any{"ByOwner": noCapacity})
		})
	})
	t.Run("a table the shim does not record", func(t *testing.T) {
		runStore(t, func(h *harness, fake *tableStore) {
			fake.serve("CreateTable", provisionedIndexedTable("Jobs"))
			fake.serve("UpdateTable", toOnDemand("Jobs"))
			check(h, "DescribeTable", path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table"), none)
		})
	})
}

// TestIndexCapacityOutlivesOnDemand: a table that comes back to PROVISIONED
// takes for its indexes the capacity they had before it went on-demand,
// which Local still stores and refuses to be given again. That AWS accepts
// it is inferred: it describes the capacity as 0 meanwhile, so the old one
// repeats nothing, and the Terraform provider, "Must update all indexes when
// switching BillingMode from PAY_PER_REQUEST to PROVISIONED", sends every
// index's (dynamodb-local.md 6.2).
func TestIndexCapacityOutlivesOnDemand(t *testing.T) {
	owner, title := capacityUpdate("ByOwner", capacity(3, 2)), capacityUpdate("ByTitle", capacity(1, 1))
	otherOwner, otherTitle := capacityUpdate("ByOwner", capacity(3, 9)), capacityUpdate("ByTitle", capacity(7, 7))
	unknown := capacityUpdate("Unknown", capacity(1, 1))
	for _, tt := range []struct {
		name string
		// updates are what the client asks for on the way back, sent what
		// Local is sent of them; asSent says Local gets the client's bytes.
		updates, sent []string
		asSent        bool
		// want is each index's capacity afterwards.
		want map[string]string
	}{
		{name: "the same", updates: []string{owner, title}, want: map[string]string{"ByOwner": "3/2", "ByTitle": "1/1"}},
		{name: "another", updates: []string{otherOwner, otherTitle}, asSent: true, want: map[string]string{"ByOwner": "3/9", "ByTitle": "7/7"}},
		{name: "one the same", updates: []string{owner, otherTitle}, sent: []string{otherTitle}, want: map[string]string{"ByOwner": "3/2", "ByTitle": "7/7"}},
		{name: "not named", asSent: true, want: map[string]string{"ByOwner": "3/2", "ByTitle": "1/1"}},
		{
			name: "the same with warm throughput", updates: []string{capacityUpdate("ByOwner", capacity(3, 2)+`,"WarmThroughput":{"ReadUnitsPerSecond":15000}`), title},
			want: map[string]string{"ByOwner": "3/2", "ByTitle": "1/1"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runStore(t, func(h *harness, _ *tableStore) {
				h.mustCall("CreateTable", provisionedIndexedTable("Jobs"))
				h.mustCall("UpdateTable", toOnDemand("Jobs"))
				request := toProvisioned("Jobs", tt.updates...)
				updated := h.mustCall("UpdateTable", request)
				seen := h.local.requests()
				sent := seen[len(seen)-1].Body
				switch {
				case tt.asSent && sent != request:
					h.Errorf("Local received %s, want the client's bytes %s", sent, request)
				case !tt.asSent && !sameJSON(h, sent, toProvisioned("Jobs", tt.sent...)):
					h.Errorf("Local received %s, want the request without the capacity Local still stores, %s", sent, toProvisioned("Jobs", tt.sent...))
				}
				described := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table")
				for what, desc := range map[string]any{"UpdateTable": path(updated, "TableDescription"), "DescribeTable": described} {
					if got := path(desc, "BillingModeSummary", "BillingMode"); got != "PROVISIONED" {
						h.Errorf("%s: BillingMode = %v, want PROVISIONED", what, got)
					}
					if got := indexUnits(desc); !equalJSON(got, tt.want) {
						h.Errorf("%s: capacity by index = %v, want %v", what, got, tt.want)
					}
				}
			})
		})
	}

	// What Local refuses for another reason stays refused, and the table
	// stays on-demand.
	for name, tt := range map[string]struct {
		updates []string
		want    string
	}{
		"an index named twice": {[]string{owner, capacityUpdate("ByOwner", capacity(8, 8))}, "Only one global secondary index update per index is allowed simultaneously."},
		"an unknown index":     {[]string{unknown, owner}, "Invalid global secondary index name"},
	} {
		t.Run(name, func(t *testing.T) {
			runStore(t, func(h *harness, _ *tableStore) {
				h.mustCall("CreateTable", provisionedIndexedTable("Jobs"))
				h.mustCall("UpdateTable", toOnDemand("Jobs"))
				if got := h.call("UpdateTable", toProvisioned("Jobs", tt.updates...)); got.Status != http.StatusBadRequest || !strings.Contains(got.Body, tt.want) {
					h.Errorf("UpdateTable = %d %s, want 400 %q", got.Status, got.Body, tt.want)
				}
				if got := path(h.mustCall("DescribeTable", `{"TableName":"Jobs"}`), "Table", "BillingModeSummary", "BillingMode"); got != "PAY_PER_REQUEST" {
					h.Errorf("BillingMode after the refusal = %v, want PAY_PER_REQUEST", got)
				}
			})
		})
	}
}

// TestIndexCapacityIsRecordedOnTheWayBack: the capacity understudy leaves
// out of the request it forwards is in the shim's record all the same, so
// the index's next increase is dated on the emulator clock; and once the
// table is provisioned, a request that repeats an index's capacity goes to
// Local as sent and is refused.
func TestIndexCapacityIsRecordedOnTheWayBack(t *testing.T) {
	runStore(t, func(h *harness, _ *tableStore) {
		h.mustCall("CreateTable", provisionedIndexedTable("Jobs"))
		h.mustCall("UpdateTable", toOnDemand("Jobs"))
		same := capacityUpdate("ByOwner", capacity(3, 2))
		h.mustCall("UpdateTable", toProvisioned("Jobs", same))
		// The table's own capacity changes: Local refuses that repeated too,
		// in the same words.
		repeated := h.call("UpdateTable", `{"TableName":"Jobs","BillingMode":"PROVISIONED",`+capacity(4, 4)+`,"GlobalSecondaryIndexUpdates":[`+same+`]}`)
		if repeated.Status != http.StatusBadRequest || !strings.Contains(repeated.Body, "The requested throughput value equals the current value") {
			h.Errorf("UpdateTable repeating a provisioned table's capacity = %d %s, want Local's 400", repeated.Status, repeated.Body)
		}
		if _, err := h.Clock.Advance(time.Minute); err != nil {
			h.Fatal(err)
		}
		raised := h.mustCall("UpdateTable", `{"TableName":"Jobs","GlobalSecondaryIndexUpdates":[`+capacityUpdate("ByOwner", capacity(5, 2))+`]}`)
		if got := path(indexMembers(path(raised, "TableDescription"), "ProvisionedThroughput")["ByOwner"], "LastIncreaseDateTime"); got != created2000+60 {
			h.Errorf("ByOwner LastIncreaseDateTime = %v, want %v, the update's instant", got, created2000+60)
		}
	})
}

// TestIndexCapacityNoteSaysWhatIsInferred: UpdateTable's coverage note says
// that understudy, not a recording of AWS, takes an index's old capacity
// back, and which recording settles it.
func TestIndexCapacityNoteSaysWhatIsInferred(t *testing.T) {
	const clause = "an index update that gives the index the capacity it had before the table went on-demand is accepted, which is inferred (DDB-GSI-01 is unrecorded)"
	run(t, func(h *harness) {
		bound, ok := h.Kernel.Bindings().Status(dynamodbapi.OpUpdateTableRaw.Descriptor()).(kernel.Bound)
		if !ok {
			h.Fatal("UpdateTable is not bound")
		}
		if p, ok := bound.Coverage.(registry.Partial); !ok || !strings.Contains(p.Note, clause) {
			h.Errorf("UpdateTable coverage = %#v; want Partial with the note %q", bound.Coverage, clause)
		}
	})
}

// TestAdoptedIndexesKeepTheirCapacity: the capacity Local stores is Local's
// answer, not the shim's record, so a table the shim never saw created comes
// back at the same capacity too.
func TestAdoptedIndexesKeepTheirCapacity(t *testing.T) {
	runStore(t, func(h *harness, fake *tableStore) {
		fake.serve("CreateTable", provisionedIndexedTable("Kept"))
		fake.serve("UpdateTable", toOnDemand("Kept"))
		updated := h.mustCall("UpdateTable", toProvisioned("Kept", capacityUpdate("ByOwner", capacity(3, 2)), capacityUpdate("ByTitle", capacity(1, 1))))
		if got, want := indexUnits(path(updated, "TableDescription")), map[string]string{"ByOwner": "3/2", "ByTitle": "1/1"}; !equalJSON(got, want) {
			h.Errorf("capacity by index = %v, want %v", got, want)
		}
	})
}

// sameJSON reports whether a and b hold the same JSON value.
func sameJSON(h *harness, a, b string) bool {
	h.Helper()
	decoded := func(text string) any {
		var v any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			h.Fatalf("decoding %s: %v", text, err)
		}
		return v
	}
	return equalJSON(decoded(a), decoded(b))
}
