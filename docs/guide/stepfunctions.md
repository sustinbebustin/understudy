# Step Functions

understudy runs Standard workflows written in JSONPath: Pass, Task, Choice, Wait, Succeed, Fail, Parallel and inline Map states, with Retry and Catch, the context object and the intrinsic functions. A Task calls a Lambda function, by its ARN or through `arn:aws:states:::lambda:invoke`; running one needs Docker, as Lambda does ([lambda.md](lambda.md)). Every step runs on the emulator clock, so a Wait of an hour finishes when you advance the clock an hour ([clock.md](clock.md)). What each operation supports is in [coverage.md](../coverage.md); `understudy coverage --service sfn` prints it from the binary.

The commands below use the AWS CLI with `eval "$(understudy env)"` ([getting-started.md](getting-started.md)), account `000000000000` and `us-east-1`.

## A machine, an execution and its history

```sh
cat > wait.json <<'EOF'
{
  "StartAt": "Greet",
  "States": {
    "Greet": {"Type": "Pass", "Result": {"greeting": "hello"}, "ResultPath": "$.pass", "Next": "Pause"},
    "Pause": {"Type": "Wait", "Seconds": 3600, "Next": "Done"},
    "Done": {"Type": "Succeed"}
  }
}
EOF
aws stepfunctions validate-state-machine-definition --definition file://wait.json
# "result": "OK", "diagnostics": [], "truncated": false
aws stepfunctions create-state-machine --name waiter --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition file://wait.json
# "stateMachineArn": "arn:aws:states:us-east-1:000000000000:stateMachine:waiter"
aws stepfunctions start-execution --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:waiter \
  --name first --input '{"order":42}'
# "executionArn": "arn:aws:states:us-east-1:000000000000:execution:waiter:first"
aws stepfunctions describe-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:waiter:first \
  --query status
# "RUNNING"
```

The execution is now in its Wait. Advance the clock past it; `--settle` returns once the steps it released have run:

```sh
understudy clock advance 1h --settle
# fired 2 timer(s):
#   sfn.step arn:aws:states:us-east-1:000000000000:execution:waiter:first/4
#   sfn.step arn:aws:states:us-east-1:000000000000:execution:waiter:first/5
# settled: no tracked work is pending
aws stepfunctions describe-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:waiter:first \
  --query '{status:status,output:output}'
# "status": "SUCCEEDED",
# "output": "{\"order\":42,\"pass\":{\"greeting\":\"hello\"}}"
aws stepfunctions get-execution-history --execution-arn arn:aws:states:us-east-1:000000000000:execution:waiter:first \
  --query 'events[].[id,previousEventId,type]' --output text
# 1  0  ExecutionStarted
# 2  0  PassStateEntered
# 3  2  PassStateExited
# 4  3  WaitStateEntered
# 5  4  WaitStateExited
# 6  5  SucceedStateEntered
# 7  6  SucceedStateExited
# 8  7  ExecutionSucceeded
```

History events carry the ids, links and details AWS writes; `get-execution-history` pages, takes `--reverse-order` and `--no-include-execution-data`. A machine's `TimeoutSeconds` and the one-year execution limit run on the same clock.

`stop-execution` ends a running execution `ABORTED`, keeping the error and cause, and `list-executions` lists the newest first:

```sh
aws stepfunctions start-execution --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:waiter --name second
aws stepfunctions stop-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:waiter:second \
  --error Halt --cause 'by hand'
aws stepfunctions describe-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:waiter:second \
  --query '{status:status,error:error,cause:cause}'
# "status": "ABORTED", "error": "Halt", "cause": "by hand"
aws stepfunctions list-executions --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:waiter \
  --query 'executions[].[name,status]' --output text
# second  ABORTED
# first   SUCCEEDED
```

A closed execution is kept for 90 days of emulator time, as on AWS. Deleting a machine with running executions leaves it `DELETING` until they end, and each fails at its next step, as on AWS.

## Payload templates

`Parameters`, `ResultSelector` and `ItemSelector` resolve a `.$` field wherever it sits in the template: in a nested object and in an object inside an array, at any depth. A string that is itself an array element is kept as written, since only a field's name carries `.$`:

