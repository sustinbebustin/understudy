package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/auth"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/ref"
	"github.com/sustinbebustin/understudy/internal/server"
)

// The stress tests run a whole server and drive it over HTTP from many
// goroutines while the admin API saves snapshots, resets state or the
// server shuts down, under the race detector. Each checks a conservation
// law over what the clients saw, that no call answers a server error and
// that the server logs no error. They are sized to stay fast under -race;
// CONTRIBUTING.md (Test layers) has the command that repeats them to look
// for rare schedules.

// logBuffer collects a server's log for a stress test to check.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// errors returns the log lines at level ERROR.
func (l *logBuffer) errors() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for line := range strings.SplitSeq(l.buf.String(), "\n") {
		if strings.Contains(line, "level=ERROR") {
			out = append(out, line)
		}
	}
	return out
}

// stressClient makes AWS calls to one server from any goroutine. A call
// never fails the test itself: it returns the status and body, or the
// transport's error, for the caller to judge.
type stressClient struct {
	endpoint string
	http     *http.Client
}

func newStressClient(t *testing.T, endpoint string) *stressClient {
	t.Helper()
	tr := &http.Transport{MaxIdleConnsPerHost: 64}
	t.Cleanup(tr.CloseIdleConnections)
	return &stressClient{endpoint: endpoint, http: &http.Client{Transport: tr}}
}

func (c *stressClient) do(ctx context.Context, service, contentType, target, body string) (status int, answer string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/", strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", contentType)
	if target != "" {
		req.Header.Set("X-Amz-Target", target)
	}
	auth.Sign(req, []byte(body), auth.Signer{AccessKeyID: "test", SecretAccessKey: "test", Region: aws.DefaultRegion(), Service: service}, time.Now())
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(data), nil
}

// sqs sends one awsJson1.0 SQS call.
func (c *stressClient) sqs(ctx context.Context, op string, in any) (status int, answer string, err error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, "", err
	}
	return c.do(ctx, "sqs", "application/x-amz-json-1.0", "AmazonSQS."+op, string(body))
}

// sns sends one awsQuery SNS call.
func (c *stressClient) sns(ctx context.Context, form url.Values) (status int, answer string, err error) {
	form.Set("Version", "2010-03-31")
	return c.do(ctx, "sns", "application/x-www-form-urlencoded", "", form.Encode())
}

// must runs a setup call that has to succeed.
func must(t *testing.T, status int, body string, err error) string {
	t.Helper()
	if err != nil || status != http.StatusOK {
		t.Fatalf("setup call = %d %s, %v", status, body, err)
	}
	return body
}

type stressMessage struct {
	MessageID     string `json:"MessageId"`
	ReceiptHandle string `json:"ReceiptHandle"`
	Body          string `json:"Body"`
}

// drain receives every message of the queue at queueURL, hiding each for
// 600 s so none is received twice by the drain, and returns how many times
// each body arrived.
func (c *stressClient) drain(t *testing.T, queueURL string) map[string]int {
	t.Helper()
	got := map[string]int{}
	for {
		status, body, err := c.sqs(t.Context(), "ReceiveMessage", map[string]any{"QueueUrl": queueURL, "MaxNumberOfMessages": 10, "VisibilityTimeout": 600})
		if err != nil || status != http.StatusOK {
			t.Fatalf("ReceiveMessage(%s) = %d %s, %v", queueURL, status, body, err)
		}
		var out struct{ Messages []stressMessage }
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("ReceiveMessage(%s) body %q: %v", queueURL, body, err)
		}
		if len(out.Messages) == 0 {
			return got
		}
		for _, m := range out.Messages {
			got[m.Body]++
		}
	}
}

var stressSubscriptionARN = regexp.MustCompile(`<SubscriptionArn>([^<]+)</SubscriptionArn>`)

const stressQueueARN = "arn:aws:sqs:us-east-1:000000000000:"

func (c *stressClient) subscribe(ctx context.Context, topic, queue string) (arn string, status int, body string, err error) {
	status, body, err = c.sns(ctx, url.Values{
		"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {stressQueueARN + queue}, "ReturnSubscriptionArn": {"true"},
		"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"},
	})
	if m := stressSubscriptionARN.FindStringSubmatch(body); m != nil {
		arn = m[1]
	}
	return arn, status, body, err
}

