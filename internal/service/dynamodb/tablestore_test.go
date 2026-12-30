package dynamodb_test

import (
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// item is one item in DynamoDB JSON: attribute name to its typed value,
// such as {"N":"12"}.
type item = map[string]json.RawMessage

// localRequest is the part of a forwarded request the fake reads.
type localRequest struct {
	TableName              string
	KeySchema              []struct{ AttributeName string }
	AttributeDefinitions   json.RawMessage
	BillingMode            string
	ProvisionedThroughput  *struct{ ReadCapacityUnits, WriteCapacityUnits int64 }
	OnDemandThroughput     *onDemandMaximums
	GlobalSecondaryIndexes []struct {
		IndexName             string
		KeySchema, Projection json.RawMessage
		ProvisionedThroughput *struct{ ReadCapacityUnits, WriteCapacityUnits int64 }
		OnDemandThroughput    *onDemandMaximums
	}
	Item                      item
	Key                       item
	ExclusiveStartKey         item
	ConditionExpression       *string
	FilterExpression          *string
	ProjectionExpression      *string
	UpdateExpression          *string
	ExpressionAttributeNames  map[string]string
	ExpressionAttributeValues item
	RequestItems              map[string][]struct{ PutRequest *struct{ Item item } }
}

// onDemandMaximums is a request's OnDemandThroughput.
type onDemandMaximums struct{ MaxReadRequestUnits, MaxWriteRequestUnits *int64 }

// oneSided reports whether m names one of its members only, which a
// CreateTable to Local may not (dynamodb-local.md 6.1).
func (m *onDemandMaximums) oneSided() bool {
	return m != nil && (m.MaxReadRequestUnits == nil) != (m.MaxWriteRequestUnits == nil)
}

// tableStore is a fake DynamoDB Local that keeps tables and items in one
// account and region: enough of Local's control and data plane for the
// shims' calls and a client's plain writes. It evaluates only the
// expressions the shims send (a TTL comparison) and single-assignment SET
// updates.
type tableStore struct {
	mu     sync.Mutex
	tables map[string]*fakeTable
	// pageSize bounds a Scan page, so the shims must follow
	// LastEvaluatedKey.
	pageSize int
	// beforeDelete runs before a conditional DeleteItem is evaluated, with
	// the store unlocked: a test refreshes an item there.
	beforeDelete func(key item)
}

type fakeTable struct {
	desc  map[string]any
	keys  []string
	items map[string]item
}

func newTableStore() *tableStore { return &tableStore{tables: map[string]*fakeTable{}, pageSize: 2} }

// serve answers one forwarded request as Local does.
func (s *tableStore) serve(op, body string) reply {
	var in localRequest
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		return localErr("com.amazon.coral.service#SerializationException", err.Error())
	}
	if op == "DeleteItem" && s.beforeDelete != nil && in.ConditionExpression != nil {
		s.beforeDelete(in.Key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tables[in.TableName]
	switch op {
	case "CreateTable":
		if t != nil {
			return localErr("com.amazonaws.dynamodb.v20120810#ResourceInUseException", "Cannot create preexisting table")
		}
		if in.OnDemandThroughput.oneSided() {
			return localErr("com.amazon.coral.validate#ValidationException", "Table read and write throughput must be at least 1, and cannot be null")
		}
		for _, g := range in.GlobalSecondaryIndexes {
			if g.OnDemandThroughput.oneSided() {
				return localErr("com.amazon.coral.validate#ValidationException", "Global Secondary Index's read and write throughput must be at least 1, and cannot be null")
			}
		}
		s.tables[in.TableName] = newFakeTable(in)
		return ok(map[string]any{"TableDescription": s.tables[in.TableName].desc})
	case "ListTables":
		return ok(map[string]any{"TableNames": slices.Sorted(maps.Keys(s.tables))})
	case "BatchWriteItem":
		return s.batchWrite(in)
	}
	if t == nil {
		return localErr("com.amazonaws.dynamodb.v20120810#ResourceNotFoundException", "Cannot do operations on a non-existent table")
	}
	if op == "DeleteTable" {
		delete(s.tables, in.TableName)
		return ok(map[string]any{"TableDescription": t.desc})
	}
	return t.serve(op, body, in, s.pageSize)
}

func (t *fakeTable) serve(op, body string, in localRequest, pageSize int) reply {
	switch op {
	case "DescribeTable":
		return ok(map[string]any{"Table": t.desc})
	case "UpdateTable":
		return t.updateTable(body)
	case "PutItem":
		t.items[t.keyOf(in.Item)] = in.Item
		return ok(map[string]any{})
	case "GetItem":
		got, found := t.items[t.keyOf(in.Key)]
		if !found {
			return ok(map[string]any{})
		}
		return ok(map[string]any{"Item": got})
	case "UpdateItem":
		return t.updateItem(in)
	case "DeleteItem":
		k := t.keyOf(in.Key)
		if in.ConditionExpression != nil && !matches(t.items[k], *in.ConditionExpression, in) {
			return localErr("com.amazonaws.dynamodb.v20120810#ConditionalCheckFailedException", "The conditional request failed")
		}
		delete(t.items, k)
		return ok(map[string]any{})
	case "Scan":
		if a, ok := overlappingPath(in); ok {
			return localErr("com.amazon.coral.validate#ValidationException", "Invalid ProjectionExpression: Two document paths overlap with each other; "+
				"must remove or rewrite one of these paths; path one: ["+a+"], path two: ["+a+"]")
		}
		return t.scan(in, pageSize)
	}
	return localErr("com.amazonaws.dynamodb.v20120810#UnknownOperationException", "An unknown operation was requested.")
}

func newFakeTable(in localRequest) *fakeTable {
	t := &fakeTable{items: map[string]item{}}
	schema := make([]map[string]string, 0, len(in.KeySchema))
	for i, e := range in.KeySchema {
		t.keys = append(t.keys, e.AttributeName)
		kind := "HASH"
		if i > 0 {
			kind = "RANGE"
		}
		schema = append(schema, map[string]string{"AttributeName": e.AttributeName, "KeyType": kind})
	}
	t.desc = map[string]any{
		"AttributeDefinitions": in.AttributeDefinitions, "TableName": in.TableName, "KeySchema": schema,
		"TableStatus": "ACTIVE", "CreationDateTime": json.Number("1791434323.298"),
		"TableArn": "arn:aws:dynamodb:ddblocal:000000000000:table/" + in.TableName, "DeletionProtectionEnabled": false,
		"ItemCount": 0, "TableSizeBytes": 0,
	}
	if in.BillingMode == "PAY_PER_REQUEST" {
		// Local describes an on-demand table with zero throughput
		// (dynamodb-local.md 4.2).
		t.desc["BillingModeSummary"] = map[string]any{"BillingMode": "PAY_PER_REQUEST", "LastUpdateToPayPerRequestDateTime": json.Number("1791434323.298")}
		t.desc["ProvisionedThroughput"] = unchangedThroughput(0, 0)
	}
	if in.ProvisionedThroughput != nil {
		t.desc["ProvisionedThroughput"] = unchangedThroughput(in.ProvisionedThroughput.ReadCapacityUnits, in.ProvisionedThroughput.WriteCapacityUnits)
	}
	t.setMaximums(in.OnDemandThroughput)
	if len(in.GlobalSecondaryIndexes) > 0 {
		indexes := make([]map[string]any, 0, len(in.GlobalSecondaryIndexes))
		for _, g := range in.GlobalSecondaryIndexes {
			index := map[string]any{
				"IndexName": g.IndexName, "KeySchema": g.KeySchema, "Projection": g.Projection, "IndexStatus": "ACTIVE",
				"IndexArn":  "arn:aws:dynamodb:ddblocal:000000000000:table/" + in.TableName + "/index/" + g.IndexName,
				"ItemCount": 0, "IndexSizeBytes": 0,
			}
			if g.ProvisionedThroughput != nil {
				index["ProvisionedThroughput"] = unchangedThroughput(g.ProvisionedThroughput.ReadCapacityUnits, g.ProvisionedThroughput.WriteCapacityUnits)
			}
			if g.OnDemandThroughput != nil {
				// As the CreateTable sent them (dynamodb-local.md 6.1).
				index["OnDemandThroughput"] = g.OnDemandThroughput
			}
			indexes = append(indexes, index)
		}
		t.desc["GlobalSecondaryIndexes"] = indexes
	}
	return t
}

// units is a request's ProvisionedThroughput.
type units struct{ ReadCapacityUnits, WriteCapacityUnits int64 }

// unchangedThroughput is how Local describes provisioned throughput that
// never changed.
func unchangedThroughput(reads, writes int64) map[string]any {
	return map[string]any{
		"LastIncreaseDateTime": json.Number("0.000"), "LastDecreaseDateTime": json.Number("0.000"), "NumberOfDecreasesToday": 0,
		"ReadCapacityUnits": reads, "WriteCapacityUnits": writes,
	}
}

// localWallClock is the wall-clock instant Local stamps a change with.
const localWallClock = "1791845914.945"

// updateTable answers as Local does: "Nothing to update" when only the
// members Local ignores are set. A switch to PAY_PER_REQUEST stamps
// LastUpdateToPayPerRequestDateTime from the wall clock, and a switch back
// to PROVISIONED keeps it (dynamodb-local.md 4.2); an index created gets
// no WarmThroughput.
func (t *fakeTable) updateTable(body string) reply {
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &members); err != nil {
		return localErr("com.amazon.coral.service#SerializationException", err.Error())
	}
	var maximums *onDemandMaximums
	if raw, has := members["OnDemandThroughput"]; has {
		if err := json.Unmarshal(raw, &maximums); err != nil {
			return localErr("com.amazon.coral.service#SerializationException", err.Error())
		}
	}
	if maximums.oneSided() {
		// Local fails, with nothing changed (dynamodb-local.md 6.1).
		return reply{Status: http.StatusInternalServerError, Body: `{"__type":"com.amazonaws.dynamodb.v20120810#InternalFailure",` +
			`"Message":"The request processing has failed because of an unknown error, exception or failure."}`}
	}
	var throughput *units
	if raw, has := members["ProvisionedThroughput"]; has {
		if err := json.Unmarshal(raw, &throughput); err != nil {
			return localErr("com.amazon.coral.service#SerializationException", err.Error())
		}
	}
	if refused := t.updateIndexes(members["GlobalSecondaryIndexUpdates"], throughput); refused != nil {
		return *refused
	}
	if err := t.switchBilling(members["BillingMode"]); err != nil {
		return localErr("com.amazon.coral.service#SerializationException", err.Error())
	}
	if err := t.createIndexes(members["GlobalSecondaryIndexUpdates"]); err != nil {
		return localErr("com.amazon.coral.service#SerializationException", err.Error())
	}
	if throughput != nil {
		pt, provisioned := t.desc["ProvisionedThroughput"].(map[string]any)
		if !provisioned {
			return localErr("com.amazon.coral.validate#ValidationException", "the fake updates the throughput of a provisioned table only")
		}
		pt["ReadCapacityUnits"], pt["WriteCapacityUnits"] = throughput.ReadCapacityUnits, throughput.WriteCapacityUnits
		// Local stamps a change from the wall clock.
		pt["LastIncreaseDateTime"] = json.Number("1791434999.123")
	}
	for k := range members {
		if k != "TableName" && k != "SSESpecification" && k != "TableClass" && k != "WarmThroughput" {
			t.setMaximums(maximums)
			return ok(map[string]any{"TableDescription": t.desc})
		}
	}
	return localErr("com.amazon.coral.validate#ValidationException", "Nothing to update")
}

// setMaximums replaces the table's on-demand maximums with m, those of a
// CreateTable or an UpdateTable. Local keeps them only when the table is
// on-demand and both are set, so an UpdateTable that names none erases the
// ones the table has (dynamodb-local.md 6.1).
func (t *fakeTable) setMaximums(m *onDemandMaximums) {
	billing, billed := t.desc["BillingModeSummary"].(map[string]any)
	if m == nil || *m.MaxReadRequestUnits < 1 || *m.MaxWriteRequestUnits < 1 || !billed || billing["BillingMode"] != "PAY_PER_REQUEST" {
		delete(t.desc, "OnDemandThroughput")
		return
	}
	t.desc["OnDemandThroughput"] = m
}

// switchBilling applies an UpdateTable's BillingMode, raw; nil changes
// nothing.
func (t *fakeTable) switchBilling(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err != nil {
		return err
	}
	summary := map[string]any{"BillingMode": mode}
	if was, has := t.desc["BillingModeSummary"].(map[string]any); has && was["LastUpdateToPayPerRequestDateTime"] != nil {
		summary["LastUpdateToPayPerRequestDateTime"] = was["LastUpdateToPayPerRequestDateTime"]
	}
	switch mode {
	case "PAY_PER_REQUEST":
		summary["LastUpdateToPayPerRequestDateTime"] = json.Number(localWallClock)
		delete(t.desc, "ProvisionedThroughput")
	case "PROVISIONED":
		if t.desc["ProvisionedThroughput"] == nil {
			t.desc["ProvisionedThroughput"] = unchangedThroughput(0, 0)
		}
	}
	t.desc["BillingModeSummary"] = summary
	return nil
}

// updateIndexes sets the capacity an UpdateTable's
// GlobalSecondaryIndexUpdates, raw, give existing indexes; nil changes
// nothing. It returns Local's refusal, with nothing changed, or nil. An
// index keeps its capacity while the table is on-demand, and Local refuses
// an update that repeats it in either mode. It refuses table, the capacity
// the request gives the table itself, alike when that repeats the table's
// (dynamodb-local.md 6.2). Local's index has no NumberOfDecreasesToday,
// which this one has.
func (t *fakeTable) updateIndexes(raw json.RawMessage, table *units) *reply {
	var updates []struct {
		Update *struct {
			IndexName             string
			ProvisionedThroughput *units
		}
	}
	if raw != nil {
		if err := json.Unmarshal(raw, &updates); err != nil {
			return new(localErr("com.amazon.coral.service#SerializationException", err.Error()))
		}
	}
	invalid := func(text string) *reply { return new(localErr("com.amazon.coral.validate#ValidationException", text)) }
	indexes := map[string]map[string]any{}
	if have, has := t.desc["GlobalSecondaryIndexes"].([]map[string]any); has {
		for _, index := range have {
			if name, named := index["IndexName"].(string); named {
				indexes[name] = index
			}
		}
	}
	next := map[string]map[string]any{}
	for _, u := range updates {
		if u.Update == nil || u.Update.ProvisionedThroughput == nil {
			continue
		}
		name := u.Update.IndexName
		if next[name] != nil {
			return invalid("Only one global secondary index update per index is allowed simultaneously.")
		}
		if indexes[name] == nil {
			return invalid("Invalid global secondary index name")
		}
		next[name] = unchangedThroughput(u.Update.ProvisionedThroughput.ReadCapacityUnits, u.Update.ProvisionedThroughput.WriteCapacityUnits)
	}
	const repeated = "The requested throughput value equals the current value"
	if pt, described := t.desc["ProvisionedThroughput"].(map[string]any); described && table != nil &&
		pt["ReadCapacityUnits"] == table.ReadCapacityUnits && pt["WriteCapacityUnits"] == table.WriteCapacityUnits {
		return invalid(repeated)
	}
	for name, capacity := range next {
		if equalJSON(indexes[name]["ProvisionedThroughput"], capacity) {
			return invalid(repeated)
		}
	}
	for name, capacity := range next {
		indexes[name]["ProvisionedThroughput"] = capacity
	}
	return nil
}

// createIndexes adds the indexes an UpdateTable's
// GlobalSecondaryIndexUpdates, raw, create; nil changes nothing. On an
// on-demand table Local describes each maximum the request left out as -1
// (dynamodb-local.md 6.1).
func (t *fakeTable) createIndexes(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	var updates []struct {
		Create *struct {
			IndexName             string
			KeySchema, Projection json.RawMessage
			OnDemandThroughput    onDemandMaximums
		}
	}
	if err := json.Unmarshal(raw, &updates); err != nil {
		return err
	}
	var indexes []map[string]any
	if have, has := t.desc["GlobalSecondaryIndexes"].([]map[string]any); has {
		indexes = have
	}
	arn, has := t.desc["TableArn"].(string)
	if !has {
		return errors.New("the fake table has no TableArn")
	}
	for _, u := range updates {
		if u.Create == nil {
			continue
		}
		index := map[string]any{
			"IndexName": u.Create.IndexName, "KeySchema": u.Create.KeySchema, "Projection": u.Create.Projection, "IndexStatus": "CREATING",
			"IndexArn":  arn + "/index/" + u.Create.IndexName,
			"ItemCount": 0, "IndexSizeBytes": 0,
		}
		if billing, onDemand := t.desc["BillingModeSummary"].(map[string]any); onDemand && billing["BillingMode"] == "PAY_PER_REQUEST" {
			m := u.Create.OnDemandThroughput
			if m.MaxReadRequestUnits == nil {
				m.MaxReadRequestUnits = new(int64(-1))
			}
			if m.MaxWriteRequestUnits == nil {
				m.MaxWriteRequestUnits = new(int64(-1))
			}
			index["OnDemandThroughput"] = m
		}
		indexes = append(indexes, index)
	}
	t.desc["GlobalSecondaryIndexes"] = indexes
	return nil
}

// keyOf is the canonical encoding of the key attributes of it.
func (t *fakeTable) keyOf(it item) string {
	key := make(item, len(t.keys))
	for _, k := range t.keys {
		key[k] = it[k]
	}
	b, err := json.Marshal(key)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// updateItem applies UpdateExpression "SET <name> = <value>".
func (t *fakeTable) updateItem(in localRequest) reply {
	expr := ""
	if in.UpdateExpression != nil {
		expr = *in.UpdateExpression
	}
	lhs, rhs, found := strings.Cut(strings.TrimPrefix(expr, "SET "), " = ")
	if !found {
		return localErr("com.amazon.coral.validate#ValidationException", "the fake understands SET <name> = <value> only")
	}
	k := t.keyOf(in.Key)
	it := maps.Clone(t.items[k])
	if it == nil {
		it = maps.Clone(in.Key)
	}
	it[resolveName(lhs, in)] = in.ExpressionAttributeValues[rhs]
	t.items[k] = it
	return ok(map[string]any{})
}

func (t *fakeTable) scan(in localRequest, pageSize int) reply {
	keys := slices.Sorted(maps.Keys(t.items))
	start := ""
	if in.ExclusiveStartKey != nil {
		start = t.keyOf(in.ExclusiveStartKey)
	}
	out := []item{}
	last := ""
	scanned := 0
	for _, k := range keys {
		if k <= start {
			continue
		}
		if scanned == pageSize {
			break
		}
		scanned++
		last = k
		it := t.items[k]
		if in.FilterExpression != nil && !matches(it, *in.FilterExpression, in) {
			continue
		}
		out = append(out, project(it, in))
	}
	answer := map[string]any{"Items": out, "Count": len(out), "ScannedCount": scanned}
	if scanned == pageSize && last != keys[len(keys)-1] {
		var lek item
		if err := json.Unmarshal([]byte(last), &lek); err != nil {
			panic(err)
		}
		answer["LastEvaluatedKey"] = lek
	}
	return ok(answer)
}

func (s *tableStore) batchWrite(in localRequest) reply {
	for name, requests := range in.RequestItems {
		t := s.tables[name]
		if t == nil {
			return localErr("com.amazonaws.dynamodb.v20120810#ResourceNotFoundException", "Cannot do operations on a non-existent table")
		}
		for _, r := range requests {
			if r.PutRequest != nil {
				t.items[t.keyOf(r.PutRequest.Item)] = r.PutRequest.Item
			}
		}
	}
	return ok(map[string]any{"UnprocessedItems": map[string]any{}})
}

// matches evaluates "<name> BETWEEN <low> AND <high>", "<name> <= <value>"
// or "<name> > <value>" over numbers; a missing or non-number attribute
// fails, as in DynamoDB.
func matches(it item, expr string, in localRequest) bool {
	if lhs, bounds, found := strings.Cut(expr, " BETWEEN "); found {
		low, high, _ := strings.Cut(bounds, " AND ")
		have, isNumber := number(it[resolveName(lhs, in)])
		from, fromNumber := number(in.ExpressionAttributeValues[low])
		to, toNumber := number(in.ExpressionAttributeValues[high])
		return isNumber && fromNumber && toNumber && have.Cmp(from) >= 0 && have.Cmp(to) <= 0
	}
	for _, op := range []string{" <= ", " > "} {
		lhs, rhs, found := strings.Cut(expr, op)
		if !found {
			continue
		}
		have, isNumber := number(it[resolveName(lhs, in)])
		want, wantNumber := number(in.ExpressionAttributeValues[rhs])
		if !isNumber || !wantNumber {
			return false
		}
		if op == " <= " {
			return have.Cmp(want) <= 0
		}
		return have.Cmp(want) > 0
	}
	panic("the fake cannot evaluate " + expr)
}

// number reads a Number attribute value.
func number(v json.RawMessage) (*big.Rat, bool) {
	var n struct{ N *string }
	if v == nil || json.Unmarshal(v, &n) != nil || n.N == nil {
		return nil, false
	}
	return new(big.Rat).SetString(*n.N)
}

// project keeps the attributes a ProjectionExpression names.
func project(it item, in localRequest) item {
	if in.ProjectionExpression == nil {
		return it
	}
	out := item{}
	for p := range strings.SplitSeq(*in.ProjectionExpression, ",") {
		name := resolveName(strings.TrimSpace(p), in)
		if v, has := it[name]; has {
			out[name] = v
		}
	}
	return out
}

// overlappingPath is an attribute a ProjectionExpression names twice,
// which Local refuses (probed on the pinned image).
func overlappingPath(in localRequest) (string, bool) {
	if in.ProjectionExpression == nil {
		return "", false
	}
	seen := map[string]bool{}
	for p := range strings.SplitSeq(*in.ProjectionExpression, ",") {
		name := resolveName(strings.TrimSpace(p), in)
		if seen[name] {
			return name, true
		}
		seen[name] = true
	}
	return "", false
}

func resolveName(name string, in localRequest) string {
	if resolved, has := in.ExpressionAttributeNames[name]; has {
		return resolved
	}
	return name
}

// items returns the items of table by key, nil for a table it lacks.
func (s *tableStore) items(table string) map[string]item {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tables[table]
	if t == nil {
		return nil
	}
	out := make(map[string]item, len(t.items))
	for k, v := range t.items {
		out[k] = maps.Clone(v)
	}
	return out
}

// tableNames lists the tables the store holds.
func (s *tableStore) tableNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.tables))
}

func ok(v any) reply {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return reply{Status: http.StatusOK, Body: string(b)}
}

func localErr(typ, message string) reply {
	b, err := json.Marshal(map[string]string{"__type": typ, "Message": message})
	if err != nil {
		panic(err)
	}
	return reply{Status: http.StatusBadRequest, Body: string(b)}
}

// runStore runs fn against the service over a fake Local backed by a
// tableStore, with the other services given.
func runStore(t *testing.T, fn func(h *harness, store *tableStore), others ...neighbour) {
	t.Helper()
	store := newTableStore()
	runWith(t, &fakeLocal{answer: store.serve}, func(h *harness) { fn(h, store) }, others...)
}
