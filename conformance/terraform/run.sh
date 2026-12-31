#!/usr/bin/env bash
# Terraform conformance suite for understudy.
#
# Builds understudy from this repository into a directory of the run's own,
# starts it on 127.0.0.1:45670 (or CONFORMANCE_PORT; the SNS https receiver
# takes the next port) with a fresh temporary data directory, and runs every
# service configuration (or the ones named) through apply, a no-change plan,
# an update, another no-change plan, destroy, and a check that nothing is
# left. The server is always stopped and its containers removed. Exits
# non-zero when any test fails; the run directory is removed on success and
# kept, with its path printed, on failure.
#
#   conformance/terraform/run.sh                 # every service
#   CONFORMANCE_DYNAMODB=0 conformance/terraform/run.sh
#                                                # skip DynamoDB, run the rest
#   conformance/terraform/run.sh sqs sns         # only these
#   CONFORMANCE_JOBS=1 conformance/terraform/run.sh
#   CONFORMANCE_PORT=45770 conformance/terraform/run.sh
#                                                # serve on 45770, receiver on 45771 (default 45670)
#   SIGV4=verify conformance/terraform/run.sh    # serve with --sigv4 verify (default parse)
#   CONFORMANCE_IAM_ENFORCE=enforce CONFORMANCE_ADVISORIES_OUT=advisories.json \
#     conformance/terraform/run.sh               # serve with --iam-enforce enforce (default off)
#                                                # and write the journal's advisories as JSON
#                                                # before stopping (conformance/iam-loop reads them)
#
# DynamoDB runs on DynamoDB Local, pulled on first use; CONFORMANCE_DYNAMODB
# is unset or 0, and run.sh exits 2 before building on any other value, as
# it does when the first `terraform` on PATH cannot run. The run ends with a
# summary on stderr: the totals, then each skipped test and its reason.
#
# Every Terraform and AWS CLI call goes through scripts/sealed, so no real AWS
# setting or credential is ever used.

set -euo pipefail

suite_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd -- "$suite_dir/../.." && pwd)
# shellcheck source-path=SCRIPTDIR source=../common.sh
source "$suite_dir/../common.sh"
conformance_ddb_mode
build_dir="$repo_root/.build/conformance/terraform"
sealed="$repo_root/scripts/sealed"

conformance_port 45670 1
port=$conformance_port_number
endpoint="http://127.0.0.1:$port"
# The HTTPS receiver SNS's https subscription delivers to, on CONFORMANCE_PORT
# + 1 unless CONFORMANCE_SNS_RECEIVER_PORT names another; it confirms each
# subscription through its SubscribeURL, as endpoint_auto_confirms expects
# (tf-messaging.md 3.5, sns-http-delivery.md 8.6).
receiver_port="${CONFORMANCE_SNS_RECEIVER_PORT:-$((port + 1))}"
receiver_url="https://127.0.0.1:$receiver_port"
max_jobs="${CONFORMANCE_JOBS:-11}"
phase_timeout="${CONFORMANCE_PHASE_TIMEOUT:-900}"

# Each service runs in an account of its own: understudy derives the account
# from a 12-digit access key, so services never see each other's resources.
all_services=(sqs sns s3 dynamodb kms secretsmanager iam lambda logs events cloudwatch apigatewayv2 dynamodbstreams ssm sfn kinesis ses apigateway scheduler ecr ec2)
declare -A accounts=(
  [sqs]=100000000001
  [sns]=100000000002
  [s3]=100000000003
  [dynamodb]=100000000004
  [kms]=100000000005
  [secretsmanager]=100000000006
  [iam]=100000000007
  [lambda]=100000000008
  [logs]=100000000009
  [events]=100000000010
  [cloudwatch]=100000000011
  [apigatewayv2]=100000000012
  [dynamodbstreams]=100000000013
  [ssm]=100000000014
  [sfn]=100000000015
  [kinesis]=100000000016
  [ses]=100000000017
  [apigateway]=100000000018
  [scheduler]=100000000019
  [ecr]=100000000020
  [ec2]=100000000021
)
phases=(apply-create plan-create-no-changes apply-update plan-update-no-changes destroy nothing-left)

die() {
  echo "run.sh: $*" >&2
  exit 2
}

for tool in go jq docker curl uv timeout openssl python3; do
  command -v "$tool" >/dev/null || die "$tool is not on PATH; install it and run again"
done
conformance_require_tool terraform version

