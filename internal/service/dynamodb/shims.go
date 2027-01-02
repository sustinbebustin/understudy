package dynamodb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/protocol/awsjson"
	"github.com/sustinbebustin/understudy/internal/protocol/smithy"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// creation is the record of the table a CreateTable in creates, after
// refusing what AWS refuses and Local accepts: tags past AWS's limits
// (checkTags) and a KMS key KMS does not find (encryption).
func (s *Service) creation(ctx context.Context, c *kernel.Call, in *dynamodbapi.CreateTableInput) (Table, *awserr.Error) {
	if err := checkTags(nil, in.Tags); err != nil {
		return Table{}, err
	}
	var sse *SSE
	if enablesSSE(in.SSESpecification) {
		var err *awserr.Error
		if sse, err = s.encryption(ctx, c, in.SSESpecification.KMSMasterKeyId); err != nil {
			return Table{}, err
		}
	}
	return newTable(c, in, sse), nil
}

// recorded returns the shim's record of the table name in c's scope. A
// table Local holds that the shim never saw created (one Local kept under
// --persist without the archive, created after the last checkpoint before
// a crash) is adopted: its record is built from Local's description, with
// Local's CreationDateTime and on-demand maximums and a TableId derived
// from the table's path, so the shim operations answer for it as for any
// table. missing is the answer when neither holds it, and when the scope
// holds only a case twin, which Local would describe in its place.
func (s *Service) recorded(ctx context.Context, c *kernel.Call, name string, missing *awserr.Error) (Table, *awserr.Error) {
	if t, ok := s.lookup(c.Scope(), name); ok {
		return t, nil
	}
	if cell, ok := s.cells.Lookup(c.Scope()); ok && store.Read(cell, func(st *State) bool { return st.onlyTwinOf(name) }) {
		return Table{}, missing
	}
	resp, err := s.describeRaw(ctx, c, name)
	if err != nil {
		return Table{}, err
	}
	var out dynamodbapi.DescribeTableOutput
	if derr := decodeAnswer(dynamodbapi.OpDescribeTableRaw.Descriptor(), resp, &out); derr != nil {
		if le, ok := errors.AsType[*LocalError](derr); ok {
			switch {
			case le.is("ResourceNotFoundException"):
				return Table{}, missing
			case le.Status == http.StatusBadRequest && le.is("ValidationException"):
				// A name outside AWS's naming rules, which the model's
				// TableArn constraint lets through: the client's mistake,
				// refused in Local's words as AWS refuses it.
				return Table{}, dynamodbapi.ErrValidationException(le.Message)
			}
		}
		return Table{}, awserr.Internalf(fmt.Errorf("asking DynamoDB Local whether it holds table %s, which the shim does not record: %w", name, derr))
	}
	if out.Table == nil || out.Table.TableName == nil || *out.Table.TableName != name {
		return Table{}, missing
	}
	k := tableKey{scope: c.Scope(), table: name}
	adopted := Table{ID: adoptedID(k)}
	if out.Table.CreationDateTime != nil {
		adopted.Created = clock.FromWire(*out.Table.CreationDateTime)
	}
	adopted.Billing = adoptedBilling(out.Table.BillingModeSummary, adopted.Created)
	adopted.Maximums = capped(nil, out.Table.OnDemandThroughput)
	return kernel.Write(c, s.cells, c.Scope(), func(st *State, _ clock.Instant, tx *kernel.Tx) (Table, *awserr.Error) {
		if t, ok := st.Tables[name]; ok {
			tx.Unchanged()
			return t.clone(), nil
		}
		st.Tables[name] = adopted
		return adopted.clone(), nil
	})
}

