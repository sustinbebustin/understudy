# CI

In CI, understudy starts in milliseconds, needs no account, token or network beyond Docker image pulls, and leaves nothing behind when the job ends. The steps are the same on every CI system: start it in the background, wait for it, export the environment, warm the images, run the tests, and keep the evidence when they fail.

## The steps

```sh
understudy serve --seed 1 --log-format json > "$RUNNER_TEMP/understudy.log" 2>&1 &
understudy health --wait 30s
understudy env --format github >> "$GITHUB_ENV"
understudy images pull --runtime python3.13
```

- `health --wait` exits 0 once every service is ready, 4 if the time runs out, and 3 if nothing ever answered.
- `env --format github` writes `AWS_ENDPOINT_URL`, dummy credentials and a region for every later step. Its explanatory comments go to stderr, so the file stays valid. Use `--format dotenv` or `sh` elsewhere.
- `images pull` takes the pinned Lambda base images' pull out of the first test's timing. Skip it if no test runs Lambda.
- `--seed` makes generated identifiers repeat from run to run, [as long as no call overlaps a delivery](configuration.md#common-setups).

After the tests, collect what explains a failure:

```sh
understudy settle --timeout 2m
understudy journal --errors --output json > "$RUNNER_TEMP/journal-errors.ndjson"
understudy snapshot save "$RUNNER_TEMP/state.tar.gz"
```

`settle` waits until no delivery, invocation or poll is pending, and exits 4 naming what is still running if the timeout passes. Upload the journal lines and the snapshot as artifacts: `understudy snapshot inspect` and `snapshot load` reproduce the failing state on a laptop.

## GitHub Actions

```yaml
- name: Start understudy
  run: |
    understudy serve --seed 1 --log-format json > "$RUNNER_TEMP/understudy.log" 2>&1 &
    understudy health --wait 30s
    understudy env --format github >> "$GITHUB_ENV"
    understudy images pull --runtime python3.13

- name: Test
  run: uv run pytest

- name: Collect understudy evidence
  if: failure()
  run: |
    understudy journal --errors --output json > "$RUNNER_TEMP/journal-errors.ndjson"
    understudy snapshot save "$RUNNER_TEMP/state.tar.gz"
```

Hosted Ubuntu runners have Docker, so Lambda functions run as they do locally. A workflow installs a pinned release with `go install`; [examples/github-actions](../../examples/github-actions/) has a complete workflow.

## Parallel jobs on one machine

Either give each job its own server on a free port:

```sh
understudy serve --listen 127.0.0.1:0 --ready-file ready.json
```

Read the endpoint from `ready.json` once it appears (`{"endpoint": "http://127.0.0.1:40937", "pid": 1749456}`), and pass it to the CLI as `UNDERSTUDY_ENDPOINT`.

Or share one server and give each job its own account with a 12-digit access key (`understudy env --account 100000000001`): accounts never see each other's resources.

Go test suites can skip the server process entirely with [`understudytest`](sdks.md#go-tests-with-understudytest), which starts one in-process emulator per test.

## Docker Compose

Run the image as a service next to the application, with the port published on loopback and the Docker socket mounted for Lambda; the [README](../../README.md#docker) shows the `docker run` form, and [examples/docker-compose](../../examples/docker-compose/) a compose file. The image's healthcheck runs `understudy health`, so `depends_on: condition: service_healthy` waits for it.

## Docker-in-Docker

Where the job's Docker is a `docker:dind` service, point `DOCKER_HOST` at it as for the Docker CLI:

- Without TLS (`DOCKER_TLS_CERTDIR` empty on the service), set `DOCKER_HOST=tcp://docker:2375`.
- With dind's default TLS, set `DOCKER_HOST=tcp://docker:2376`, `DOCKER_TLS_VERIFY=1` and `DOCKER_CERT_PATH` to the client certificates the service writes to `/certs/client`, which the runner shares with the job (GitLab's `volumes = ["/certs/client"]` runner setting).

In GitLab CI, with an image that has `understudy` on its `PATH`:

```yaml
test:
  image: registry.example.com/team/ci-with-understudy
  services:
    - docker:dind
  variables:
    DOCKER_HOST: tcp://docker:2376
    DOCKER_TLS_VERIFY: "1"
    DOCKER_TLS_CERTDIR: /certs
    DOCKER_CERT_PATH: /certs/client
  script:
    - understudy serve --seed 1 > understudy.log 2>&1 &
    - understudy health --wait 30s
```

Function containers run inside the dind service and reach understudy at the job container's address on the job's network, so understudy runs in the job itself, not on another host. `understudy doctor` shows the transport and the detected topology; against a dind service with TLS, from a job container:

```text
[OK]    docker         Docker 29.9.0 (Alpine Linux v3.24 (containerized)) at tcp://docker:2376 over TCP with TLS, certificates from /certs/client; access to the daemon is root-equivalent on its host
[OK]    topology       remote daemon at 172.22.0.2 (understudy at 172.22.0.3)
```

Code is copied into function containers rather than mounted, since the daemon cannot see the job's files, and DynamoDB Local's port is published on the dind service's address. A daemon reached on `127.0.0.1`, such as a dind port published on the runner, is taken to be the runner's own, and functions on it cannot reach understudy; run the job in a container on the service's network instead.

## Self-hosted runners

understudy removes its containers when it stops. If a run crashes, the next `understudy serve` on the machine sweeps the containers of runs whose process is gone, and `understudy cleanup --persist DIR` removes those of a crashed run that used `--persist DIR`. A second SIGINT or SIGTERM while understudy is stopping is such a crash: it exits at once, before it has removed its containers or written the last `--persist` checkpoint. The `understudy shutting down` line it logs at the first signal says so and names what removes the containers of that run; it is logged at `info`, so `--log-level warn` or `error` hides it.

Which leftovers a later `serve` sweeps depends on how the dead run was started:

- Without `--persist`, a later `serve` sweeps them when it runs in the same boot and PID namespace as the dead run, on a system with `/proc`. A run in a PID namespace of its own, as in the container image, is never swept, and neither is a run on macOS: those need `cleanup --all`.
- With `--persist DIR`, they go only at the next `serve` on that directory or with `cleanup --persist DIR`, so a job that takes a fresh directory for each run is never swept and needs one of the cleanup commands.

`understudy cleanup` with neither flag takes the directory from the configuration file or `UNDERSTUDY_PERSIST`, and exits 2 when neither names one. `cleanup --all` removes every understudy container on the Docker daemon, including those of servers still running, so keep it for between jobs.
