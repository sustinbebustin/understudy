---
name: local-aws
description: understudy, the local AWS emulator. Starts it, points SDKs, the AWS CLI or Terraform at it, and tests event-driven AWS code (SQS, SNS, S3, Lambda, DynamoDB, EventBridge, Step Functions) without an account. Use when a project runs or should run against understudy, a test waits on an AWS timeout, delay or schedule, a message or invocation went missing, a test needs an AWS error or throttle, or CI needs a local AWS.
allowed-tools: Bash(understudy version), Bash(understudy health *), Bash(understudy journal *), Bash(understudy resources *), Bash(understudy coverage *), Bash(understudy clock now *), Bash(understudy faults list *), Bash(understudy snapshot inspect *)
metadata:
  author: sustinbebustin
---

# understudy

understudy is one binary that stands in for twenty AWS services at `http://127.0.0.1:4566`. SDKs, the AWS CLI and Terraform reach it through `AWS_ENDPOINT_URL`, so application code that builds its clients from the SDK's default configuration runs against it unchanged.

The installed binary is the authority on flags: `understudy <command> --help` wins over this skill and the guide pages, which describe the release this plugin shipped with. `understudy version` prints the installed release.

## Start a server

1. `understudy version`. When the binary is missing, install it with `brew install --cask sustinbebustin/tap/understudy`, or `go install github.com/sustinbebustin/understudy/cmd/understudy@latest`.
2. `understudy health`. Exit 3 means no server answers on the default port.
3. Start one in the background, then wait: `understudy health --wait 30s` exits 0 once every service is ready.
   - Port free: `understudy serve`.
   - A server you did not start already answers: it is the user's, and its state, clock and fault rules are shared by everything pointed at it. Start your own with `understudy serve --listen 127.0.0.1:0 --ready-file <file>`, read `endpoint` from the file, and pass it to every `understudy` command as `UNDERSTUDY_ENDPOINT`. Use the user's server only for reads (`journal`, `resources`, `health`) unless they ask for more.
4. Point clients at it: `eval "$(understudy env)"` in the same shell command as the client, since each Bash call is a new shell, or once with `understudy env --format dotenv > .env`. `--sdk go|python|js|cli|terraform` narrows the output to one client.
5. When the work is done, interrupt the server you started. It removes the containers it created; `understudy cleanup` removes those a crashed one left.

State lives in memory until the server stops. `serve --persist DIR` keeps it across restarts.

## Working rules

### Time: keep AWS's settings and advance the clock

Every time AWS measures (visibility timeouts, delays, TTLs, retries, schedules, alarm periods, deletion windows) runs on one emulator clock. A test keeps the production value and moves the clock past it:

```sh
understudy clock freeze
aws sqs send-message --queue-url "$URL" --message-body later --delay-seconds 900
understudy clock advance 15m --settle
```

- Wherever a test would sleep or shorten a setting to get past AWS time, advance instead.
- A frozen clock holds back only work scheduled for later. Fan-out, notifications and first delivery attempts still run at once.
- The clock moves forward only. `understudy reset --clock` returns it to how `serve` started it; `serve --clock frozen@2026-01-01T00:00:00Z` starts at a fixed instant.
- Code inside a Lambda function that reads the system time sees wall time.

### Asynchronous work: settle before asserting

Deliveries, invocations and polls finish after the call that caused them returns. `understudy settle` waits until none is pending and exits 4 naming what still runs. Run it, or `clock advance --settle`, before every assertion on a downstream effect.

### Why something happened: read the journal

The journal records every call, delivery, invocation, timer and injected fault with its cause, so one `sns.Publish` is the root of a tree holding the `sqs.SendMessage` it caused and the Lambda invocation after that.

```sh
understudy journal --errors
understudy journal --kind delivery --since 10m
understudy journal trace --request-id <id from the SDK error>
```

- A `delivery` line says delivered, filtered, retrying, dead-lettered, dropped or refused, and why.
- An `advisory` is something AWS would do differently, such as deny a delivery the resource policy does not allow. Report each one you find: it passes here and fails on AWS.
- `--output json` prints one object per line for parsing; `trace --canonical` prints a tree a test can assert on.

A diagnosis is done when it names the journal event that shows the cause.

### Failure paths: fault rules

Fault rules make understudy answer with AWS's own errors, throttling or latency, or drop a delivery between services, so retry, dead-letter and error-handling code is tested through the real SDK:

```sh
understudy faults add --id gone --operation sqs.SendMessage --error QueueDoesNotExist --next 1
understudy faults add --phase delivery --mechanism sns-to-sqs --drop --next 1
```