// shimOnly reports whether an UpdateTable changes nothing but what the shim
// owns: SSESpecification, TableClass and WarmThroughput, which Local
// refuses alone with "Nothing to update" (dynamodb-local.md 4.2). Every
// other member of UpdateTableInput is listed, so a member the model adds
// later is forwarded.
func shimOnly(in *dynamodbapi.UpdateTableInput) bool {
	owned := in.SSESpecification != nil || in.TableClass != nil || in.WarmThroughput != nil
	others := len(in.AttributeDefinitions) > 0 || in.BillingMode != nil || in.ProvisionedThroughput != nil ||
		len(in.GlobalSecondaryIndexUpdates) > 0 || in.StreamSpecification != nil || len(in.ReplicaUpdates) > 0 ||
		in.DeletionProtectionEnabled != nil || in.MultiRegionConsistency != nil || len(in.GlobalTableWitnessUpdates) > 0 ||
		in.OnDemandThroughput != nil || in.GlobalTableSettingsReplicationMode != nil || len(in.VectorIndexUpdates) > 0
	return owned && !others
}

// checkStreamChange refuses an UpdateTable stream change whose view type
// contradicts StreamEnabled, in AWS's words and before the table's stream
// is looked at: AWS answered these on a table with a stream and on one
// without (aws-recorded, dynamodb-streams.md 5.1:
// testdata/parity/dynamodb/DDBS-06/03-enable-without-view-type.json,
// 05-disable-with-view-type.json), where Local checks the stream first.
func checkStreamChange(spec *dynamodbapi.StreamSpecification) *awserr.Error {
	switch {
	case spec == nil:
	case spec.StreamEnabled && spec.StreamViewType == nil:
		return dynamodbapi.ErrValidationException("One or more parameter values were invalid: If stream is being enabled then UpdateViewType is required")
	case !spec.StreamEnabled && spec.StreamViewType != nil:
		return dynamodbapi.ErrValidationException("One or more parameter values were invalid: If stream is being disabled, then UpdateViewType must not be specified")
	}
	return nil
}

// updateTable applies an UpdateTable. Local holds the table's schema and
// throughput, the shim the members it owns: an update of only those is
// answered here with Local's description, which Local would refuse; any
// other update is forwarded, as the client sent it but for the one case of
// forwardUpdate, and the shim's members it carries are recorded once Local
// accepts it. A table Local holds that the shim does not record is adopted
// first (recorded), so an update of only the shim's members succeeds on it
// too. Either answer says UPDATING, as AWS's does while the update runs,
// where Local's says ACTIVE; DescribeTable then reports Local's ACTIVE,
// which the waiters accept.
func (s *Service) updateTable(ctx context.Context, c *kernel.Call, in *dynamodbapi.UpdateTableInput, w kernel.Wire) (kernel.RawResponse, *awserr.Error) {
	name := tableName(in.TableName)
	a := tableAnswer(in.TableName)
	if err := preForward(c); err != nil {
		return kernel.RawResponse{}, err
	}
	if err := checkStreamChange(in.StreamSpecification); err != nil {
		return kernel.RawResponse{}, err
	}
	if err := inScope(c.Scope(), []string{in.TableName}, a); err != nil {
		return kernel.RawResponse{}, err
	}
	current, err := s.recorded(ctx, c, name, dynamodbapi.ErrResourceNotFoundException(awsNotFound(a.table)))
	if err != nil {
		return kernel.RawResponse{}, err
	}
	var sse *SSE
	if sseChangeOf(in.SSESpecification) == sseKMS {
		if sse, err = s.encryption(ctx, c, in.SSESpecification.KMSMasterKeyId); err != nil {
			return kernel.RawResponse{}, err
		}
	}
	if current, err = s.maximumsKept(ctx, c, in, current); err != nil {
		return kernel.RawResponse{}, err
	}
	// The answer and the record carry the same instant, c's admission, so
	// the UpdateTable answer and the next DescribeTable agree, apart from
	// the increase AWS stamps on a billing switch's answer alone.
	next := current.updated(in, c.Admitted(), sse).switchAnswered(current.Billing, c.Admitted())
	a.shim = &shimmed{table: &next, of: updateAnswer, stream: s.latestStream(c.Scope(), name)}
	change := streamChangeOf(in.StreamSpecification)
	var minted Stream
	if e, ok := change.(streamEnabled); ok {
		minted = s.mint(c.Scope(), name, e.viewType, c.Admitted())
		a.shim.stream = minted.members(c.Scope())
		a.shim.seen = &localStreamSeen{}
	}
	if _, disabling := change.(streamDisabled); disabling {
		release, cerr := s.closingStream(ctx, c, name)
		if cerr != nil {
			return kernel.RawResponse{}, cerr
		}
		defer release()
	}
	var resp kernel.RawResponse
	if shimOnly(in) {
		a.shim.under = "TableDescription"
		resp, err = s.describeLocally(ctx, c, in.TableName, a)
	} else {
		resp, err = s.forwardUpdate(ctx, c, current.Billing, in, w, a)
	}
	if err != nil || resp.Status != http.StatusOK {
		return resp, err
	}
	_, err = kernel.Write(c, s.cells, c.Scope(), func(st *State, _ clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		t, ok := st.Tables[name]
		if !ok {
			return struct{}{}, dynamodbapi.ErrResourceNotFoundException(awsNotFound(name))
		}
		st.Tables[name] = t.updated(in, c.Admitted(), sse)
		switch change.(type) {
		case streamEnabled:
			minted.adopt(a.shim.seen)
			st.Streams = append(st.Streams, minted)
		case streamDisabled:
			wakeAll(tx, st.disableStream(c.Scope(), name, c.Admitted()))
		case streamKept:
		}
		return struct{}{}, nil
	})
	return resp, err
}