services=()
if (($# == 0)); then
  services=("${all_services[@]}")
else
  for s in "$@"; do
    [[ -v "accounts[$s]" ]] || die "unknown service '$s'; choose from: ${all_services[*]}"
    services+=("$s")
  done
fi

if curl -fsS -o /dev/null "$endpoint/_understudy/v1/health" 2>/dev/null; then
  die "something already answers on $endpoint; stop it or set CONFORMANCE_PORT"
fi

# Each run has a directory of its own, so concurrent runs never share results,
# logs, work copies or the binary. The provider cache in $build_dir is shared.
mkdir -p -- "$build_dir"
run_dir=$(mktemp -d "$build_dir/run.XXXXXX")
binary="$run_dir/understudy"
logs_dir="$run_dir/logs"
work_dir="$run_dir/work"
artifacts_dir="$run_dir/artifacts"
results="$run_dir/results.tsv"
mkdir -p -- "$logs_dir" "$work_dir" "$artifacts_dir/go-worker"
: >"$results"

data_dir=$(mktemp -d "${TMPDIR:-/tmp}/understudy-terraform.XXXXXX")
server_pid=""
receiver_pid=""
ecr_image=""

stop_server() {
  local status=$?
  set +e
  if [[ -n "$receiver_pid" ]]; then
    kill "$receiver_pid" 2>/dev/null
    wait "$receiver_pid" 2>/dev/null
  fi
  if [[ -n "$server_pid" ]] && kill -0 "$server_pid" 2>/dev/null; then
    "$binary" journal --endpoint "$endpoint" --errors --output json --limit 100000 \
      >"$logs_dir/journal-errors.json" 2>&1
    if [[ -n "${CONFORMANCE_ADVISORIES_OUT:-}" ]]; then
      "$binary" journal --endpoint "$endpoint" --kind advisory --output json --limit 100000 \
        >"$CONFORMANCE_ADVISORIES_OUT" 2>&1
    fi
    kill -TERM "$server_pid" 2>/dev/null
    for _ in $(seq 1 60); do
      kill -0 "$server_pid" 2>/dev/null || break
      sleep 0.5
    done
    if kill -0 "$server_pid" 2>/dev/null; then
      echo "run.sh: understudy did not stop within 30s of SIGTERM; killing it" >&2
      kill -KILL "$server_pid" 2>/dev/null
    fi
    wait "$server_pid" 2>/dev/null
  fi
  # A clean shutdown already removed the containers; this sweeps what a
  # killed server left, and the label check confirms nothing remains. A
  # failed build leaves no binary and started nothing.
  if [[ ! -x "$binary" ]]; then
    :
  elif "$binary" cleanup --persist "$data_dir" --output json >"$logs_dir/cleanup.json" 2>&1; then
    local owner
    owner=$(jq -r '.owner // empty' "$logs_dir/cleanup.json")
    if [[ -n "$owner" ]]; then
      local left
      left=$(docker ps -aq --filter "label=understudy.dev/owner=$owner")
      if [[ -n "$left" ]]; then
        echo "run.sh: removing containers still labeled understudy.dev/owner=$owner: $left" >&2
        # shellcheck disable=SC2086 # one id per word
        docker rm -f $left >/dev/null
      fi
    fi
  else
    echo "run.sh: understudy cleanup failed; see $logs_dir/cleanup.json" >&2
  fi
  if [[ -n "$ecr_image" ]]; then
    docker rmi --force "$ecr_image" >"$logs_dir/ecr-image-rm.log" 2>&1 ||
      echo "run.sh: could not remove the image $ecr_image; see $logs_dir/ecr-image-rm.log" >&2
  fi
  rm -rf -- "$data_dir"
  if ((status == 0)); then
    rm -rf -- "$run_dir"
  else
    echo "run.sh: failed with status $status; the run's logs, results and work copies are kept in $run_dir" >&2
  fi
  exit "$status"
}
trap stop_server EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

echo "==> building understudy into $binary"
go -C "$repo_root" build -o "$binary" ./cmd/understudy

echo "==> building the Go Lambda worker"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
  go -C "$suite_dir/functions/go-worker" build -trimpath -o "$artifacts_dir/go-worker/bootstrap" .

conformance_isolate_serve_env

# The receiver's key and certificate, for its IP address; understudy trusts
# it through the CA bundle setting (sns-http-delivery.md 7.4).
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=127.0.0.1" -addext "subjectAltName=IP:127.0.0.1" \
  -keyout "$run_dir/receiver.key" -out "$run_dir/receiver.pem" >"$logs_dir/openssl.log" 2>&1 ||
  die "openssl could not make the SNS receiver's certificate; see $logs_dir/openssl.log"

# ses.tf's domain is verified by configuration, so its
# aws_ses_domain_identity_verification completes (docs/research/ses.md 11.7).
# ec2.tf looks up a VPC Terraform does not manage, declared in its account.
jq -n --arg account "${accounts[ec2]}" '{
  ses: {verifiedIdentities: ["ses-verified.example.org"]},
  ec2: {vpcs: [{
    id: "vpc-0a1b2c3d4e5f60718", cidr: "10.0.0.0/16", account: $account, tags: {Name: "prod"},
    subnets: [
      {id: "subnet-0a1b2c3d4e5f60718", cidr: "10.0.1.0/24", availabilityZone: "us-east-1a", tags: {Tier: "private"}},
      {id: "subnet-0b2c3d4e5f6071829", cidr: "10.0.2.0/24", availabilityZone: "us-east-1b", tags: {Tier: "private"}},
      {id: "subnet-0c3d4e5f60718293a", cidr: "10.0.101.0/24", availabilityZone: "us-east-1a", tags: {Tier: "public"}}
    ]
  }]}
}' >"$run_dir/understudy.json"

echo "==> starting understudy on $endpoint (data in $data_dir)"
env "${conformance_serve_env[@]}" "$binary" serve --config "$run_dir/understudy.json" --listen "127.0.0.1:$port" --persist "$data_dir" \
  --sigv4 "${SIGV4:-parse}" --iam-enforce "${CONFORMANCE_IAM_ENFORCE:-off}" --log-format json \
  --sns-http-delivery-allow "127.0.0.1:$receiver_port" --sns-http-delivery-ca-bundle "$run_dir/receiver.pem" \
  >"$logs_dir/server.log" 2>&1 &
server_pid=$!
if ! "$binary" health --endpoint "$endpoint" --wait 60s >"$logs_dir/health.txt" 2>&1; then
  cat "$logs_dir/health.txt" >&2
  die "understudy did not become ready on $endpoint; see $logs_dir/server.log"
fi
conformance_require_ddb_enabled "$endpoint/_understudy/v1" "$logs_dir/server.log"

# The SNS HTTPS receiver: it logs each POST and, for a
# SubscriptionConfirmation, GETs the SubscribeURL once it has answered
# (sns-http-delivery.md 2.3). Its log is logs/sns-receiver.jsonl.
echo "==> starting the SNS HTTPS receiver on $receiver_url"
python3 -I - "$run_dir/receiver.pem" "$run_dir/receiver.key" "$receiver_port" "$logs_dir/sns-receiver.jsonl" <<'PY' >"$logs_dir/sns-receiver.log" 2>&1 &
import http.server, ipaddress, json, ssl, sys, urllib.parse, urllib.request

cert, key, port, log = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4]
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def is_loopback(link):
    """True when the link's host is localhost, a *.localhost name or a loopback IP."""
    try:
        host = (urllib.parse.urlsplit(link).hostname or "").lower()
    except ValueError:
        return False
    if host == "localhost" or host.endswith(".localhost"):
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def note(entry):
    with open(log, "a") as f:
        f.write(json.dumps(entry) + "\n")