```sh
cat > template.json <<'EOF'
{
  "StartAt": "Build",
  "States": {
    "Build": {
      "Type": "Pass",
      "Parameters": {
        "query.$": "$.query",
        "results": [{"agent.$": "$.agent", "run.$": "$$.Execution.Name"}, "$.agent"]
      },
      "End": true
    }
  }
}
EOF
aws stepfunctions create-state-machine --name template --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition file://template.json
aws stepfunctions start-execution --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:template \
  --name t1 --input '{"query":"q","agent":"a7"}'
aws stepfunctions describe-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:template:t1 \
  --query '{status:status,output:output}'
# "status": "SUCCEEDED",
# "output": "{\"query\":\"q\",\"results\":[{\"agent\":\"a7\",\"run\":\"t1\"},\"$.agent\"]}"
```

A `.$` value that is neither a path nor an intrinsic call is refused when the machine is created or validated, inside an array too:

```sh
aws stepfunctions validate-state-machine-definition \
  --definition '{"StartAt":"A","States":{"A":{"Type":"Pass","Parameters":{"list":[{"Value.$":"not a path"}]},"End":true}}}'
# "result": "FAIL",
# "diagnostics": [{"severity": "ERROR", "code": "SCHEMA_VALIDATION_FAILED",
#   "message": "The value for the field 'Value.$' must be a valid JSONPath or a valid intrinsic function call",
#   "location": "/States/A/Parameters"}]
```

AWS's own diagnostic for such a field inside an array is not recorded; understudy gives the one AWS gives for the same field outside an array.

## A Lambda task

A Task calls the function as the machine's execution role. The function runs in a container, so after `start-execution` wait with `understudy settle` (or `clock advance --settle`) before reading the result:

```sh
cat > handler.py <<'EOF'
def handler(event, context):
    return {"total": event["a"] + event["b"]}
EOF
python3 -m zipfile -c function.zip handler.py
aws lambda create-function --function-name adder --runtime python3.13 --handler handler.handler \
  --role arn:aws:iam::000000000000:role/worker --zip-file fileb://function.zip
cat > task.json <<'EOF'
{
  "StartAt": "Add",
  "States": {
    "Add": {
      "Type": "Task",
      "Resource": "arn:aws:states:::lambda:invoke",
      "Parameters": {"FunctionName": "arn:aws:lambda:us-east-1:000000000000:function:adder", "Payload.$": "$"},
      "ResultSelector": {"total.$": "$.Payload.total"},
      "Retry": [{"ErrorEquals": ["Lambda.ServiceException", "Lambda.TooManyRequestsException"], "MaxAttempts": 2}],
      "Catch": [{"ErrorEquals": ["States.ALL"], "ResultPath": "$.error", "Next": "Failed"}],
      "End": true
    },
    "Failed": {"Type": "Fail", "Error": "AddFailed"}
  }
}
EOF
aws stepfunctions create-state-machine --name adder --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition file://task.json
aws stepfunctions start-execution --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:adder \
  --name sum --input '{"a":1,"b":2}'
understudy settle
# settled: no tracked work is pending
aws stepfunctions describe-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:adder:sum \
  --query '{status:status,output:output}'
# "status": "SUCCEEDED", "output": "{\"total\":3}"
aws stepfunctions get-execution-history --execution-arn arn:aws:states:us-east-1:000000000000:execution:adder:sum \
  --query 'events[].[id,previousEventId,type]' --output text
# 1  0  ExecutionStarted
# 2  0  TaskStateEntered
# 3  2  TaskScheduled
# 4  3  TaskStarted
# 5  4  TaskSucceeded
# 6  5  TaskStateExited
# 7  6  ExecutionSucceeded
```

The `lambda:invoke` result is the object AWS returns, `{ExecutedVersion, Payload, SdkHttpMetadata, SdkResponseMetadata, StatusCode}`, which `ResultSelector` reduces here. A function error is named by the function's `errorType`, with its error payload as the cause, and Retry and Catch match that name:

```sh
aws stepfunctions start-execution --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:adder \
  --name bad --input '{"a":1}'
understudy settle
aws stepfunctions get-execution-history --execution-arn arn:aws:states:us-east-1:000000000000:execution:adder:bad \
  --query 'events[?type==`TaskFailed`].taskFailedEventDetails'
# "resourceType": "lambda", "resource": "invoke", "error": "KeyError",
# "cause": "{\"errorMessage\": \"'b'\", \"errorType\": \"KeyError\", \"requestId\": \"76b2562b-...\", \"stackTrace\": [...]}"
aws stepfunctions describe-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:adder:bad \
  --query '{status:status,error:error}'
# "status": "FAILED", "error": "AddFailed"
```