// forwardUpdate forwards in, an UpdateTable of a table billed as current
// says, as the client sent it, but for one case: an update that takes an
// on-demand table back to PROVISIONED goes without the index updates that
// repeat the capacity Local still stores for the index. Local keeps an
// index's capacity while the table is on-demand and refuses the whole
// request, "The requested throughput value equals the current value", when
// it is given again; left out, the index comes back at that capacity. AWS
// describes the capacity as 0 meanwhile, so there such an update repeats
// nothing (dynamodb-local.md 6.2).
//
// This is the one exception to ADR 0014's byte-exact passthrough: the
// request is encoded anew (Synthesized) without those updates. With none to
// leave out the client's bytes go as they came. WarmThroughput and
// OnDemandThroughput in an update left out are members Local ignores beside
// a capacity; the caller records in, the request the client made.
func (s *Service) forwardUpdate(ctx context.Context, c *kernel.Call, current Billing, in *dynamodbapi.UpdateTableInput, w kernel.Wire, a answer) (kernel.RawResponse, *awserr.Error) {
	tables := []string{in.TableName}
	_, onDemand := current.(OnDemand)
	if !onDemand || in.BillingMode == nil || *in.BillingMode != dynamodbapi.BillingModeProvisioned || len(in.GlobalSecondaryIndexUpdates) == 0 {
		return s.forward(ctx, c, in, w, a, tables)
	}
	stored, err := s.storedIndexCapacity(ctx, c, in.TableName)
	if err != nil {
		return kernel.RawResponse{}, err
	}
	kept := withoutRepeats(in.GlobalSecondaryIndexUpdates, stored)
	if len(kept) == len(in.GlobalSecondaryIndexUpdates) {
		return s.forward(ctx, c, in, w, a, tables)
	}
	changed := *in
	changed.GlobalSecondaryIndexUpdates = kept
	return s.forward(ctx, c, &changed, kernel.Synthesized{}, a, tables)
}

// indexCapacity is a global secondary index's provisioned capacity.
type indexCapacity struct{ reads, writes int64 }