// An SNS topic fanning out to SQS queues delivers every message published
// to every queue subscribed throughout, exactly once, while publishers run
// concurrently, other queues subscribe and unsubscribe, snapshots are
// saved and a client follows the journal. A queue that came and went
// receives only published messages, each at most once.
func TestStressFanOutUnderSnapshotsAndSubscriptionChurn(t *testing.T) {
	const queues, churners, publishers, perPublisher = 4, 2, 4, 40
	const total = publishers * perPublisher
	// Each publisher sends two tens of its messages as PublishBatch calls
	// and the rest as Publish calls.
	const singles = publishers * (perPublisher - 20)
	logs := &logBuffer{}
	r := launch(t, server.Config{LogOutput: logs})
	c := newStressClient(t, r.endpoint)
	adm, err := admin.New(r.endpoint, admin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	queueURL := func(name string) string { return r.endpoint + "/000000000000/" + name }
	status, body, err := c.sns(ctx, url.Values{"Action": {"CreateTopic"}, "Name": {"fan"}})
	topic := element(t, must(t, status, body, err), "TopicArn")
	page, err := adm.JournalEvents(ctx, admin.JournalQuery{Operation: "sns.CreateTopic"})
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("the journal's CreateTopic calls = %+v, %v; want one", page, err)
	}
	created := page.Events[0].ID
	for i := range queues + churners {
		name := "q" + strconv.Itoa(i)
		status, body, err := c.sqs(ctx, "CreateQueue", map[string]any{"QueueName": name})
		must(t, status, body, err)
		if i < queues {
			_, status, body, err := c.subscribe(ctx, topic, name)
			must(t, status, body, err)
		}
	}

	var serverErrors atomic.Int64
	// answered counts a 5xx answer and reports whether the call succeeded.
	answered := func(what string, status int, body string, err error) bool {
		switch {
		case err != nil:
			t.Errorf("%s: %v", what, err)
		case status >= 500:
			serverErrors.Add(1)
			t.Errorf("%s = %d %s", what, status, body)
		case status != http.StatusOK:
			t.Errorf("%s = %d %s", what, status, body)
		default:
			return true
		}
		return false
	}
	var publishing, background sync.WaitGroup
	done := make(chan struct{})
	for p := range publishers {
		publishing.Go(func() {
			for i := 0; i < perPublisher; {
				if i%20 == 10 {
					form := url.Values{"Action": {"PublishBatch"}, "TopicArn": {topic}}
					for k := range 10 {
						n := strconv.Itoa(k + 1)
						form.Set("PublishBatchRequestEntries.member."+n+".Id", n)
						form.Set("PublishBatchRequestEntries.member."+n+".Message", "p"+strconv.Itoa(p)+"-"+strconv.Itoa(i+k))
					}
					status, body, err := c.sns(ctx, form)
					if answered("PublishBatch", status, body, err) && strings.Contains(body, "<Failed><member>") {
						t.Errorf("PublishBatch failed entries: %s", body)
					}
					i += 10
					continue
				}
				status, body, err := c.sns(ctx, url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"p" + strconv.Itoa(p) + "-" + strconv.Itoa(i)}})
				answered("Publish", status, body, err)
				i++
			}
		})
	}
	for k := range churners {
		background.Go(func() {
			name := "q" + strconv.Itoa(queues+k)
			for {
				select {
				case <-done:
					return
				default:
				}
				arn, status, body, err := c.subscribe(ctx, topic, name)
				if !answered("Subscribe", status, body, err) {
					return
				}
				status, body, err = c.sns(ctx, url.Values{"Action": {"Unsubscribe"}, "SubscriptionArn": {arn}})
				if !answered("Unsubscribe", status, body, err) {
					return
				}
			}
		})
	}
	var snapshots atomic.Int64
	background.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			if _, err := adm.SaveSnapshot(ctx, io.Discard, admin.SaveOptions{IncludeJournal: snapshots.Load()%2 == 0}); err != nil {
				t.Errorf("SaveSnapshot under traffic: %v", err)
				return
			}
			snapshots.Add(1)
		}
	})
	// A stream resumed after an event replays what was recorded since and
	// continues live, losing and repeating nothing (journal.Stream), so the
	// follower sees each Publish call once, as it ends, whenever it joins.
	followCtx, stopFollowing := context.WithCancel(ctx)
	defer stopFollowing()
	followed := make(chan struct{})
	background.Go(func() {
		defer close(followed)
		seen := map[uint64]bool{}
		gaps := 0
		for e, err := range adm.JournalStream(followCtx, admin.JournalQuery{Operation: "sns.Publish"}, created) {
			if err != nil {
				if followCtx.Err() == nil {
					t.Errorf("JournalStream: %v", err)
				}
				return
			}
			if e.Kind == "gap" {
				gaps++
				continue
			}
			if seen[e.ID] {
				t.Errorf("the journal stream sent event %d twice", e.ID)
			}
			seen[e.ID] = true
			if len(seen) == singles {
				break
			}
		}
		if gaps == 0 && len(seen) != singles {
			t.Errorf("the journal stream carried %d Publish calls without a gap, want the %d made", len(seen), singles)
		}
	})
	publishing.Wait()
	close(done)
	if _, err := adm.Settle(ctx, 30*time.Second); err != nil {
		t.Errorf("Settle: %v", err)
	}
	select {
	case <-followed:
	case <-time.After(waitTimeout):
		t.Errorf("the journal stream had not carried every Publish call %s after the last one ended", waitTimeout)
		stopFollowing()
	}
	background.Wait()

	want := map[string]bool{}
	for p := range publishers {
		for i := range perPublisher {
			want["p"+strconv.Itoa(p)+"-"+strconv.Itoa(i)] = true
		}
	}
	for i := range queues + churners {
		name := "q" + strconv.Itoa(i)
		got := c.drain(t, queueURL(name))
		for b, n := range got {
			if !want[b] || n != 1 {
				t.Errorf("%s received %q %d times; want only published messages, once each", name, b, n)
			}
		}
		if i < queues && len(got) != total {
			t.Errorf("%s received %d distinct messages of the %d published while it was subscribed", name, len(got), total)
		}
	}
	if snapshots.Load() == 0 {
		t.Error("no snapshot was saved under traffic")
	}
	if err := r.stop(); err != nil {
		t.Errorf("Serve = %v, want a clean shutdown", err)
	}
	if lines := logs.errors(); len(lines) > 0 || serverErrors.Load() > 0 {
		t.Errorf("%d calls answered a server error and the server logged %d errors:\n%s", serverErrors.Load(), len(lines), strings.Join(lines, "\n"))
	}
}

