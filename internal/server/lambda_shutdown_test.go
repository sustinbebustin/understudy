package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/admin"
	"github.com/sustinbebustin/understudy/internal/journal"
	"github.com/sustinbebustin/understudy/internal/service/lambda/esm"
)

// Stopping the emulator is not an AWS event, so these tests assert
// understudy's own contract (ADR 0023): work that invokes a Lambda function
// loses to a stop no more than the invocation the stop cut short. What a
// receive costs is AWS's rule: a message received maxReceiveCount times
// goes to the dead-letter queue at the next receive (sqs.md 9.2).

// lambdaREST sends a Lambda REST request and checks its status.
func lambdaREST(t *testing.T, endpoint, method, path, body string, want int, header ...string) {
	t.Helper()
	req := newRequest(t, method, endpoint+path, body)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	if w := signedCall(t, dummy, "lambda", req, body); w.status != want {
		t.Fatalf("%s %s = %d %s", method, path, w.status, w.body)
	}
}

// A stop with a backlog in a mapped queue spends no receive on it: Lambda
// refuses invocations from early in the stop on, and a batch received then
// would be hidden for its visibility timeout or, with maxReceiveCount 1,
// dead-lettered though the function never saw it. Only the batch the stop
// cut short has spent its receive, as at-least-once delivery allows; one
// whose function finished during the stop is deleted.
func TestStopLeavesAMappedBacklogInItsQueue(t *testing.T) {
	const backlog, batch = 20, 5
	for _, tc := range []struct {
		name     string
		finishes bool // the function answers while the stop is held
		spent    int  // messages whose receive the stop cost them
	}{
		{"function finishes", true, 0},
		{"function cut short", false, batch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r, daemon := persistedRun(t, dir)
			idleEnvironment(t, r, daemon)
			createImageFunction(t, r, "f")
			mustSQS(t, r.endpoint, "CreateQueue", `{"QueueName":"dlq"}`)
			mustSQS(t, r.endpoint, "CreateQueue", `{"QueueName":"src","Attributes":{"VisibilityTimeout":"60",`+
				`"RedrivePolicy":"{\"deadLetterTargetArn\":\"arn:aws:sqs:us-east-1:000000000000:dlq\",\"maxReceiveCount\":1}"}}`)
			for i := range backlog {
				mustSQS(t, r.endpoint, "SendMessage", fmt.Sprintf(`{"QueueUrl":"%s/000000000000/src","MessageBody":"m%d"}`, r.endpoint, i))
			}
			lambdaREST(t, r.endpoint, http.MethodPost, "/2015-03-31/event-source-mappings",
				fmt.Sprintf(`{"FunctionName":"f","EventSourceArn":"arn:aws:sqs:us-east-1:000000000000:src","BatchSize":%d}`, batch), http.StatusAccepted)
			f := runtimeOf(t, daemon, 2)
			id := f.next(t)
			if got, want := queueDepth(t, r.endpoint, "src"), depth(backlog-batch, batch); got != want {
				t.Fatalf("queue before the stop = %s, want %s", got, want)
			}

			finish := holdStop(t, r, daemon)
			if tc.finishes {
				// The batch's end arms the poller's next step at once.
				polls := func() int { return timersFired(r.srv.Journal(), "lambda.esm-poll", "") }
				before := polls()
				f.respond(t, id, `null`)
				waitFor(t, r, "poll after the batch", func() bool { return polls() > before })
			}
			finish()

			r, daemon = persistedRun(t, dir)
			r.stopOnCleanup(t)
			waitFor(t, r, "function invoked again or empty queue", func() bool {
				return len(daemon.Created()) > 0 || strings.HasPrefix(queueDepth(t, r.endpoint, "src"), "0 ")
			})
			// The restarted poller has its first batch by now, if any was left.
			if got, want := queueDepth(t, r.endpoint, "src"), depth(backlog-2*batch, tc.spent+batch); got != want {
				t.Fatalf("queue after the restart = %s visible and in flight, want %s: the %d messages the stop cut short and the restarted poller's first batch", got, want, tc.spent)
			}
			f = runtimeOf(t, daemon, 1)
			for range (backlog - batch) / batch {
				id, event := f.nextEvent(t)
				var ev struct{ Records []esm.Record }
				if err := json.Unmarshal(event, &ev); err != nil {
					t.Fatal(err)
				}
				if len(ev.Records) != batch {
					t.Errorf("a batch after the restart has %d messages, want %d", len(ev.Records), batch)
				}
				for i := range ev.Records {
					if n := ev.Records[i].Attributes["ApproximateReceiveCount"]; n != "1" {
						t.Errorf("message %s was received %s times, want once", ev.Records[i].Body, n)
					}
				}
				f.respond(t, id, `null`)
			}
			c, err := admin.New(r.endpoint, admin.Options{})
			if err != nil {
				t.Fatal(err)
			}
			settle := func() {
				t.Helper()
				if _, err := c.Settle(t.Context(), waitTimeout); err != nil {
					t.Fatal(err)
				}
			}
			settle()
			if _, err := c.ChangeClock(t.Context(), admin.Advance{By: 61 * time.Second}); err != nil {
				t.Fatal(err)
			}
			settle()
			if src, dlq := queueDepth(t, r.endpoint, "src"), queueDepth(t, r.endpoint, "dlq"); src != depth(0, 0) || dlq != depth(tc.spent, 0) {
				t.Errorf("a visibility timeout later the queue holds %s and its dead-letter queue %s, want %s and %s", src, dlq, depth(0, 0), depth(tc.spent, 0))
			}
		})
	}
}