- A rule is validated when added: an error the operation never sends is refused with the list of those it does.
- SDKs retry throttles and 5xx errors, and every retry spends the rule's `--next` budget. To see a failure on the first attempt, inject an error SDKs do not retry.
- Remove the rules a test added (`faults remove <id>`, `faults clear`): a reset keeps them.

### Isolation between tests

- `understudy reset` drops all state, or the named `--service`, `--account` and `--region`. It keeps the clock and fault rules unless given `--clock --faults`.
- A 12-digit access key id selects that account, and accounts never see each other: `understudy env --account 111111111111` gives each parallel suite its own.
- `understudy snapshot save base.tar` and `snapshot load base.tar` return to an expensive starting state, such as a Terraform apply.
- `serve --seed 1` makes generated identifiers repeat from run to run, as long as no call overlaps the work an earlier one started: settle before the call.

### Driving it from test code

The admin API takes the same operations as JSON under `/_understudy/v1`, from any language:

```sh
curl -s -X POST "$AWS_ENDPOINT_URL/_understudy/v1/clock" -H 'Content-Type: application/json' -d '{"op":"advance","by":"90s"}'
curl -s "$AWS_ENDPOINT_URL/_understudy/v1/settle?timeout=5s"
curl -s -X POST "$AWS_ENDPOINT_URL/_understudy/v1/reset" -H 'Content-Type: application/json' -d '{}'
```

Go tests start an emulator inside the test process with `understudytest.Start` and drive it through `admin.Client`. Suites on Testcontainers use the Go, Python and Node modules.

### 501 NotImplemented

understudy answers `501 NotImplemented`, naming the operation, for anything it does not implement, and for services it does not emulate (ECS, RDS, Cognito and others). `understudy coverage --service <service>` lists each operation as full, stored only, partial or unbound; a stored-only setting is accepted and returned and has no effect. A 501 is a limit of the emulator, so report it to the user with the operation name and leave the code under test as it is.

### Docker

Lambda and DynamoDB need a Docker Engine; every other service runs without one. `understudy doctor` checks the machine and prints a fix for each problem. DynamoDB is served by Amazon DynamoDB Local, pulled on the first DynamoDB call under Amazon's own licence, which requires an AWS account: tell the user before adding DynamoDB calls to a project that made none.

### What a passing run shows

By default IAM, resource and key policies are recorded and deny nothing, and signatures are parsed without being verified. A passing run shows the wiring and logic work; describe it that way, and name real AWS as the final check. `serve --iam-enforce advise` journals each denial AWS would issue, and `enforce` answers with it.

## Guide pages

Read the page for the branch at hand. Links in a page that lead outside `guide/` resolve under `https://github.com/sustinbebustin/understudy/blob/main/docs/guide/`.

| When | Page |
|---|---|
| Accounts, regions, `resources`, exit codes | [getting-started.md](guide/getting-started.md) |
| Flags, `UNDERSTUDY_*` variables, `understudy.json` | [configuration.md](guide/configuration.md) |
| Client code in Go, Python or JavaScript, S3 path style, TLS, `understudytest` | [sdks.md](guide/sdks.md) |
| Terraform provider block and plans | [terraform.md](guide/terraform.md) |
| Clock details: alarms, schedules, what a frozen clock stops | [clock.md](guide/clock.md) |
| Journal kinds, tracing, the HTTP stream | [journal.md](guide/journal.md) |
| Fault matches, actions, triggers, delivery mechanisms | [faults.md](guide/faults.md) |
| Snapshots, fixtures, `--persist`, reset | [snapshots.md](guide/snapshots.md) |
| Least-privilege policies from recorded access, IAM enforcement | [policy.md](guide/policy.md) |
| Pipelines, parallel jobs, Docker-in-Docker | [ci.md](guide/ci.md) |
| Starting the image from a Go, Python or Node suite | [testcontainers-modules.md](guide/testcontainers-modules.md) |
| A result that differs from AWS | [differences.md](guide/differences.md) |
| Lambda: runtimes, hot reload, networking, event sources | [lambda.md](guide/lambda.md) |
| DynamoDB Streams and Kinesis | [streams.md](guide/streams.md) |
| API Gateway HTTP and REST APIs | [apigateway.md](guide/apigateway.md) |
| Step Functions | [stepfunctions.md](guide/stepfunctions.md) |
| EventBridge Scheduler | [eventbridge-scheduler.md](guide/eventbridge-scheduler.md) |
| SES and recorded mail | [ses-email.md](guide/ses-email.md) |
| SNS HTTP and HTTPS subscriptions | [sns-http.md](guide/sns-http.md) |
| SSM Parameter Store | [ssm.md](guide/ssm.md) |
| The web UI | [ui.md](guide/ui.md) |