// Reset under traffic: half the clients keep creating a queue and sending
// to it, the other half receive from the same queues with long polls and
// delete, while the admin API resets the state again and again. Every call
// is answered, with success or a client error such as NonExistentQueue,
// never a server error; a message sent before a reset began is never
// received after that reset was answered; a queue no client touches,
// created with a message before each reset, is gone after it; and the
// server shuts down cleanly with nothing logged at ERROR. The senders
// outpace the receivers, so a reset always finds messages waiting.
func TestStressResetUnderTraffic(t *testing.T) {
	const workers, resets = 8, 12
	logs := &logBuffer{}
	r := launch(t, server.Config{LogOutput: logs})
	c := newStressClient(t, r.endpoint)
	adm, err := admin.New(r.endpoint, admin.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// started and finished count the resets begun and the resets answered.
	// sentBefore maps a message's body to the resets begun when its send
	// was answered: the message was in its queue before the next one began.
	var (
		started, finished, ok, refused atomic.Int64
		mu                             sync.Mutex
		sentBefore                     = map[string]int64{}
	)
	check := func(what string, status int, body string, err error) bool {
		switch {
		case err != nil:
			t.Errorf("%s: %v", what, err)
		case status >= 500:
			t.Errorf("%s = %d %s", what, status, body)
		case status == http.StatusOK:
			ok.Add(1)
			return true
		default:
			refused.Add(1)
		}
		return false
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			name := "w" + strconv.Itoa(w%(workers/2))
			queueURL := r.endpoint + "/000000000000/" + name
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				if w < workers/2 {
					status, body, err := c.sqs(ctx, "CreateQueue", map[string]any{"QueueName": name})
					check("CreateQueue", status, body, err)
					sent := strconv.Itoa(w) + "-" + strconv.Itoa(i)
					status, body, err = c.sqs(ctx, "SendMessage", map[string]any{"QueueUrl": queueURL, "MessageBody": sent})
					if check("SendMessage", status, body, err) {
						mu.Lock()
						sentBefore[sent] = started.Load()
						mu.Unlock()
					}
					continue
				}
				// Every reset counted here was answered before the receive.
				reset := finished.Load()
				status, body, err := c.sqs(ctx, "ReceiveMessage", map[string]any{"QueueUrl": queueURL, "MaxNumberOfMessages": 10, "WaitTimeSeconds": w % 2})
				if !check("ReceiveMessage", status, body, err) {
					continue
				}
				var out struct{ Messages []stressMessage }
				if err := json.Unmarshal([]byte(body), &out); err != nil {
					t.Errorf("ReceiveMessage body %q: %v", body, err)
					continue
				}
				for _, m := range out.Messages {
					// A send not yet recorded was answered after this
					// receive began, so no reset separates the two.
					mu.Lock()
					before, recorded := sentBefore[m.Body]
					mu.Unlock()
					if recorded && before < reset {
						t.Errorf("received %s, sent before reset %d began, after reset %d was answered", m.Body, before+1, reset)
					}
					status, body, err := c.sqs(ctx, "DeleteMessage", map[string]any{"QueueUrl": queueURL, "ReceiptHandle": m.ReceiptHandle})
					check("DeleteMessage", status, body, err)
				}
			}
		})
	}
	keptURL := r.endpoint + "/000000000000/kept"
	for n := range resets {
		time.Sleep(20 * time.Millisecond)
		status, body, err := c.sqs(ctx, "CreateQueue", map[string]any{"QueueName": "kept"})
		must(t, status, body, err)
		status, body, err = c.sqs(ctx, "SendMessage", map[string]any{"QueueUrl": keptURL, "MessageBody": "before reset " + strconv.Itoa(n+1)})
		must(t, status, body, err)
		started.Add(1)
		if _, err := adm.Reset(ctx, admin.ResetRequest{}); err != nil {
			t.Errorf("Reset under traffic: %v", err)
		}
		finished.Add(1)
		status, body, err = c.sqs(ctx, "ReceiveMessage", map[string]any{"QueueUrl": keptURL})
		if err != nil || status != http.StatusBadRequest || !strings.Contains(body, "QueueDoesNotExist") {
			t.Errorf("after reset %d a receive from the queue created before it = %d %s, %v; want QueueDoesNotExist", n+1, status, body, err)
		}
	}
	close(done)
	wg.Wait()
	if ok.Load() == 0 {
		t.Errorf("no call succeeded between resets (%d were refused)", refused.Load())
	}
	if _, err := adm.Settle(ctx, 30*time.Second); err != nil {
		t.Errorf("Settle: %v", err)
	}
	if err := r.stop(); err != nil {
		t.Errorf("Serve = %v, want a clean shutdown", err)
	}
	if lines := logs.errors(); len(lines) > 0 {
		t.Errorf("the server logged %d errors:\n%s", len(lines), strings.Join(lines, "\n"))
	}
}