// queueDepth is how many messages the queue name holds visible and in
// flight, as "<visible> <in flight>".
func queueDepth(t *testing.T, endpoint, name string) string {
	t.Helper()
	var got struct {
		Attributes struct{ ApproximateNumberOfMessages, ApproximateNumberOfMessagesNotVisible string }
	}
	answer := mustSQS(t, endpoint, "GetQueueAttributes", `{"QueueUrl":"`+endpoint+`/000000000000/`+name+`","AttributeNames":["ApproximateNumberOfMessages","ApproximateNumberOfMessagesNotVisible"]}`)
	if err := json.Unmarshal([]byte(answer), &got); err != nil {
		t.Fatal(err)
	}
	return got.Attributes.ApproximateNumberOfMessages + " " + got.Attributes.ApproximateNumberOfMessagesNotVisible
}

// depth is queueDepth's form of visible and inFlight.
func depth(visible, inFlight int) string { return fmt.Sprintf("%d %d", visible, inFlight) }

// A function that fails while understudy stops may have failed on a call
// understudy no longer serves, so its failure is not counted: with no retry
// left, neither an asynchronous event nor a stream mapping's batch goes to
// the on-failure destination, and the function gets it again after the
// restart.
func TestStopLeavesAFailedInvocationToRunAgain(t *testing.T) {
	const onFailure = `"MaximumRetryAttempts":0,"DestinationConfig":{"OnFailure":{"Destination":"arn:aws:sqs:us-east-1:000000000000:failed"}}}`
	for _, tc := range []struct {
		name string
		// start has f invoked, with no retry and the on-failure queue
		// failed, on an event that holds work.
		start func(t *testing.T, endpoint string)
		work  string
	}{
		{"asynchronous", func(t *testing.T, endpoint string) {
			t.Helper()
			lambdaREST(t, endpoint, http.MethodPut, "/2019-09-25/functions/f/event-invoke-config", `{`+onFailure, http.StatusOK)
			lambdaREST(t, endpoint, http.MethodPost, "/2015-03-31/functions/f/invocations", `{"order":1}`, http.StatusAccepted, "X-Amz-Invocation-Type", "Event")
		}, `{"order":1}`},
		{"Kinesis batch", func(t *testing.T, endpoint string) {
			t.Helper()
			mustKinesis(t, endpoint, "CreateStream", `{"StreamName":"s","ShardCount":1}`)
			mustKinesis(t, endpoint, "PutRecord", `{"StreamName":"s","PartitionKey":"k","Data":"b3JkZXItMQ=="}`)
			lambdaREST(t, endpoint, http.MethodPost, "/2015-03-31/event-source-mappings",
				`{"FunctionName":"f","EventSourceArn":"arn:aws:kinesis:us-east-1:000000000000:stream/s","StartingPosition":"TRIM_HORIZON",`+onFailure, http.StatusAccepted)
		}, `"data":"b3JkZXItMQ=="`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r, daemon := persistedRun(t, dir)
			idleEnvironment(t, r, daemon)
			createImageFunction(t, r, "f")
			mustSQS(t, r.endpoint, "CreateQueue", `{"QueueName":"failed"}`)
			tc.start(t, r.endpoint)
			f := runtimeOf(t, daemon, 2)
			id, event := f.nextEvent(t)
			if !strings.Contains(string(event), tc.work) {
				t.Fatalf("the function's event is %s, want it to hold %s", event, tc.work)
			}

			finish := holdStop(t, r, daemon)
			f.fail(t, id)
			waitFor(t, r, "end of the failed invocation", func() bool {
				// The first is idleEnvironment's.
				return len(r.srv.Journal().Query(journal.Filter{Kind: journal.KindInvocation, Limit: 10}).Events) == 2
			})
			finish()

			r, daemon = persistedRun(t, dir)
			r.stopOnCleanup(t)
			waitFor(t, r, "function invoked again or on-failure record", func() bool {
				return len(daemon.Created()) > 0 || queueDepth(t, r.endpoint, "failed") != depth(0, 0)
			})
			if got := queueDepth(t, r.endpoint, "failed"); got != depth(0, 0) {
				t.Fatalf("the on-failure queue holds %s after the restart, want nothing", got)
			}
			f = runtimeOf(t, daemon, 1)
			id, event = f.nextEvent(t)
			if !strings.Contains(string(event), tc.work) {
				t.Errorf("the function's event after the restart is %s, want it to hold %s", event, tc.work)
			}
			f.respond(t, id, `null`)
		})
	}
}