// storedIndexCapacity is the capacity Local's own description gives each
// index of table, whatever the table's billing mode; none when Local
// refuses to describe the table, whose update it then refuses itself.
func (s *Service) storedIndexCapacity(ctx context.Context, c *kernel.Call, table string) (map[string]indexCapacity, *awserr.Error) {
	resp, err := s.describeRaw(ctx, c, table)
	if err != nil {
		return nil, err
	}
	var out dynamodbapi.DescribeTableOutput
	if derr := decodeAnswer(dynamodbapi.OpDescribeTableRaw.Descriptor(), resp, &out); derr != nil {
		if _, refused := errors.AsType[*LocalError](derr); refused {
			return nil, nil
		}
		return nil, awserr.Internalf(fmt.Errorf("asking DynamoDB Local which index capacity it stores for table %s: %w", table, derr))
	}
	if out.Table == nil {
		return nil, nil
	}
	stored := map[string]indexCapacity{}
	for _, index := range out.Table.GlobalSecondaryIndexes {
		pt := index.ProvisionedThroughput
		if index.IndexName != nil && pt != nil && pt.ReadCapacityUnits != nil && pt.WriteCapacityUnits != nil {
			stored[*index.IndexName] = indexCapacity{reads: *pt.ReadCapacityUnits, writes: *pt.WriteCapacityUnits}
		}
	}
	return stored, nil
}

// withoutRepeats is updates without each one that gives an index the
// capacity stored has for it. An index that updates name more than once
// keeps them all: Local refuses that request, as it should.
func withoutRepeats(updates []dynamodbapi.GlobalSecondaryIndexUpdate, stored map[string]indexCapacity) []dynamodbapi.GlobalSecondaryIndexUpdate {
	named := map[string]int{}
	for _, u := range updates {
		switch {
		case u.Update != nil:
			named[u.Update.IndexName]++
		case u.Create != nil:
			named[u.Create.IndexName]++
		case u.Delete != nil:
			named[u.Delete.IndexName]++
		}
	}
	var kept []dynamodbapi.GlobalSecondaryIndexUpdate
	for _, u := range updates {
		if u.Update != nil && u.Update.ProvisionedThroughput != nil && named[u.Update.IndexName] == 1 {
			asked := indexCapacity{reads: u.Update.ProvisionedThroughput.ReadCapacityUnits, writes: u.Update.ProvisionedThroughput.WriteCapacityUnits}
			if have, ok := stored[u.Update.IndexName]; ok && have == asked {
				continue
			}
		}
		kept = append(kept, u)
	}
	return kept
}

// maximumsKept is current, the record of the table in updates, with the
// table's on-demand maximums, which Local erases when in is forwarded and
// does not name them (dynamodb-local.md 6.1). A record that holds none, as
// one saved before state version 5 does, is given those Local describes
// now, which stays true when Local refuses the update. An update of only
// the shim's members erases nothing and needs none. When Local does not
// describe the table, the update goes on with the record as it is, and the
// maximums Local held are lost.
func (s *Service) maximumsKept(ctx context.Context, c *kernel.Call, in *dynamodbapi.UpdateTableInput, current Table) (Table, *awserr.Error) {
	if _, onDemand := current.Billing.(OnDemand); !onDemand || current.Maximums != nil || shimOnly(in) {
		return current, nil
	}
	name := tableName(in.TableName)
	held, err := s.localMaximums(ctx, c, name)
	if err != nil {
		s.kernel.Log().LogAttrs(ctx, slog.LevelWarn, "reading a table's on-demand maximums from DynamoDB Local before an UpdateTable failed; if the table has any, the update drops them",
			slog.String("table", tableKey{scope: c.Scope(), table: name}.path()), slog.String("error", err.Error()))
		return current, nil
	}
	if held == nil {
		return current, nil
	}
	return s.alter(c, name, dynamodbapi.ErrResourceNotFoundException(awsNotFound(name)), func(t *Table, _ clock.Instant) *awserr.Error {
		if _, onDemand := t.Billing.(OnDemand); onDemand && t.Maximums == nil {
			t.Maximums = held
		}
		return nil
	})
}