// pendingReceives counts the ReceiveMessage calls on the queue at queueURL
// that have begun and not ended: its parked long polls. Journal streams
// carry only ended calls, so this reads the journal's query; the journal
// learns the resources a call touched when it ends (journal.End), so a
// pending call is told by its input.
func pendingReceives(j *journal.Journal, queueURL string) int {
	want, err := json.Marshal(queueURL)
	if err != nil {
		return 0
	}
	page := j.Query(journal.Filter{Operation: ref.OperationID{Service: "sqs", Name: "ReceiveMessage"}, Outcome: journal.ResultPending})
	n := 0
	for i := range page.Events {
		if call, ok := page.Events[i].Detail.(journal.APICall); ok && bytes.Contains(call.Input.JSON(), want) {
			n++
		}
	}
	return n
}

// Shutdown with requests in flight: clients send, long-poll and publish
// through a topic while the server stops, and others sit in 20 s long polls
// on a queue nothing sends to. Until shutdown is asked for every call is
// answered. Then Serve returns cleanly and soon, having ended the parked
// polls instead of waiting out its grace period for them, every client
// call ends, with an answer or a closed connection, and the server leaves
// no goroutine behind.
func TestStressShutdownUnderTraffic(t *testing.T) {
	const workers, idlers = 12, 4
	before := runtime.NumGoroutine()
	logs := &logBuffer{}
	r := launch(t, server.Config{LogOutput: logs})
	c := newStressClient(t, r.endpoint)
	ctx := t.Context()
	status, body, err := c.sns(ctx, url.Values{"Action": {"CreateTopic"}, "Name": {"fan"}})
	topic := element(t, must(t, status, body, err), "TopicArn")
	for i := range 4 {
		name := "q" + strconv.Itoa(i)
		status, body, err := c.sqs(ctx, "CreateQueue", map[string]any{"QueueName": name})
		must(t, status, body, err)
		_, status, body, err = c.subscribe(ctx, topic, name)
		must(t, status, body, err)
	}
	status, body, err = c.sqs(ctx, "CreateQueue", map[string]any{"QueueName": "idle"})
	must(t, status, body, err)
	var calls, serverErrors atomic.Int64
	var wg sync.WaitGroup
	// stopping is set just before shutdown is asked for, so a call that
	// failed while it was unset failed on a server that was meant to answer.
	// The deferred set covers the stop a failed test leaves to its cleanup.
	var stopping atomic.Bool
	defer stopping.Store(true)
	idleURL := r.endpoint + "/000000000000/idle"
	for w := range workers + idlers {
		wg.Go(func() {
			queueURL := r.endpoint + "/000000000000/q" + strconv.Itoa(w%4)
			for i := 0; ; i++ {
				var status int
				var body string
				var err error
				switch {
				case w >= workers:
					status, body, err = c.sqs(ctx, "ReceiveMessage", map[string]any{"QueueUrl": idleURL, "WaitTimeSeconds": 20})
				case w%3 == 0:
					status, body, err = c.sns(ctx, url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {strconv.Itoa(i)}})
				case w%3 == 1:
					status, body, err = c.sqs(ctx, "ReceiveMessage", map[string]any{"QueueUrl": queueURL, "MaxNumberOfMessages": 10, "WaitTimeSeconds": 20})
				default:
					status, body, err = c.sqs(ctx, "SendMessage", map[string]any{"QueueUrl": queueURL, "MessageBody": strconv.Itoa(i), "DelaySeconds": i % 2})
				}
				calls.Add(1)
				if err != nil {
					if !stopping.Load() {
						t.Errorf("a call failed before shutdown began: %v", err)
					}
					// Otherwise the server is going or gone: the connection
					// closed under the call, or was refused.
					return
				}
				if status >= 500 {
					serverErrors.Add(1)
					t.Errorf("call = %d %s", status, body)
				}
			}
		})
	}
	// Let traffic build and the idle queue's polls park, then stop under
	// both.
	waitFor(t, r, "traffic and the parked long polls", func() bool {
		return calls.Load() >= 500 && pendingReceives(r.srv.Journal(), idleURL) == idlers
	})
	began := time.Now()
	stopping.Store(true)
	stopErr := make(chan error, 1)
	go func() { stopErr <- r.stop() }()
	select {
	case err := <-stopErr:
		if err != nil {
			t.Errorf("Serve = %v, want a clean shutdown", err)
		}
	case <-time.After(waitTimeout):
		t.Fatalf("Serve had not returned %s after shutdown began under traffic", waitTimeout)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("shutdown took %s under traffic", took)
	}
	workersDone := make(chan struct{})
	go func() { wg.Wait(); close(workersDone) }()
	select {
	case <-workersDone:
	case <-time.After(waitTimeout):
		t.Fatalf("client calls were still open %s after the server stopped", waitTimeout)
	}
	c.http.CloseIdleConnections()
	if err := r.srv.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	// Goroutines end shortly after the listener and the kernel stop.
	deadline := time.Now().Add(waitTimeout)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+2 {
		buf := make([]byte, 1<<20)
		t.Errorf("%d goroutines run after shutdown, %d before the server started:\n%s", n, before, buf[:runtime.Stack(buf, true)])
	}
	if lines := logs.errors(); len(lines) > 0 || serverErrors.Load() > 0 {
		t.Errorf("%d calls answered a server error and the server logged %d errors:\n%s", serverErrors.Load(), len(lines), strings.Join(lines, "\n"))
	}
}