class Hook(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        kind = self.headers.get("x-amz-sns-message-type", "")
        note({"path": self.path, "kind": kind})
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()
        if kind == "SubscriptionConfirmation":
            link = json.loads(body)["SubscribeURL"]
            if not is_loopback(link):
                # Never follow a link off the machine; the missing "confirmed"
                # entry fails the test, and this log names the link.
                note({"refused": self.path, "link": link})
                return
            with opener.open(link, timeout=10) as r:
                note({"confirmed": self.path, "status": r.status})

    def log_message(self, *args):
        pass


server = http.server.ThreadingHTTPServer(("127.0.0.1", port), Hook)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(cert, key)
server.socket = context.wrap_socket(server.socket, server_side=True)
server.serve_forever()
PY
receiver_pid=$!
for _ in $(seq 1 100); do
  curl -sk -o /dev/null "$receiver_url/" -X POST && break
  sleep 0.05
done
kill -0 "$receiver_pid" 2>/dev/null || die "the SNS HTTPS receiver did not start; see $logs_dir/sns-receiver.log"

# sealed points Terraform at this cache, creates it and disables the
# version check.
export SEALED_TF_PLUGIN_CACHE="$build_dir/plugin-cache"
export TF_IN_AUTOMATION=1
export TF_INPUT=0

run_id=$(printf '%x' "$(date +%s)")

# ecr.tf's function runs the image its repository's URL names. understudy has
# no registry, so the image is tagged under that URL in the local image store
# instead of pushed (docs/research/ecr.md 11.1). It holds the Go worker alone,
# so no base image is pulled.
if [[ " ${services[*]} " == *" ecr "* ]]; then
  ecr_image="${accounts[ecr]}.dkr.ecr.us-east-1.amazonaws.com/tfc-ecr-$run_id/worker:latest"
  echo "==> tagging the ecr function's image $ecr_image"
  docker build --platform linux/amd64 --provenance=false --tag "$ecr_image" --file - "$artifacts_dir/go-worker" \
    <<'DOCKERFILE' >"$logs_dir/ecr-image.log" 2>&1 || die "docker could not build the ecr function's image; see $logs_dir/ecr-image.log"
FROM scratch
COPY bootstrap /bootstrap
ENTRYPOINT ["/bootstrap"]
DOCKERFILE
fi

# record TEST STATUS DETAIL appends one result line.
record() {
  printf '%s\t%s\t%s\n' "$1" "$2" "${3//$'\n'/ | }" >>"$results"
}

# tf SERVICE ARGS... runs terraform for one service, sealed, in its own
# working directory and account.
tf() {
  local svc=$1
  shift
  "$sealed" --endpoint "$endpoint" --access-key-id "${accounts[$svc]}" \
    terraform -chdir="$work_dir/$svc" "$@"
}

# error_summary LOG prints the Terraform error lines of a log, for evidence.
# sed -n, unlike head, reads its whole input, so no grep dies of SIGPIPE
# and fails the pipeline under pipefail.
error_summary() {
  grep -E -A4 '^(Error|│ Error): ' "$1" | grep -v -E '^(--|│ *)$' | sed -n '1,30p'
}

# drift_summary LOG prints the planned changes of a plan log, for evidence.
drift_summary() {
  grep -E '^ *(# .* (will|must) be|[-+~] [a-z_"]+.*(=|->|\{)|Plan: )' "$1" | sed -n '1,40p'
}

# run_phase SERVICE PHASE ARGS... runs one terraform command with a timeout,
# logging to logs/SERVICE/PHASE.log; returns terraform's exit status.
run_phase() {
  local svc=$1 phase=$2
  shift 2
  local log="$logs_dir/$svc/$phase.log"
  if [[ -n "${TF_LOG:-}" ]]; then
    export TF_LOG_PATH="$logs_dir/$svc/$phase.tf-debug.log"
  fi
  local status=0
  # timeout runs commands, not shell functions, so this spells out tf.
  timeout --signal=INT --kill-after=60 "$phase_timeout" \
    "$sealed" --endpoint "$endpoint" --access-key-id "${accounts[$svc]}" \
    terraform -chdir="$work_dir/$svc" "$@" -no-color >"$log" 2>&1 || status=$?
  if ((status == 124)); then
    echo "run.sh: timed out after ${phase_timeout}s" >>"$log"
  fi
  return "$status"
}

apply() {
  local svc=$1 phase=$2 step=$3 status=0
  run_phase "$svc" "$phase" apply -auto-approve -var "step=$step" || status=$?
  if ((status == 0)); then
    record "$svc/$phase" PASS ""
  elif ((status == 124)); then
    record "$svc/$phase" FAIL "timed out after ${phase_timeout}s; $(error_summary "$logs_dir/$svc/$phase.log")"
  else
    record "$svc/$phase" FAIL "terraform apply exited $status: $(error_summary "$logs_dir/$svc/$phase.log")"
  fi
  return "$status"
}

plan_clean() {
  local svc=$1 phase=$2 step=$3 status=0
  run_phase "$svc" "$phase" plan -detailed-exitcode -var "step=$step" || status=$?
  case $status in
    0) record "$svc/$phase" PASS "" ;;
    2) record "$svc/$phase" FAIL "plan after apply is not empty: $(drift_summary "$logs_dir/$svc/$phase.log")" ;;
    *) record "$svc/$phase" FAIL "terraform plan exited $status: $(error_summary "$logs_dir/$svc/$phase.log")" ;;
  esac
}