// localMaximums are the on-demand maximums Local describes the table name
// with; nil when it describes none.
func (s *Service) localMaximums(ctx context.Context, c *kernel.Call, name string) (*Maximums, error) {
	resp, aerr := s.describeRaw(ctx, c, name)
	if aerr != nil {
		return nil, aerr.AsError()
	}
	var out dynamodbapi.DescribeTableOutput
	if err := decodeAnswer(dynamodbapi.OpDescribeTableRaw.Descriptor(), resp, &out); err != nil {
		return nil, err
	}
	if out.Table == nil {
		return nil, &AnswerError{Op: dynamodbapi.OpDescribeTableRaw.Descriptor().ID, Reason: "it has no Table member"}
	}
	return capped(nil, out.Table.OnDemandThroughput), nil
}

// describeLocally answers c with Local's description of table, completed
// and rewritten as a says. The caller has run the checks a forwarded call
// gets.
func (s *Service) describeLocally(ctx context.Context, c *kernel.Call, table string, a answer) (kernel.RawResponse, *awserr.Error) {
	local, err := s.describeRaw(ctx, c, table)
	if err != nil {
		return kernel.RawResponse{}, err
	}
	return rewrite(c, a, local)
}

// describeRaw sends Local a DescribeTable of table in c's scope and returns
// its answer undecoded.
func (s *Service) describeRaw(ctx context.Context, c *kernel.Call, table string) (kernel.RawResponse, *awserr.Error) {
	describe := dynamodbapi.OpDescribeTableRaw.Descriptor()
	body, err := encodeInput(describe, &dynamodbapi.DescribeTableInput{TableName: table})
	if err != nil {
		return kernel.RawResponse{}, err
	}
	endpoint, err := s.ready(ctx)
	if err != nil {
		return kernel.RawResponse{}, err
	}
	return s.send(ctx, endpoint, exchange{scope: c.Scope(), op: describe.ID, at: c.Admitted()}, body)
}

// alter changes the record of the table name in c's scope with fn, under
// the cell's lock, and returns the record as fn left it; missing is the
// answer when the shim records no such table.
func (s *Service) alter(c *kernel.Call, name string, missing *awserr.Error, fn func(t *Table, now clock.Instant) *awserr.Error) (Table, *awserr.Error) {
	return kernel.Write(c, s.cells, c.Scope(), func(st *State, now clock.Instant, _ *kernel.Tx) (Table, *awserr.Error) {
		t, ok := st.Tables[name]
		if !ok {
			return Table{}, missing
		}
		t = t.clone()
		if err := fn(&t, now); err != nil {
			return Table{}, err
		}
		st.Tables[name] = t
		return t.clone(), nil
	})
}

// answered is the handler of an operation the shims answer from their own
// state: after the checks a forwarded call gets and Local's start, the
// output of fn is the answer, with the x-amz-crc32 header every DynamoDB
// answer carries. Local never sees the call.
func answered[In any](s *Service, fn func(ctx context.Context, c *kernel.Call, in *In) (smithy.Serializable, *awserr.Error)) kernel.RawHandler[In] {
	return func(ctx context.Context, c *kernel.Call, in *In, _ kernel.Wire) (kernel.RawResponse, *awserr.Error) {
		if err := preForward(c); err != nil {
			return kernel.RawResponse{}, err
		}
		if _, err := s.ready(ctx); err != nil {
			return kernel.RawResponse{}, err
		}
		out, err := fn(ctx, c, in)
		if err != nil {
			return kernel.RawResponse{}, err
		}
		resp, err := awsjson.Codec{Version: awsjson.V10}.Encode(c.Op(), string(c.ID()), out, http.StatusOK)
		if err != nil {
			return kernel.RawResponse{}, err
		}
		return rewrite(c, answer{}, kernel.RawResponse{Status: http.StatusOK, Header: resp.Header, Body: resp.Body})
	}
}