With `"InvocationType": "Event"` in `Parameters`, literal or through a path, the Task hands the payload to Lambda's asynchronous invoke and succeeds as soon as Lambda accepts it, without waiting for the function. Its result is Lambda's acceptance, as AWS records it: `StatusCode` 202, `Payload` `null` and no `ExecutedVersion`. The function runs afterwards, with Lambda's asynchronous retries and destinations ([lambda.md](lambda.md)):

```sh
cat > notify.json <<'EOF'
{
  "StartAt": "Notify",
  "States": {
    "Notify": {
      "Type": "Task",
      "Resource": "arn:aws:states:::lambda:invoke",
      "Parameters": {"FunctionName": "notifier", "InvocationType": "Event", "Payload.$": "$"},
      "End": true
    }
  }
}
EOF
aws stepfunctions create-state-machine --name notify --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition file://notify.json
aws stepfunctions start-execution --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:notify \
  --name n1 --input '{"order":42}'
aws stepfunctions describe-execution --execution-arn arn:aws:states:us-east-1:000000000000:execution:notify:n1 \
  --query '{status:status,output:output}'
# "status": "SUCCEEDED",
# "output": "{\"Payload\":null,\"SdkHttpMetadata\":{...,\"HttpStatusCode\":202},\"SdkResponseMetadata\":{\"RequestId\":\"3c2a2715-...\"},\"StatusCode\":202}"
understudy settle
aws logs filter-log-events --log-group-name /aws/lambda/notifier --query 'events[].message' --output text
# ... notified {'order': 42} ...
```

`DryRun`, whose answer AWS has not been recorded giving, is refused at create as `UNSUPPORTED_BY_UNDERSTUDY`, and fails the Task with `States.Runtime` when a path resolves to it.

A retry waits its interval, backoff and jitter on the emulator clock: advance the clock to release it. A retrier with `"IntervalSeconds": 0` waits nothing, so its retries run at once with no advance, until `MaxAttempts` or the 25,000-event history limit ends them. A Task's `TimeoutSeconds` is emulator time too. The function may be in another account: the serverless pattern `sfn-lambda-function-crossaccount-terraform` in `conformance/patterns` runs that end to end with Terraform.

Under `--iam-enforce enforce`, creating or updating a machine checks the caller's `iam:PassRole` on its role (with `iam:PassedToService` `states.amazonaws.com`), that the role trusts `states.amazonaws.com`, and, with logging on, the role's log-delivery permissions. A Task whose role may not `lambda:InvokeFunction` the function fails with `Lambda.AWSLambdaException`. After a run, `understudy iam policy --principal <role or user ARN>` prints the policy each needs ([policy.md](policy.md)).

## Starting from an EventBridge rule

A rule starts an execution for each event its pattern matches, or for each fire of its schedule. The target needs a `RoleArn`, as on AWS; without one `put-targets` is refused:

```sh
aws stepfunctions create-state-machine --name on-order --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition '{"StartAt":"Done","States":{"Done":{"Type":"Succeed"}}}'
aws events put-rule --name orders --event-pattern '{"source":["shop"]}'
aws events put-targets --rule orders --targets \
  'Id=flow,Arn=arn:aws:states:us-east-1:000000000000:stateMachine:on-order'
# An error occurred (ValidationException) when calling the PutTargets operation: RoleArn is required for target
# arn:aws:states:us-east-1:000000000000:stateMachine:on-order.
aws events put-targets --rule orders --targets \
  'Id=flow,Arn=arn:aws:states:us-east-1:000000000000:stateMachine:on-order,RoleArn=arn:aws:iam::000000000000:role/start-flow'
# "FailedEntryCount": 0, "FailedEntries": []
aws events put-events --entries '[{"Source":"shop","DetailType":"Order Placed","Detail":"{\"total\":250}"}]'
# "EventId": "ae10ae8e-a3f4-4082-a543-29f25572be68"
understudy settle
# settled: no tracked work is pending
aws stepfunctions list-executions --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:on-order \
  --query 'executions[].[name,status]' --output text
# ae10ae8e-a3f4-4082-a543-29f25572be68_f95ed945-f77d-4882-9402-dcaed490f912  SUCCEEDED
```

The execution's name is the event's id, an underscore and an id of its own, as AWS was recorded naming it. Its input is the whole event, or what the target's `Input`, `InputPath` or `InputTransformer` makes of it:

```sh
aws stepfunctions describe-execution --query input --output text --execution-arn \
  arn:aws:states:us-east-1:000000000000:execution:on-order:ae10ae8e-a3f4-4082-a543-29f25572be68_f95ed945-f77d-4882-9402-dcaed490f912
# {"version":"0","id":"ae10ae8e-a3f4-4082-a543-29f25572be68","detail-type":"Order Placed","source":"shop","account":"000000000000","time":"2026-12-24T20:08:49Z","region":"us-east-1","resources":[],"detail":{"total":250}}
```