# nothing_left SERVICE checks the state is empty and understudy holds no
# resource in the service's account, except what AWS keeps after a delete:
# customer managed keys waiting out their deletion window, AWS managed
# keys, which cannot be deleted, a deleted table's stream, which AWS
# deletes 24 hours after its table (dynamodb-streams.md 5.4), and the VPC and
# subnets the configuration file declares.
nothing_left() {
  local svc=$1 acct=${accounts[$1]} log="$logs_dir/$1/nothing-left.log"
  local state remaining kept="" arn manager problems=""
  state=$(tf "$svc" state list 2>>"$log") || problems+="terraform state list failed; "
  if [[ -n "$state" ]]; then
    problems+="state still lists: $(tr '\n' ' ' <<<"$state"); "
  fi
  if ! "$binary" resources --endpoint "$endpoint" --account "$acct" --output json >"$run_dir/resources-$svc.json" 2>>"$log"; then
    record "$svc/nothing-left" FAIL "${problems}understudy resources failed: $(tail -n 3 "$log")"
    return
  fi
  cp -- "$run_dir/resources-$svc.json" "$log.resources.json"
  remaining=$(jq -r '.resources[] | select(.service != "kms" or .summary != "PendingDeletion") | select(.service != "dynamodb" or (.arn | test(":table/[^/]+/stream/") | not)) | select(.service != "ec2" or (.arn | test(":(vpc|subnet)/") | not)) | "\(.service) \(.arn) (\(.summary))"' "$run_dir/resources-$svc.json")
  while IFS= read -r line; do
    [[ -z "$line" ]] && continue
    arn=$(cut -d' ' -f2 <<<"$line")
    if [[ "$line" == kms\ * ]]; then
      manager=$("$sealed" --endpoint "$endpoint" --access-key-id "$acct" \
        aws kms describe-key --key-id "$arn" --query KeyMetadata.KeyManager --output text 2>>"$log" || true)
      if [[ "$manager" == "AWS" ]]; then
        continue
      fi
    fi
    kept+="$line; "
  done <<<"$remaining"
  if [[ -n "$kept" ]]; then
    problems+="left in account $acct after destroy: $kept"
  fi
  if [[ -n "$problems" ]]; then
    record "$svc/nothing-left" FAIL "$problems"
  else
    record "$svc/nothing-left" PASS ""
  fi
}