// describeContributorInsights answers DISABLED for a table that exists
// (testdata/parity/dynamodb/R04/02-describe-contributor-insights.json), and
// a missing table as DescribeTimeToLive does; that text is inferred for this
// operation. Contributor insights cannot be enabled, so DISABLED is true.
func (s *Service) describeContributorInsights(ctx context.Context, c *kernel.Call, in *dynamodbapi.DescribeContributorInsightsInput) (smithy.Serializable, *awserr.Error) {
	a := tableAnswer(in.TableName)
	if err := inScope(c.Scope(), []string{in.TableName}, a); err != nil {
		return nil, err
	}
	name := tableName(in.TableName)
	if _, err := s.recorded(ctx, c, name, dynamodbapi.ErrResourceNotFoundException(awsNotFound(name))); err != nil {
		return nil, err
	}
	return &dynamodbapi.DescribeContributorInsightsOutput{
		TableName:                 new(name),
		ContributorInsightsStatus: new(dynamodbapi.ContributorInsightsStatusDisabled),
	}, nil
}

// Coverage notes of the operations the shims answer.
const (
	ttlNote = "aws-differs: understudy: an expired item is deleted on the emulator clock as soon as it expires, where AWS deletes within days; " +
		"a second TTL change to a table within an hour of emulator time is refused, as on AWS"
	insightsNote = "contributor insights is never enabled: UpdateContributorInsights is unbound, so a table always answers DISABLED"
	pitrNote     = "point-in-time recovery is recorded and described; no backups are taken, and the restore operations are not implemented"
)

// bindShims binds the operations the shims answer without Local: tags,
// time to live and continuous backups.
func (s *Service) bindShims(b dynamodbapi.Binder) {
	b.TagResourceRaw(answered(s, s.tagResource), notes(streamTagsNote), kernel.WithResourceARN(func(in *dynamodbapi.TagResourceInput) string { return in.ResourceArn }))
	b.UntagResourceRaw(answered(s, s.untagResource), notes(streamTagsNote), kernel.WithResourceARN(func(in *dynamodbapi.UntagResourceInput) string { return in.ResourceArn }))
	b.ListTagsOfResourceRaw(answered(s, s.listTags), notes(streamTagsNote), kernel.WithResourceARN(func(in *dynamodbapi.ListTagsOfResourceInput) string { return in.ResourceArn }))
	b.UpdateTimeToLiveRaw(answered(s, s.updateTimeToLive), registry.Partial{Note: ttlNote},
		tables(named(func(in *dynamodbapi.UpdateTimeToLiveInput) string { return in.TableName })))
	b.DescribeTimeToLiveRaw(answered(s, s.describeTimeToLive), registry.Partial{Note: ttlNote},
		tables(named(func(in *dynamodbapi.DescribeTimeToLiveInput) string { return in.TableName })))
	b.DescribeContributorInsightsRaw(answered(s, s.describeContributorInsights), registry.Partial{Note: insightsNote},
		tables(named(func(in *dynamodbapi.DescribeContributorInsightsInput) string { return in.TableName })),
		onIndex("DescribeContributorInsights", tableThenIndex, func(in *dynamodbapi.DescribeContributorInsightsInput) (string, *string) {
			return in.TableName, in.IndexName
		}))
	b.UpdateContinuousBackupsRaw(answered(s, s.updateContinuousBackups), registry.StoredOnly{Note: pitrNote},
		tables(named(func(in *dynamodbapi.UpdateContinuousBackupsInput) string { return in.TableName })))
	b.DescribeContinuousBackupsRaw(answered(s, s.describeContinuousBackups), registry.StoredOnly{Note: pitrNote},
		tables(named(func(in *dynamodbapi.DescribeContinuousBackupsInput) string { return in.TableName })))
}
