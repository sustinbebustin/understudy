//go:build docker

package dynamodb_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/dynamodbapi"
	"github.com/sustinbebustin/understudy/internal/api/dynamodbstreamsapi"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/docker"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/service/dynamodb/ddblocal"
)

// trimCounting is a Local that counts the answers refusing a read as
// trimmed.
type trimCounting struct {
	*ddblocal.Manager
	trimmed atomic.Int64
}

func (l *trimCounting) Transport() http.RoundTripper { return trimCounter{l} }

type trimCounter struct{ l *trimCounting }

func (c trimCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.l.Manager.Transport().RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	if cerr := resp.Body.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if bytes.Contains(body, []byte("TrimmedDataAccessException")) {
		c.l.trimmed.Add(1)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// ageLocal makes every stream record, shard and stream in Local's SQLite
// files under dir by older, which is what by of wall clock does to them:
// Local stamps its tables us, ss and sm with System.currentTimeMillis and
// compares the stamps with now less 24 hours at each read
// (dynamodb-streams.md 8.4). The image carries sqlite3, so the edit runs in
// a container of the image itself, beside the running Local.
func ageLocal(t *testing.T, d *docker.Client, own docker.Ownership, dir string, by time.Duration) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	labels, err := docker.Labels{Ownership: own, Test: true}.Map()
	if err != nil {
		t.Fatal(err)
	}
	// The running Local's image, whichever repository it was pulled from.
	running, err := d.ContainerList(ctx, map[string]string{docker.LabelOwner: own.Owner})
	if err != nil || len(running) != 1 {
		t.Fatalf("Local's container: %d found, %v", len(running), err)
	}
	const script = `set -e
for db in /data/*.db; do for table in us ss sm; do
  sqlite3 -cmd '.timeout 10000' "$db" "update $table set CreationDateTime = CreationDateTime - $AGE_MS"
done; done`
	created, err := d.ContainerCreate(ctx, "understudy-age-"+own.Instance, docker.Config{
		Image: running[0].Image, Entrypoint: []string{"sh", "-c", script}, Labels: labels,
		Env: []string{"AGE_MS=" + strconv.FormatInt(by.Milliseconds(), 10)},
	}, docker.HostConfig{
		NetworkMode: "none", Memory: 256 << 20, MemorySwap: 256 << 20,
		Mounts: []docker.Mount{{Type: "bind", Source: dir, Target: "/data"}},
	}, docker.NetworkingConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.ContainerRemove(ctx, created.ID, docker.RemoveOptions{Force: true, Volumes: true}); err != nil && !docker.IsNotFound(err) {
			t.Errorf("removing the ageing container: %v", err)
		}
	})
	wait, err := d.ContainerWait(ctx, created.ID, docker.WaitNextExit)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ContainerStart(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if code, err := wait.Result(); err != nil || code != 0 {
		t.Fatalf("ageing Local's stream tables: exit %d, %v", code, err)
	}
}

// streamKeys are the ids of the records of table's stream, in order.
func streamKeys(t *testing.T, k *kernel.Kernel, scope aws.Scope, table string) []string {
	t.Helper()
	records := allStreamRecords(t, k, scope, table)
	out := make([]string, len(records))
	for i := range records {
		key, ok := records[i].Dynamodb.Keys["id"].(dynamodbstreamsapi.AttributeValueMemberS)
		if !ok {
			t.Fatalf("record key %#v", records[i].Dynamodb.Keys)
		}
		out[i] = key.Value
	}
	return out
}

// The pinned image refuses the feed's position once its records are a day
// old, and the feed reads past the trim (dynamodb-streams.md 8.4): with
// Local's stream times moved 25 hours back, every later write of three
// streamed tables is in its stream once, a table whose only call makes no
// record can be deleted, and a stream can be disabled. The image has no
// retention or clock setting and no test can wait a day, so the times are
// edited; what only true elapsed time does inside Local is not exercised.
func TestStreamsFeedPastLocalRetentionDocker(t *testing.T) {
	dir := t.TempDir()
	// The image's user, uid 1000, writes the database files.
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // a test directory Local's uid must write
		t.Fatal(err)
	}
	d := engine(t)
	own := ownership(t)
	m, err := ddblocal.New(ddblocal.Config{Docker: d, Network: localNetwork(t, d), Storage: ddblocal.DBPath{Dir: dir}, Labels: docker.Labels{Ownership: own, Test: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Stop(context.WithoutCancel(t.Context())); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	local := &trimCounting{Manager: m}
	k, _ := newStreamsKernel(t, local)
	scope := scopeOf(t, "111111111111", "us-east-1")
	put := func(table, id string) {
		t.Helper()
		mustSend(t, k, scope, dynamodbapi.OpPutItemRaw, `{"TableName":"`+table+`","Item":{"id":{"S":"`+id+`"}}}`)
	}
	tables := []string{"Orders", "Audit", "Locks"}
	for _, table := range tables {
		createStreamed(t, k, scope, table, "")
		put(table, "day1")
	}

	ageLocal(t, d, own, dir, 25*time.Hour)

	// Each table's new record is numbered above its last + 1: the tables
	// share Local's counter.
	for _, id := range []string{"day2-0", "day2-1"} {
		for _, table := range []string{"Audit", "Orders"} {
			put(table, id)
		}
	}
	for _, table := range []string{"Orders", "Audit"} {
		if got, want := streamKeys(t, k, scope, table), []string{"day1", "day2-0", "day2-1"}; !slices.Equal(got, want) {
			t.Errorf("%s's stream holds %v, want %v", table, got, want)
		}
	}
	if n := local.trimmed.Load(); n == 0 {
		t.Error("Local refused no read as trimmed: the ageing changed nothing, or the image no longer trims as dynamodb-streams.md 8.4 records")
	}
	// Locks made no record today: Local holds nothing of it under 24 hours
	// old, and refuses TRIM_HORIZON too.
	before := local.trimmed.Load()
	if resp, aerr := send(t, k, scope, dynamodbapi.OpPutItemRaw, `{"TableName":"Locks","Item":{"id":{"S":"day1"}},"ConditionExpression":"attribute_not_exists(id)"}`); aerr != nil || resp.Status != http.StatusBadRequest {
		t.Fatalf("conditional PutItem = %d %s %v, want Local's 400", resp.Status, resp.Body, errText(aerr))
	}
	if n := local.trimmed.Load() - before; n != 2 {
		t.Errorf("Local refused %d reads of the quiet table as trimmed, want 2: its saved position, then TRIM_HORIZON", n)
	}
	mustSend(t, k, scope, dynamodbapi.OpDeleteTableRaw, `{"TableName":"Locks"}`)
	mustSend(t, k, scope, dynamodbapi.OpUpdateTableRaw, `{"TableName":"Orders","StreamSpecification":{"StreamEnabled":false}}`)
	mustSend(t, k, scope, dynamodbapi.OpDeleteTableRaw, `{"TableName":"Audit"}`)
}
