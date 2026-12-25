# AgentOS

## The simulacrum

A **simulacrum** is an agent runtime that models a reference computer at its command and tool interfaces without running a guest kernel or a hypervisor for the session.

AgentOS gives agents a Unix-like shell in a Go process. A swarm shares a
read-only base image, and each writable session keeps its own changes in a
copy-on-write overlay. Read the [simulacrum contract](docs/SIMULACRUM.md) for
observable behavior, refusal and verification requirements, and current limits.

![Five stacks from hardware up. Guest kernels answer syscalls in a VM and a Firecracker microVM, the host kernel does so in a container, the Sentry in gVisor, and a Go shell interpreter answers command text in the simulacrum.](docs/simulacrum-stack.svg)

## Run a swarm locally

Run this from the checkout root with the Go toolchain specified in
[`go.mod`](go/go.mod), `curl`, and Python 3. The [example run spec](go/testdata/swarm/run.json)
pairs a read-only world with JSONL tasks and a loopback fake model. The fake
model asks the virtual shell to read a file before submitting each answer.
`--no-sandbox` is for this trusted fixture only and bypasses the harness's
process sandbox on platforms where it is available.

```sh
(
  set -eu
  demo=$(mktemp -d "${TMPDIR:-/tmp}/agentos-swarm.XXXXXX")
  fixture=go/testdata/swarm
  port=${AGENTOS_DEMO_PORT:-18480}
  endpoint="127.0.0.1:$port"

  export GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOWORK=off
  (cd go && go build -p 2 -o "$demo/agentos" .)
  cp "$fixture/run.json" "$fixture/tasks.jsonl" "$demo/"
  printf '%s\n' local-demo > "$demo/fake.key"
  "$demo/agentos" image --out "$demo/world.tar.gz" --add "demo=$fixture/world"

  "$demo/agentos" fakeapi --listen "$endpoint" --script "$fixture/fakeapi.json" &
  server=$!
  trap 'kill "$server" 2>/dev/null || :; wait "$server" 2>/dev/null || :' EXIT
  curl --noproxy '*' --fail --silent --show-error --max-time 2 \
    --retry 5 --retry-connrefused --retry-delay 1 "http://$endpoint/stats" >/dev/null
  kill -0 "$server"

  "$demo/agentos" run "$demo/run.json" --out "$demo/output" --no-sandbox \
    --set "backends.fake.base_url=http://$endpoint"
  "$demo/agentos" report "$demo/output"
  printf 'Run files are in %s\n' "$demo/output"

  python3 - "$demo/output" <<'PY'
import json
from pathlib import Path
import sys

output = Path(sys.argv[1])
status = json.loads((output / "status.json").read_text())
if (status["accepted"], status["total"], status["spent"]) != (2, 2, 0):
    sys.exit("Expected both demo tasks to be accepted at zero model cost.")

answers = [json.loads(line) for line in (output / "answers.jsonl").read_text().splitlines()]
expected_ids = {"read-welcome", "record-welcome"}
if (len(answers) != len(expected_ids)
        or {answer["id"] for answer in answers} != expected_ids
        or any(answer["verdict"] != "schema_valid" for answer in answers)):
    sys.exit("Expected one schema-valid answer for each demo task.")
PY
)
```

The block succeeds when both tasks produce schema-valid answers at zero model
cost. The temporary run directory holds the status, answers, and journal. Set
`AGENTOS_DEMO_PORT` to an unused loopback port if the default port is occupied.
The spec's `max_sessions` limits active sessions and `max_inflight` limits
concurrent model requests. See the [Go run-spec guide](go/README-go.md) for model
backends, verifiers, and run controls.

## Build and test

In a local Linux/amd64 sample with Go 1.27.2, the cached vendored build took
**0.43 s**, vet passed, and the Go suite reported **251 passed, 3 skipped**,
including a pass for the run-spec parity test.

Run from the checkout root. The test count uses top-level test results.

```sh
(
  set -e
  cd go
  export GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off GOWORK=off
  go version
  time -p go build ./...
  go vet ./...
  log=$(mktemp)
  go test -p 2 -count=1 -v ./... >"$log" 2>&1 || { cat "$log"; exit 1; }
  awk '/^--- PASS:/{p++} /^--- SKIP:/{s++} END{print p+0, "passed,", s+0, "skipped"}' "$log"
  grep '^--- PASS: TestTauCetiFlagParityGolden ' "$log"
)
```

## Base image load

The public demo fixture took **0.982 ms** per load and allocated **60.9 KiB**
of Go heap per load in the sample below. The benchmark builds the demo archive
outside the timed loop and measures loading and indexing it. Heap allocation
includes transient buffers. Build and load timings vary with the machine and
caches.

```sh
(
  set -e
  cd go
  export GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off GOWORK=off
  go test -p 2 -run '^$' -bench '^BenchmarkLoadSwarmWorld$' -benchmem -benchtime=100x .
)
```

The [Python prototype](README-prototype.md) records the earlier virtual-computer
experiment. AgentOS is [MIT licensed](LICENSE).