skip_rest() {
  local svc=$1 from=$2 reason=$3 started=false
  for p in "${phases[@]}"; do
    [[ "$p" == "$from" ]] && started=true
    $started && record "$svc/$p" SKIP "$reason"
  done
}

# expect_json URL STATUS FILTER requests URL and succeeds when it answers
# STATUS with a body the jq FILTER holds for (a FILTER of - skips the body);
# otherwise it prints what came back.
expect_json() {
  local url=$1 want=$2 filter=$3 body status
  body=$(mktemp "$run_dir/body.XXXXXX")
  status=$(curl -sS -o "$body" -w '%{http_code}' "$url") || status="curl exit $?"
  if [[ "$status" != "$want" ]] || { [[ "$filter" != - ]] && ! jq -e "$filter" "$body" >/dev/null 2>&1; }; then
    echo "GET $url answered $status $(head -c 400 "$body"); expected $want, body filter $filter"
    rm -f -- "$body"
    return 1
  fi
  rm -f -- "$body"
}

# check_apigatewayv2 STEP calls the HTTP API's routes through the path
# fallback, with the API id taken from api_endpoint, never invoke_url
# (apigateway-http.md 9.7, 13.6): each payload format, the $default stage
# and the named stage, which serves GET /extra only after the update has
# replaced its deployment.
check_apigatewayv2() {
  local step=$1 api_endpoint id base deployment color=blue extra_status=404 extra_filter=-
  api_endpoint=$(tf apigatewayv2 output -raw apigatewayv2_api_endpoint) || {
    echo "terraform output apigatewayv2_api_endpoint failed"
    return 1
  }
  id=${api_endpoint#*://}
  id=${id%%.*}
  base="$endpoint/_understudy/execute-api/$id"
  if [[ "$step" == update ]]; then
    color=green extra_status=200 extra_filter='.route == "GET /extra" and .stage == "live"'
  fi
  # shellcheck disable=SC2016 # $default is the stage's name, not a variable
  expect_json "$base/hello" 200 '.version == "2.0" and .route == "GET /hello" and .stage == "$default"' &&
    expect_json "$base/pets/rex" 200 '.version == "1.0" and .route == "/pets/{name}" and .pathParameters.name == "rex"' &&
    expect_json "$base/live/hello" 200 ".stage == \"live\" and .stageVariables.color == \"$color\"" &&
    expect_json "$base/live/extra" "$extra_status" "$extra_filter" || return 1
  deployment=$(tf apigatewayv2 output -raw apigatewayv2_live_deployment_id) || {
    echo "terraform output apigatewayv2_live_deployment_id failed"
    return 1
  }
  if [[ "$step" == create ]]; then
    printf '%s' "$deployment" >"$run_dir/apigatewayv2-deployment"
  elif [[ "$deployment" == "$(cat "$run_dir/apigatewayv2-deployment")" ]]; then
    echo "the update kept deployment $deployment; its triggers should have replaced it"
    return 1
  fi
}

# check_apigateway STEP calls the REST API's live stage through the path
# fallback, /_understudy/execute-api/<id>/live/..., with the id from the
# rest_api resource, never invoke_url (apigateway-rest.md 9.2): the Lambda
# proxy on /items/{id} and on /{proxy+}, and the MOCK OPTIONS method with its
# static header and literal template (6.3, 6.7). /status falls to
# /{proxy+} until the update adds its MOCK method and replaces the
# deployment the stage serves (4.3, 9.4).
check_apigateway() {
  local step=$1 id base deployment color=blue status_filter='.route == "/{proxy+}"' headers body status
  id=$(tf apigateway output -raw apigateway_rest_api_id) || {
    echo "terraform output apigateway_rest_api_id failed"
    return 1
  }
  base="$endpoint/_understudy/execute-api/$id/live"
  if [[ "$step" == update ]]; then
    color=green status_filter='.status == "ok"'
  fi
  expect_json "$base/items/42" 200 ".route == \"/items/{id}\" and .pathParameters.id == \"42\" and .stage == \"live\" and .stageVariables.color == \"$color\"" &&
    expect_json "$base/a/b" 200 '.route == "/{proxy+}" and .pathParameters.proxy == "a/b"' &&
    expect_json "$base/status" 200 "$status_filter" || return 1
  headers=$(mktemp "$run_dir/headers.XXXXXX")
  body=$(mktemp "$run_dir/body.XXXXXX")
  status=$(curl -sS -X OPTIONS -D "$headers" -o "$body" -w '%{http_code}' "$base/items/42") || status="curl exit $?"
  if [[ "$status" != 200 ]] || ! jq -e '.preflight == true' "$body" >/dev/null 2>&1 ||
    ! grep -qi '^access-control-allow-methods: GET,OPTIONS' "$headers"; then
    echo "OPTIONS $base/items/42 answered $status $(head -c 400 "$body") with headers $(tr '\r\n' '  ' <"$headers"); expected 200, {\"preflight\":true} and Access-Control-Allow-Methods: GET,OPTIONS"
    rm -f -- "$headers" "$body"
    return 1
  fi
  rm -f -- "$headers" "$body"
  deployment=$(tf apigateway output -raw apigateway_live_deployment_id) || {
    echo "terraform output apigateway_live_deployment_id failed"
    return 1
  }
  if [[ "$step" == create ]]; then
    printf '%s' "$deployment" >"$run_dir/apigateway-deployment"
  elif [[ "$deployment" == "$(cat "$run_dir/apigateway-deployment")" ]]; then
    echo "the update kept deployment $deployment; its triggers should have replaced it"
    return 1
  fi
}

# check_ec2 STEP reads the attached function's VpcId from Lambda, then
# applies unsupported/ec2.tf, whose creates understudy does not implement:
# Terraform must fail with the message naming each operation, which it can
# only read from EC2's own error shape (ADR 0021).
check_ec2() {
  local step=$1 function vpc op dir="$work_dir/ec2-unsupported" log="$logs_dir/ec2/unsupported-$1.log"
  function=$(tf ec2 output -raw ec2_attached_function) || {
    echo "terraform output ec2_attached_function failed"
    return 1
  }
  vpc=$("$sealed" --endpoint "$endpoint" --access-key-id "${accounts[ec2]}" \
    aws lambda get-function --function-name "$function" --query Configuration.VpcConfig.VpcId --output text) || return 1
  if [[ "$vpc" != vpc-0a1b2c3d4e5f60718 ]]; then
    echo "GetFunction reports VpcId $vpc; expected vpc-0a1b2c3d4e5f60718"
    return 1
  fi
  mkdir -p -- "$dir"
  cp -- "$suite_dir/provider.tf" "$suite_dir/unsupported/ec2.tf" "$suite_dir/.terraform.lock.hcl" "$work_dir/ec2/terraform.tfvars.json" "$dir/"
  "$sealed" --endpoint "$endpoint" --access-key-id "${accounts[ec2]}" \
    terraform -chdir="$dir" init -lockfile=readonly -no-color >"$log" 2>&1 || {
    echo "terraform init of unsupported/ec2.tf failed; see $log"
    return 1
  }
  if timeout --signal=INT --kill-after=60 "$phase_timeout" "$sealed" --endpoint "$endpoint" --access-key-id "${accounts[ec2]}" \
    terraform -chdir="$dir" apply -auto-approve -var "step=$step" -no-color >"$log" 2>&1; then
    echo "terraform apply of unsupported/ec2.tf succeeded; expected 501 NotImplemented"
    return 1
  fi
  for op in CreateVpc CreateSubnet; do
    tr -s '\n│ ' ' ' <"$log" | grep -q "NotImplemented: understudy does not implement ec2\.$op" || {
      echo "Terraform does not print why $op failed: $(error_summary "$log")"
      return 1
    }
  done
}

# check_ecr STEP: the repository's URL is the one the image was tagged under,
# and the function whose image_uri is built from it runs that image: the Go
# worker, which reports the message whose body is not a JSON object.
check_ecr() {
  local url name answer
  url=$(tf ecr output -raw ecr_repository_url) || {
    echo "terraform output ecr_repository_url failed"
    return 1
  }
  name=$(tf ecr output -raw ecr_function_name) || {
    echo "terraform output ecr_function_name failed"
    return 1
  }
  if [[ "$url:latest" != "$ecr_image" ]]; then
    echo "repository_url is $url; expected ${ecr_image%:latest}"
    return 1
  fi
  answer=$(mktemp "$run_dir/body.XXXXXX")
  "$sealed" --endpoint "$endpoint" --access-key-id "${accounts[ecr]}" \
    aws lambda invoke --function-name "$name" --cli-binary-format raw-in-base64-out \
    --payload '{"Records":[{"messageId":"good","body":"{}"},{"messageId":"bad","body":"nope"}]}' "$answer" || return 1
  if ! jq -e '.batchItemFailures == [{"itemIdentifier":"bad"}]' "$answer" >/dev/null 2>&1; then
    echo "$name answered $(head -c 400 "$answer"); expected the message \"bad\" as the one batch item failure"
    rm -f -- "$answer"
    return 1
  fi
  rm -f -- "$answer"
}

# check_dynamodb STEP takes the switched table to the other billing mode and
# back, each apply followed by a plan that must be empty: from provisioned at
# 3 to on-demand and back to 3 after the create, and from on-demand to
# provisioned at 5 and back after the update. ByTitle keeps its capacity on
# every way back (dynamodb-local.md 6.2). It ends where the step left the
# table.
check_dynamodb() {
  local step=$1 units phase capacities=(0 3)
  if [[ "$step" == update ]]; then
    capacities=(5 0)
  fi
  for units in "${capacities[@]}"; do
    phase="switched-$step-$units"
    run_phase dynamodb "$phase" apply -auto-approve -var "step=$step" -var "switched_capacity=$units" || {
      echo "terraform apply with switched_capacity=$units failed: $(error_summary "$logs_dir/dynamodb/$phase.log")"
      return 1
    }
    run_phase dynamodb "$phase-plan" plan -detailed-exitcode -var "step=$step" -var "switched_capacity=$units" || {
      echo "plan after the apply with switched_capacity=$units is not empty, or failed: $(drift_summary "$logs_dir/dynamodb/$phase-plan.log")$(error_summary "$logs_dir/dynamodb/$phase-plan.log")"
      return 1
    }
  done
}

# check SERVICE STEP runs check_SERVICE, when there is one, after an apply,
# and records it as SERVICE/check-STEP.
check() {
  local svc=$1 step=$2 detail status=0
  declare -F "check_$svc" >/dev/null || return 0
  detail=$("check_$svc" "$step" 2>&1) || status=$?
  if ((status == 0)); then
    record "$svc/check-$step" PASS ""
  else
    record "$svc/check-$step" FAIL "$detail"
  fi
}

# skip_check SERVICE STEP REASON records SERVICE/check-STEP as skipped when
# the service has a check.
skip_check() {
  declare -F "check_$1" >/dev/null || return 0
  record "$1/check-$2" SKIP "$3"
}

# lifecycle SERVICE runs every phase of one service.
lifecycle() {
  local svc=$1 last_step=create
  if apply "$svc" apply-create create; then
    check "$svc" create
    plan_clean "$svc" plan-create-no-changes create
    last_step=update
    if apply "$svc" apply-update update; then
      check "$svc" update
      plan_clean "$svc" plan-update-no-changes update
    else
      skip_check "$svc" update "apply-update failed"
      record "$svc/plan-update-no-changes" SKIP "apply-update failed"
    fi
  else
    skip_check "$svc" create "apply-create failed"
    record "$svc/plan-create-no-changes" SKIP "apply-create failed"
    record "$svc/apply-update" SKIP "apply-create failed"
    skip_check "$svc" update "apply-create failed"
    record "$svc/plan-update-no-changes" SKIP "apply-create failed"
  fi
  local status=0
  run_phase "$svc" destroy destroy -auto-approve -var "step=$last_step" || status=$?
  if ((status == 0)); then
    record "$svc/destroy" PASS ""
  else
    record "$svc/destroy" FAIL "terraform destroy exited $status: $(error_summary "$logs_dir/$svc/destroy.log")"
  fi
  nothing_left "$svc"
}

# prepare SERVICE lays out the working directory and runs terraform init.
prepare() {
  local svc=$1 dir="$work_dir/$1"
  mkdir -p -- "$dir" "$logs_dir/$svc"
  cp -- "$suite_dir/provider.tf" "$suite_dir/$svc.tf" "$suite_dir/.terraform.lock.hcl" "$dir/"
  jq -n \
    --arg name_prefix "tfc-$svc" \
    --arg run_id "$run_id" \
    --arg functions_dir "$suite_dir/functions" \
    --arg artifacts_dir "$artifacts_dir" \
    --arg sns_https_receiver "$receiver_url" \
    '{name_prefix: $name_prefix, run_id: $run_id, functions_dir: $functions_dir, artifacts_dir: $artifacts_dir, sns_https_receiver: $sns_https_receiver}' \
    >"$dir/terraform.tfvars.json"
  local status=0
  run_phase "$svc" init init -lockfile=readonly || status=$?
  if ((status != 0)); then
    record "$svc/init" FAIL "terraform init exited $status: $(error_summary "$logs_dir/$svc/init.log")"
    return 1
  fi
  run_phase "$svc" validate validate || status=$?
  if ((status != 0)); then
    record "$svc/validate" FAIL "terraform validate exited $status: $(error_summary "$logs_dir/$svc/validate.log")"
    return 1
  fi
}

# Init runs one service at a time until one succeeds: the plugin cache is not
# safe for concurrent installs. Every service has the same provider.tf and
# lock file, so that init installs all a later one needs, and the rest only
# link from the cache and run in parallel, as the lifecycles then do. The
# server is a background job too, so it counts as one running job.
ready=()
cache_filled=0
declare -A init_pid=()
for svc in "${services[@]}"; do
  if [[ ("$svc" == dynamodb || "$svc" == dynamodbstreams) && "$conformance_ddb" == opted-out ]]; then
    skip_rest "$svc" "${phases[0]}" "$conformance_ddb_opt_out_reason"
    continue
  fi
  echo "==> init $svc"
  if ((cache_filled)); then
    while (($(jobs -rp | wc -l) > max_jobs)); do
      wait -n || true
    done
    prepare "$svc" &
    init_pid[$svc]=$!
  elif prepare "$svc"; then
    cache_filled=1
    ready+=("$svc")
  else
    skip_rest "$svc" "${phases[0]}" "init or validate failed"
  fi
done
for svc in "${services[@]}"; do
  [[ -n "${init_pid[$svc]:-}" ]] || continue
  if wait "${init_pid[$svc]}"; then
    ready+=("$svc")
  else
    skip_rest "$svc" "${phases[0]}" "init or validate failed"
  fi
done

# The server is a background job too, so it counts as one running job and the
# final wait names the lifecycle jobs only.
echo "==> running ${#ready[@]} service lifecycle(s), $max_jobs at a time"
lifecycle_pids=()
for svc in "${ready[@]}"; do
  while (($(jobs -rp | wc -l) > max_jobs)); do
    wait -n || true
  done
  echo "    start $svc (account ${accounts[$svc]})"
  lifecycle "$svc" &
  lifecycle_pids+=($!)
done
for pid in "${lifecycle_pids[@]}"; do
  wait "$pid" || true
done

# Print the results in service order, then the totals.
echo
echo "==> results (logs in $logs_dir)"
order() {
  local svc
  for svc in "${services[@]}"; do
    grep -E "^$svc/" "$results" || true
  done
}
order | while IFS=$'\t' read -r test status detail; do
  if [[ -n "$detail" ]]; then
    printf '%-4s %s\n       %s\n' "$status" "$test" "$detail"
  else
    printf '%-4s %s\n' "$status" "$test"
  fi
done
passed=$(grep -c $'\tPASS\t' "$results" || true)
failed=$(grep -c $'\tFAIL\t' "$results" || true)
skipped=$(grep -c $'\tSKIP\t' "$results" || true)
order | awk -F'\t' '$2 == "SKIP" { printf "%s\t%s\n", $1, $3 }' >"$run_dir/skips"
echo
conformance_summary "$passed" "$failed" "$skipped" "$run_dir/skips"
((failed == 0))
