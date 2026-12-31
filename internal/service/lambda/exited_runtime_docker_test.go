//go:build docker

package lambda_test

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/lambdaapi"
	"github.com/sustinbebustin/understudy/internal/api/sqsapi"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/sqs"
)

// panickingRuntime is a provided.al2023 runtime that prints each event and,
// for one holding "crash", posts an error and exits, as aws-lambda-go does
// on a panic (lambda-api.md 9.8). The wait before the exit stands for a
// process's teardown and keeps the runtime alive, and not polling, when the
// next message is ready.
const panickingRuntime = `#!/bin/sh
set -eu
API="http://${AWS_LAMBDA_RUNTIME_API}/2018-06-01/runtime"
while true; do
  HEADERS=$(mktemp)
  EVENT=$(curl -sS -D "$HEADERS" "$API/invocation/next")
  ID=$(grep -i '^Lambda-Runtime-Aws-Request-Id:' "$HEADERS" | tr -d '\r' | cut -d' ' -f2)
  echo "EVENT $EVENT"
  case "$EVENT" in
    *crash*)
      curl -sS -X POST "$API/invocation/$ID/error" -d '{"errorMessage":"boom","errorType":"string"}' >/dev/null
      sleep 0.3
      exit 1 ;;
  esac
  curl -sS -X POST "$API/invocation/$ID/response" -d 'null' >/dev/null
done
`

var messageBody = regexp.MustCompile(`"body":"((?:ok|crash)-\d)"`)

// A poison message costs only itself: after each runtime that dies, the
// mapping's next batch runs in a new environment, as on AWS (lambda-api.md
// 9.6), so a queue with maxReceiveCount 1 dead-letters the messages that
// crash the function and no other.
func TestDockerSQSMappingAfterCrashesDeadLettersOnlyTheCrashingMessages(t *testing.T) {
	s := newDockerStack(t, stackServices{
		apis: []*registry.Service{sqsapi.Service()},
		bind: func(_ *testing.T, deps func(*registry.Service) kernel.ServiceDeps) {
			sqs.New(deps(sqsapi.Service()), sqs.Options{})
		},
	})
	s.x.StartPollers()
	const visibility = 30
	queue := func(name string, attrs map[sqsapi.QueueAttributeName]string) string {
		return *mustDispatch(t, s, sqsapi.OpCreateQueue, &sqsapi.CreateQueueInput{QueueName: name, Attributes: attrs}).QueueUrl
	}
	arn := "arn:aws:sqs:" + s.scope.Region.String() + ":" + s.scope.Account.String() + ":"
	dead := queue("jobs-dlq", nil)
	jobs := queue("jobs", map[sqsapi.QueueAttributeName]string{
		sqsapi.QueueAttributeNameVisibilityTimeout: strconv.Itoa(visibility),
		sqsapi.QueueAttributeNameRedrivePolicy:     `{"deadLetterTargetArn":"` + arn + `jobs-dlq","maxReceiveCount":1}`,
	})
	const messages = 9
	var crashing []string
	all := make([]string, 0, messages)
	for i := range messages {
		body := "ok-" + strconv.Itoa(i)
		if i%3 == 0 {
			body = "crash-" + strconv.Itoa(i)
			crashing = append(crashing, body)
		}
		all = append(all, body)
		mustDispatch(t, s, sqsapi.OpSendMessage, &sqsapi.SendMessageInput{QueueUrl: jobs, MessageBody: body})
	}
	slices.Sort(all)
	s.create(t, "worker", "provided.al2023", "bootstrap", 10, map[string]string{"bootstrap": panickingRuntime})
	mustDispatch(t, s, lambdaapi.OpCreateEventSourceMapping, &lambdaapi.CreateEventSourceMappingInput{
		FunctionName: "worker", EventSourceArn: new(arn + "jobs"), BatchSize: new(int32(1)),
	})

	depth := func(name sqsapi.QueueAttributeName) string {
		return mustDispatch(t, s, sqsapi.OpGetQueueAttributes, &sqsapi.GetQueueAttributesInput{
			QueueUrl: jobs, AttributeNames: []sqsapi.QueueAttributeName{name},
		}).Attributes[name]
	}
	settle := func() {
		if _, err := s.k.Settle(t.Context(), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	// The pollers' idle waits are not tracked work, so one settle can end
	// before the first receive: go on until the source queue is empty. Once
	// nothing is left to receive, a settle ends with every batch, and what
	// is still in flight failed and waits for its visibility timeout.
	deadline := time.After(3 * time.Minute)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		settle()
		if depth(sqsapi.QueueAttributeNameApproximateNumberOfMessages) == "0" {
			settle()
			if depth(sqsapi.QueueAttributeNameApproximateNumberOfMessagesNotVisible) == "0" {
				break
			}
			if _, err := s.clock.Advance((visibility + 1) * time.Second); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-deadline:
			t.Fatalf("the source queue is not empty after three minutes; logs %q", s.logs.messages())
		case <-tick.C:
		}
	}

	got := map[string]bool{}
	for {
		out := mustDispatch(t, s, sqsapi.OpReceiveMessage, &sqsapi.ReceiveMessageInput{QueueUrl: dead, MaxNumberOfMessages: new(int32(10)), WaitTimeSeconds: new(int32(0))})
		if len(out.Messages) == 0 {
			break
		}
		for _, m := range out.Messages {
			got[*m.Body] = true
		}
	}
	if letters := slices.Sorted(maps.Keys(got)); !slices.Equal(letters, crashing) {
		t.Errorf("dead letters = %q, want the crashing messages %q", letters, crashing)
	}
	var seen []string
	for _, line := range s.logs.messages() {
		if m := messageBody.FindStringSubmatch(line); m != nil {
			seen = append(seen, m[1])
		}
	}
	slices.Sort(seen)
	if !slices.Equal(seen, all) {
		t.Errorf("the function took %q, want each message once: %q", seen, all)
	}
}