A `rate()` rule fires once when it gets its first target, then once per interval of emulator time:

```sh
aws events put-rule --name hourly --schedule-expression 'rate(1 hour)'
aws events put-targets --rule hourly --targets \
  'Id=flow,Arn=arn:aws:states:us-east-1:000000000000:stateMachine:on-order,RoleArn=arn:aws:iam::000000000000:role/start-flow'
understudy settle
understudy clock advance 1h --settle
# fired 2 timer(s):
#   events.schedule arn:aws:events:us-east-1:000000000000:rule/hourly
#   outbox.attempt 000000000000/us-east-1/e04bde89-ce9d-41c9-b21f-f8a74823313b
# settled: no tracked work is pending
aws stepfunctions list-executions --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:on-order \
  --query 'length(executions)'
# 3
```

The state machine must be in the rule's account and region; `put-targets` fails any other as an unsupported target. Under `--iam-enforce enforce` the target's role must trust `events.amazonaws.com` and allow `states:StartExecution` on the state machine, or the event goes to the target's dead-letter queue ([policy.md](policy.md#deliveries)). [EventBridge Scheduler](eventbridge-scheduler.md) starts state machines too.

## Status change events

Each execution puts a `Step Functions Execution Status Change` event on the default EventBridge bus of its account and region when it starts (`RUNNING`) and when it ends (`SUCCEEDED`, `FAILED`, `TIMED_OUT` or `ABORTED`), as AWS does for Standard workflows. A rule on `source` `aws.states` receives them, so an alert on failed runs can be tested:

```sh
aws sqs create-queue --queue-name failures
aws events put-rule --name failed-runs --event-pattern \
  '{"source":["aws.states"],"detail-type":["Step Functions Execution Status Change"],"detail":{"status":["FAILED","TIMED_OUT","ABORTED"]}}'
aws events put-targets --rule failed-runs --targets 'Id=q,Arn=arn:aws:sqs:us-east-1:000000000000:failures'
aws stepfunctions create-state-machine --name check --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition '{"StartAt":"Reject","States":{"Reject":{"Type":"Fail","Error":"OrderRejected","Cause":"out of stock"}}}'
aws stepfunctions start-execution --state-machine-arn arn:aws:states:us-east-1:000000000000:stateMachine:check \
  --name c1 --input '{"order":42}'
understudy settle
aws sqs receive-message --queue-url "$AWS_ENDPOINT_URL/000000000000/failures" --query 'Messages[].Body' --output text | jq .
```

```text
{
  "version": "0",
  "id": "3e132807-90a8-41aa-923c-fd4b4fab7125",
  "detail-type": "Step Functions Execution Status Change",
  "source": "aws.states",
  "account": "000000000000",
  "time": "2026-12-28T02:56:01Z",
  "region": "us-east-1",
  "resources": [
    "arn:aws:states:us-east-1:000000000000:execution:check:c1"
  ],
  "detail": {
    "executionArn": "arn:aws:states:us-east-1:000000000000:execution:check:c1",
    "stateMachineArn": "arn:aws:states:us-east-1:000000000000:stateMachine:check",
    "name": "c1",
    "status": "FAILED",
    "startDate": 1798426561212,
    "stopDate": 1798426561212,
    "input": "{\"order\":42}",
    "output": null,
    "stateMachineVersionArn": null,
    "stateMachineAliasArn": null,
    "redriveCount": 0,
    "redriveDate": null,
    "redriveStatus": "REDRIVABLE",
    "redriveStatusReason": "Execution is FAILED and is redrivable",
    "inputDetails": {
      "included": true
    },
    "outputDetails": null,
    "error": "OrderRejected",
    "cause": "out of stock"
  }
}
```

A member without a value is `null`, as on AWS, so a pattern can test for it (`"error": [null]`). An execution that ends on a Wait or a timeout sends its event when the clock reaches it. A reset of Step Functions, or a snapshot load, drops an event that has not reached the bus yet.

A rule that matches every `aws.states` event and starts a state machine feeds itself: each execution it starts puts two more events on the bus. Name the machine or the status in the pattern, as you would on AWS.

## What is refused

Anything understudy does not run is refused when the machine is created, never accepted and ignored. A definition using JSONata, variables, Distributed Map, activities, callbacks or a Task resource other than Lambda answers `InvalidDefinition` with code `UNSUPPORTED_BY_UNDERSTUDY`, which `validate-state-machine-definition` reports as a diagnostic, so `terraform plan` shows it too:

```sh
cat > jsonata.json <<'EOF'
{"QueryLanguage": "JSONata", "StartAt": "P", "States": {"P": {"Type": "Pass", "End": true}}}
EOF
aws stepfunctions create-state-machine --name jsonata --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition file://jsonata.json
# An error occurred (InvalidDefinition) when calling the CreateStateMachine operation: Invalid State Machine
# Definition: 'UNSUPPORTED_BY_UNDERSTUDY: understudy does not implement JSONata; QueryLanguage "JSONata" is
# refused. Run 'understudy coverage --service sfn' for what is supported. at /'
aws stepfunctions validate-state-machine-definition --definition file://jsonata.json
# "result": "FAIL",
# "diagnostics": [{"severity": "ERROR", "code": "UNSUPPORTED_BY_UNDERSTUDY", "message": "understudy does not implement JSONata; ...", "location": "/"}]
```

A few JSONPath forms are refused the same way because what AWS returns for them is unrecorded: filters with `&&` or `||`, filter scripts such as `$.a[(@.length-1)]`, several names in one bracket (`['bucket', 'key']`), a filter comparing with a path, and a filter without a comparison (`[?(@.b)]`) or with another operator (`=~`, `in`). A filter runs when it is one comparison, `==`, `!=`, `<`, `<=`, `>` or `>=`, of a member of `@` with a number, `true`, `false`, `null`, a quoted string or, after `==`, a bare word of letters and `_`, which compares as a string: `$..interests[?(@.category==home)]`. Quote any other text. A refusal names the form:

```sh
cat > winner.json <<'EOF'
{"StartAt": "P", "States": {"P": {"Type": "Pass", "InputPath": "$.approaches[?(@.workerId == $.agent_id)].approach", "End": true}}}
EOF
aws stepfunctions create-state-machine --name winner --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition file://winner.json
# An error occurred (InvalidDefinition) when calling the CreateStateMachine operation: Invalid State Machine
# Definition: 'UNSUPPORTED_BY_UNDERSTUDY: understudy does not implement the JSONPath construct '== $.agent_id'
# (in InputPath). Run 'understudy coverage --service sfn' for what is supported. at /States/P/InputPath'
```

Express workflows, versions (`--publish`) and a customer managed KMS key answer 501:

```sh
aws stepfunctions create-state-machine --name express --type EXPRESS --role-arn arn:aws:iam::000000000000:role/sfn-role \
  --definition file://wait.json
# An error occurred (NotImplemented) when calling the CreateStateMachine operation: CreateStateMachine with type
# EXPRESS asks for an Express workflow, which understudy does not implement; nothing was changed. Leave type out or
# set it to STANDARD. Run 'understudy coverage --service sfn' for what is supported.
```

`start-sync-execution`, the activity, task-token, alias, version, redrive, `TestState` and Map Run operations answer 501 too.

Clients send `StartSyncExecution` to the host `sync-<endpoint host>`, so it reaches understudy, and its 501, only with host-prefix injection off: `AWS_DISABLE_HOST_PREFIX_INJECTION=true` for the CLI, `Config(inject_host_prefix=False)` for boto3, `disableHostPrefix: true` for JS v3. Otherwise the call fails before it is sent (`Could not connect to the endpoint URL: "http://sync-127.0.0.1:4566/"`).

## Terraform

`aws_sfn_state_machine` applies, plans empty and destroys with the provider block in [terraform.md](terraform.md), with tags and a `logging_configuration` to a log group (destination `<log group ARN>:*`). Logging and tracing settings are validated and stored; no log events or traces are written. `conformance/terraform/sfn.tf` is a working example with a Lambda task.

## Where it differs from AWS

Step Functions behavior follows a recording against AWS made on 2026-11-03, AWS's documentation and LocalStack's recordings of AWS. Where all three are silent, understudy chose, and the coverage notes name each choice with its recording case.

`understudy coverage --service sfn --switches` lists six fidelity switches that default to what AWS was recorded doing:

- the error of a Choice with no match, and of a missing Choice variable;
- the error of a failed intrinsic function;
- the name and cause of a Lambda service error;
- the status of an access denial;
- whether deleting a machine fails its running executions.

The nine `sfn.status-event` switches describe the [status change events](#status-change-events), which follow LocalStack's recording and AWS's documentation, or are inferred; each says which.

[Differences from AWS](differences.md#step-functions) lists what still differs.
