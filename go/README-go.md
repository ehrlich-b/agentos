# AgentOS Go

## One spec, one run

A run spec binds the world image, JSONL tasks, profile, verifier pipeline, model
backends, and admission policy. Paths in a spec are relative to that file.
Use `~/` for credential references in your home directory.

```sh
agentos run rh-map-1120.json --dry-run
agentos canary rh-map-1120.json
agentos run rh-map-1120.json
agentos resume runs/rh-map-1120
agentos report runs/rh-map-1120 --json
```

`run` opens the canary barrier before starting bulk work. A passing receipt is
bound to the binary, resolved configuration, and input content. The canary and
run commands default to `runs/NAME-canary` and `runs/NAME`; both accept `--out`.
Use `--set backends.arli.max_inflight=3` for an override on either command.
Passing the same overrides to both commands lets the run reuse the receipt.

### Human approval for virtual sudo

Add a top-level `sudo` object to a run spec to let tasks ask the named person
to approve virtual commands. For example, this policy refuses `rm` even
after the person approves it:

```json
{
  "sudo": {
    "approver": "Casey",
    "timeout": "45s",
    "policy": {
      "version": 1,
      "rules": [
        {"id": "no-rm", "commands": ["rm"], "when": "always", "message": "rm is unavailable under sudo"}
      ]
    }
  }
}
```

The model calls `sudo COMMAND [ARG...]` as a standalone bash tool call. Quote
arguments literally. Expansions, shell operators on the invocation itself,
assignments, redirections, and sudo options such as `-u`, `-i`, `-s`, and `-E`
are refused. `sudo -- COMMAND` ends option parsing. With no approver configured,
the command is refused immediately and creates no request.

```sh
agentos report RUN_DIR
agentos approve RUN_DIR REQUEST_ID --by Casey
agentos deny RUN_DIR REQUEST_ID --by Casey
agentos report RUN_DIR --json
```

Choose one answer using the pending request ID printed by `report`. The supplied
name must match the spec's approver. The name is a recorded label. Requests are
written under `sudo-requests/` in the run output and list the task, attempt,
virtual computer, working directory, and command. The run masks credentials in
the recorded working directory and command. Approval runs the original command.
Reports show the answer, elapsed wait, and the name on a human answer. Answers
are final and expired requests cannot be answered, including after a restart.

A request waits up to `timeout` (30 seconds by default), bounded by the remaining
attempt, stall, and rental-budget time. Waiting makes no model calls. Denial or
timeout exits 1 without running the command. With approval and time remaining
in the task, the command runs once in the virtual world and returns its usual
output and exit status. Sudo changes no privileges. The declared rules use the
same version and rule form as
[`shell-policy.v1.json`](shell-policy.v1.json) and apply in addition to the normal
shell policy. Provide a rules array, using `[]` for no additional refusals.

### Forking attempts

Set `tasks.fork_after_turn` to a positive turn number and `tasks.attempts`
to the maximum number of continuations. For example, this task configuration
shares the first two turns across up to four attempts:

```json
{"tasks":{"file":"tasks.jsonl","profile":"lean_proof","attempts":4,"max_turns":12,"fork_after_turn":2}}
```

The checkpoint captures the overlay, shell working directory, and conversation
after every tool result for the configured turn. The first attempt continues from
there. Each later attempt starts at turn 3 with the same message prefix and a
private overlay. On a backend that caches prompts, identical prefix bytes let
the backend reuse cached tokens. The scheduler stops after an accepted result.

Omit the option or set it to zero to start each attempt from the initial world.
If a task stops early or its turn limit leaves no continuation, there is no
checkpoint to reuse. Checkpoints are in memory. On resume the next scheduled
attempt recreates the checkpoint if it reaches the configured turn. Rejections
after the checkpoint can stop a branch while leaving other attempts available.

Checkpoint and fork share the immutable image and overlay in constant time.
On the Tau Ceti image `image-tauceti-b608709-1121.tar.gz`, a fork took about
62 ns with an empty overlay and 38 ns with 128 files totaling 512 KiB. Both
cases allocated 128 B per operation. This measurement used Go 1.27.2 on an AMD
Ryzen 9 6900HX with the image loaded before timing. The benchmark takes an
optional image path.

```sh
go test -p 2 -run '^$' -bench '^BenchmarkWorldFork$' -benchmem -benchtime=20000x -cpu=2 -world-image image.tar.gz
```

### RH map

Save as `rh-map-1120.json`. The `prompt` profile uses a read-only world and submits
JSON answers. Task rows can supply `prompt`, `inline`, `params`, `schema`, and
`max_turns` alongside their `id`. Each attempt stays with its selected backend.
The three billing bases are reported independently, and the Luna cap uses the
configured reservation for output tokens, including reasoning.

```json
{
  "version": 1,
  "name": "rh-map-1120",
  "world": {"image": "map/world.tar.gz", "access": "read_only"},
  "tasks": {"file": "map/tasks.jsonl", "profile": "prompt", "attempts": 2, "max_turns": 6},
  "prompt": {"preamble_file": "map/PREAMBLE.md", "inline_max_bytes": 330000, "inline_overflow": "reject"},
  "verifiers": [
    {"name": "schema", "type": "schema", "schema_source": "task", "when": "inline", "on_reject": "feedback"},
    {"name": "audit", "type": "review", "backend": "luna", "sample": 0.03, "when": "inline", "authority": "provisional", "on_reject": "flag"}
  ],
  "backends": [
    {"name": "arli", "provider": "openai-compat", "base_url": "http://127.0.0.1:18431", "model": "DeepSeek-V4.1-Flash-1017",
     "auth": {"type": "none"}, "headers": {"X-Arli-Job": "rhmap"}, "billing": "flat", "priority": 1, "max_sessions": 5, "max_inflight": 4},
    {"name": "sail", "provider": "sail", "tier": "balanced", "auth": {"type": "key_file", "path": "~/.config/agentos/sail.key"},
     "billing": "metered", "budget_usd": 10, "priority": 2, "weight": 3, "max_sessions": 24, "max_inflight": 24},
    {"name": "luna", "provider": "openai-plan", "model": "gpt-6-luna", "effort": "low", "transport": "ws", "auth": {"type": "chatgpt_plan"},
     "billing": "plan", "budget_usd": 50, "reserve_output_tokens": 24000, "priority": 2, "weight": 1, "max_sessions": 12, "max_inflight": 12}
  ],
  "pool": {"affinity": "attempt", "failover_after_errors": 3, "max_cold_restarts": 2, "tail_drain_tasks": 40},
  "policy": {
    "canary": {"tasks_per_backend": 5, "min_accept_rate": 0.8, "max_usd_per_accept": 0.08},
    "yield_guard": {"scope": "per_backend", "window": 100, "min_accept_rate": 0.75},
    "rejection": {"warn": 2, "stop": 3},
    "duplicate": {"rate": 0.05}
  },
  "output": {"exports": [{"format": "answers-jsonl", "path": "answers.jsonl"}]}
}
```

### Tau Ceti proof run

Save as `tauceti-prove.json`. The `lean_proof` profile retains the Lean tools and
writes kernel-checked packets. Proof rows may put `project`, `path`, `file`, and
`decl` inside `params` or use the existing top-level fields.

```json
{
  "version": 1,
  "name": "tauceti-prove",
  "world": {"image": "image.tar.gz", "access": "overlay", "cwd": "/work/tauceti"},
  "project": {
    "root": "/work/tauceti",
    "id": "tauceti@3780371ca1bebf9f1c2bb3d753e4bb56c9526023",
    "allowed_homes": ["TauCeti"],
    "roadmap_homes": {"TauCetiRoadmap": "TauCeti", "TauCeti": "TauCeti"},
    "dependency_roots": ["/work/mathlib"]
  },
  "tasks": {"file": "tasks.jsonl", "profile": "lean_proof", "attempts": 2},
  "verifiers": [{"name": "lean", "type": "lean", "url": "http://127.0.0.1:18471", "secret_file": "~/.config/agentos/node.secret", "when": "inline", "authority": "gate", "on_reject": "feedback"}],
  "backends": [{"name": "deepseek", "provider": "deepseek", "model": "deepseek-flash", "auth": {"type": "key_file", "path": "~/.config/agentos/deepseek.key"}, "billing": "metered", "budget_usd": 1, "max_sessions": 2, "max_inflight": 2}],
  "pool": {"affinity": "attempt"},
  "policy": {"canary": {"tasks_per_backend": 4, "min_accept_rate": 0.25}}
}
```

`world.cwd` sets the shell's initial directory and the base for relative review
paths. It defaults to `/work` and must name a directory in the virtual world.
`project.root` is the absolute virtual directory for project-relative proof
task paths and generation outputs. It also defaults to `/work`.

Flag-based proof runs can use `--spec FILE` to load these settings and the
spec's default image. Inspect the resulting JSON with
`agentos run --print-spec [legacy flags]`. Use `--no-sandbox`, `--metrics-addr`,
and `--drain-file` on the CLI. macOS provides the runner's process sandbox.

Legacy flag invocations still work. Inspect their equivalent JSON with
`agentos run --print-spec [legacy flags]`. The emitted `legacy.mode: "run"`
selects the same task format when AgentOS opens the spec. For formalization and
decomposition, validate that JSON with `agentos run SPEC --dry-run` and use
legacy flags to execute the run. Use `--no-sandbox`, `--metrics-addr`, and
`--drain-file` on the CLI. macOS provides the runner's process sandbox.
See SECURITY.md for the isolation boundaries.

### Context options for local thinking models

Proof runs can reduce replayed text with three independent options. A flag-based
run can add `--replay-reasoning=latest --compact-tool-output --front-load-context`.
For a positional run spec, use the corresponding `context` keys:

```json
{"context":{"replay_reasoning":"latest","compact_tool_output":true,"front_load_context":true}}
```

- `replay_reasoning` defaults to `all`. With `latest`, Chat Completions requests
  carry the most recent assistant reasoning. Earlier text is omitted, with a
  short marker wherever DeepSeek-compatible tool histories require a value.
- `compact_tool_output` defaults to `false`. A later single-file read or edit
  supersedes earlier results for that path, and a later Lean check supersedes
  earlier check output. The newest results remain intact. Shell outputs that
  combine files, search results or unrelated commands are retained.
- `front_load_context` defaults to `false`. The initial proof task shows the
  imports, complete target declaration and about 200 surrounding source lines.
  The full file remains available to the virtual shell and the Lean checker.

Replay changes can shorten the prefix a provider can reuse from its prompt
cache. The options do not change the requested reasoning effort or output limit.

Build and test offline with Go 1.26 or newer:

```sh
GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOCACHE="$PWD/.gocache" GOPROXY=off go build -o agentos .
GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOCACHE="$PWD/.gocache" GOPROXY=off go test -v ./...
```

The subcommands are:

```sh
agentos image --out project-image.tar.gz --add 'project=/path/to/project:**/*.lean,*.md,docs/**'
agentos shell --image project-image.tar.gz 'pwd && ls'
agentos shell --spec tauceti-prove.json 'pwd && ls'
agentos peak
agentos node --base /path/to/project --env /path/to/env.sh --listen 127.0.0.1:18471 --slots 2 --work /path/to/work --secret-file /path/to/node-secret
agentos run --spec tauceti-prove.json --tasks tasks.jsonl --out output --lanes 2 --attempts 2 --budget-usd 1 --lean-url http://127.0.0.1:18471 --node-secret-file /path/to/node-secret --no-sandbox
```

`agentos image` packs local directories and regular UTF-8 files without NUL
bytes. It skips symlinks without following them and skips other non-regular
files. If selected entries are omitted, stderr shows the total, the first ten
image-relative paths in lexical order with reasons, and the remaining count.
Paths excluded by the `--add` globs do not count.

Use `agentos image --strict --out image.tar.gz --add 'docs=./docs'` to fail
on any omission before creating or replacing the archive. By default the
command writes the image with the remaining entries.

`shell` interprets commands against an in-memory copy-on-write world.
The image is mounted under `/work`. `run` contacts the
configured model and Lean endpoints, reads its key file, and writes the journal,
status, and accepted packets to disk. `node` starts actual Lean processes on
Linux inside bubblewrap. `--lean-ssh` additionally starts a real SSH tunnel.
The test suite uses disposable keys and the fake model and Lean handlers.

The node keeps up to 256 MiB of check and elaboration verdicts in `<work>/cache`.
Use `--cache-max-bytes` to set a different limit in bytes, or set it to `0` for
unlimited storage. The least recently used verdicts are evicted first.

For the Linux node, `ELAN_HOME` identifies the toolchain (default `~/.elan`),
and `AGENTOS_LEAN_READONLY_PATHS` may list additional absolute cache paths,
separated by `:`. Only add paths the trusted environment script needs; the
script is sourced inside the jail. `AGENTOS_LEAN_TIMEOUT` is a positive Go
duration, default `150s`, applied separately to each Lean invocation. The
node requires bubblewrap and `/usr/bin/prlimit`, `nice`, and bash. The jail
limits and their significant limitations are described in SECURITY.md.
Use `go test -v` when checking for environment-dependent skips: ordinary
`go test` suppresses a passing package's skip messages.

Accepted `/check` verdicts include `axioms` in Lean's printed order, with `[]`
for axiom-free proofs. `command` is the checker argument vector for the
invocation that printed the list, and `exit` is its exit code. `stdout`
contains the single verified `#print axioms` report from the checker's
stdout tail, capped at 20,000 bytes. Output from submitted code and the
checker's framing markers are excluded. `lean_toolchain` is the version
reported by `lake env lean --version` inside the jail at startup. `base_sha`
is the startup revision from the project's `BASE_SHA` file or its Git HEAD.
Run the node against a fixed base and toolchain for the life of the process.
`run` preserves these fields in each accepted packet's `check.json`. Older
packets still load with the fields absent.

On macOS, run the sandbox enforcement tests and collect recent denial logs
with this command (it prints the logs even if a test fails):

```sh
(AGENTOS_SANDBOX_DEBUG=1 GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go test -count=1 -v -run '^(TestSandboxEnforcement|TestSandboxRunIntegration)$' .; test_status=$?; /usr/bin/log show --style compact --last 2m --predicate 'eventMessage CONTAINS[c] "deny"'; exit "$test_status")
```

The tests use local fake services and disposable credentials. If a test fails
after profile capture starts, it prints the path to a retained profile file;
an empty file means profile generation did not complete. The profile contains
local paths, so treat it and the system logs as diagnostic data.

The shell implements a subset of Unix command options, including a limited
`awk` expression language that rejects unsupported programs. The SSH tunnel's
readiness and failure handling, the Linux jail and real
Lean's diagnostics and axiom output need further validation. The node listens
on loopback only; its proof filter and jail should not be treated as a reviewed
security boundary. The local in-process HTTP tests avoid opening sockets because
this development environment denies local listener binds.

For a local simulated model, use a disposable key file (any nonempty bearer
value is accepted) and run:

```sh
agentos fakeapi --listen 127.0.0.1:18480 --chaos '429=0.02,500=0.01,cut=0.01,slow=0.01,tps=2000'
agentos run --base-url http://127.0.0.1:18480 --key-file /path/to/test-key --node-secret-file /path/to/node-secret --no-sandbox [other run options]
```

The server supports HTTP/1.1 and cleartext HTTP/2. The model client uses HTTP/1.1 for non-DeepSeek HTTP URLs and HTTPS negotiation for HTTPS. The DeepSeek HTTP path retains h2c. `/stats` reports
request, token, cache, connection and in-flight totals. The fake cache counts
consecutive matching 64-token prefix blocks using four bytes per token; it is an
approximation, not an implementation of DeepSeek's provider cache. Chaos
probabilities are independent numbers from 0 to 1; `slow` delays the first
token by one second and `tps` sets the approximate output rate. Truncated
streams omit their final usage, so the run budget conservatively charges the
in-flight estimate in that case.

`--script rules.json` accepts an ordered JSON array. Each rule may match
`task_id`, `turn` (starting at 1), and `last_tool_contains`; omitted fields match
anything. The first matching rule emits either `text`, one `tool` with an
`arguments` object, or `tool_calls` with an array of objects containing `name`
and `arguments`. Unmatched turns use the built-in simulated Lean workflow.
For example:

```json
[{"task_id":"example","turn":1,"tool":"bash","arguments":{"command":"cat Proof.lean"}},
 {"last_tool_contains":"type mismatch","tool":"finish","arguments":{"status":"stuck","summary":"No proof"}}]
```

The test suite reuses this handler for a 16-lane run with chaos and tests h2c
multiplexing over in-memory connections. The separate CLI and socket integration
test skips when the operating system prohibits local listener binds.

## Numbers

Measurements use the Tau Ceti b608709 proof-burn image with 45,378 files,
121,489,961 compressed bytes, and 547,533,408 bytes of file contents. The
benchmark figures are medians of five fresh processes per revision and
benchmark on Linux amd64, Go 1.27.2, with `GOMAXPROCS=2` and a warm
filesystem cache. The before measurements use the original in-memory loader.
Base RSS is sampled immediately after load, using Linux's page-table totals
when available. A separate forced GC measures live heap.

| Metric | Before | After |
| --- | ---: | ---: |
| Base load (s) | 5.722 | 4.537 |
| Base RSS (bytes) | 896,380,928 | 586,055,680 |
| Live heap after GC (bytes) | 591,934,384 | 557,438,808 |
| Total allocated during load (bytes) | 1,952,788,224 | 603,805,824 |
| Full-image grep (s) | 1.875 | 1.470 |
| Total allocated during grep (bytes) | 246,245,808 | 33,999,544 |
| Empty simulacrum creation (ns) | 435.6 | 90.9 |
| Empty simulacrum allocation (bytes) | 256 | 112 |

Base RSS fell 34.62%. Full-image grep time changed -21.61%.

The fake API accepted all 1,000 answers in 21.005 s. The first request
arrived at 7.115 s. RSS was 1,060,466,688 bytes at the barrier and peaked
at 1,123,454,976 bytes. Estimated active overhead was 537,399 bytes each.

Four MiB slabs hold small files as immutable string slices. They avoid
temporary per-file byte buffers, string copies, and most per-file allocation
padding.
Directory indexing records each entry once. Grep reads one line at a time
from the shared text. Empty simulacra share the base and allocate their
overlay maps and shell census when first needed.

The soak runs a read-only spec against the in-process fake API. Each
simulacrum reads the shared README and submits one schema-checked answer.
A barrier at the first model request holds all 1,000 simulacra active at
once. Time to first request includes image load and run setup. Peak RSS
includes the base, the runner, transcripts, and the fake API. The per-active
simulacrum estimate is the peak RSS above the median base-only RSS divided
by 1,000.

Run from `go/` with an absolute image path:

```sh
export AGENTOS_DENSITY_IMAGE="$(pwd)/image.tar.gz"
export GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off GOMAXPROCS=2
for bench in BaseLoad FullImageGrep; do
  go test -p 2 -run '^$' -bench "^BenchmarkDensity${bench}$" -benchtime=1x -count=1 -benchmem -v .
done
go test -p 2 -run '^$' -bench '^BenchmarkDensityWorldFork$' -benchtime=500000x -count=1 -benchmem .
go test -p 2 -run '^TestDensitySoak$' -count=1 -v .
```

The full-image grep benchmark counts literal `theorem` matches through
the shell's grep implementation with benchmark-only scan limits. Its output
digest is compared across revisions.

## Providers

DeepSeek is the default. For Sail, put the API key in
`~/.config/agentos/sail.key` and use:

```sh
agentos run --provider sail --sail-tier balanced --long-start \
  --tasks tasks.jsonl --image image.tar.gz --out output --lanes 2 \
  --attempts 2 --budget-usd 1 --lean-url http://127.0.0.1:18471 \
  --node-secret-file /path/to/node-secret --no-sandbox
```

Sail Balanced costs $0.07 per million uncached input tokens, $0.005 per
million cached input tokens, and $0.22 per million output tokens. `asap` is
also supported. Flex costs $0.05, $0.004, and $0.15 respectively and uses
the Responses API in background mode. Use `--sail-tier flex --long-start` for
a first-request queue window of 70 minutes; subsequent requests in the same
chain use `--first-token-timeout-followup` (default 3m). Without `--long-start`,
every request has 10 minutes. Flex uses these queue
deadlines instead of `--first-token-timeout` and `--stream-idle-timeout`.
A timed-out accepted response is cancelled without resubmitting it. `--max-inflight` limits
submitted requests, and the request journal records per-attempt queue times,
poll counts, and cancellations.
`--price UNCACHED,CACHED,OUTPUT` overrides the provider's prices per million
for budgeting. `--first-token-timeout` and `--stream-idle-timeout` accept Go
durations. For streaming tiers, `--long-start` gives the first model request
of each lane, task, and attempt a 20-minute first-token window by default.
Later model requests in that chain use `--first-token-timeout-followup` (default
3m). Both windows are protected from the lane watchdog. An explicit
`--first-token-timeout` sets the first request window. In model review mode,
Flex and `--long-start` disable the overall review deadline; request and attempt
deadlines still apply.

Sign in with ChatGPT to use plan-backed inference:

```sh
agentos login openai
agentos models --provider openai-plan
agentos run --provider openai-plan --model gpt-6-luna \
  --tasks tasks.jsonl --image image.tar.gz --out output --lanes 2 \
  --attempts 2 --budget-usd 1 --lean-url http://127.0.0.1:18471 \
  --node-secret-file /path/to/node-secret
agentos logout openai
```

`login` and `logout` run as trusted interactive commands without the process
sandbox. Login opens a browser unless `--no-browser` is specified; the default
callback port is 1455. Both `run` and `generate` support plan inference. The default
plan reasoning effort is `max`; `--effort` can select `low`, `medium`, `high`,
`xhigh`, or `max`. Plan inference uses one WebSocket per lane attempt, reusing
it for continuation; `--plan-transport http` selects the previous HTTP transport.
The journal records the transport, socket reuse, and whether a previous response
ID was used. Plan usage has
no dollar price, so `api_equivalent_usd` uses the configured per-model API
prices for budgeting. An unrecognized model requires `--price`. A budget is
reserved before each request, but Responses does not support an output-token
limit here, so a single response can exceed the remaining estimate. Each plan
conversation uses an opaque, stable prompt cache key. If the endpoint rejects
it or the optional encrypted-reasoning include, the client drops that field and
journals the change. A stream interrupted by a server error is retried once;
`may_double_bill` marks the retry. The journal records terminal stream events,
error codes and redacted messages, incomplete reasons, and the last five event
types. Set `AGENTOS_PLAN_SSE_DEBUG` to a file path to append JSON lines of event
types and error codes for each stream. Debug output excludes messages, response
content and credentials; protect the file as operational metadata.

## Legacy read-task flags

Build a world image with `agentos image --out image.tar.gz --add 'docs=./docs'`.
Each line in `read.jsonl` describes one task. For example:

```json
{"id":"overview","kind":"read","prompt":"Summarize the source in two sentences.","inline":["docs/overview.md"],"schema":{"type":"object","properties":{"summary":{"type":"string","maxLength":500}},"required":["summary"],"additionalProperties":false},"max_turns":6}
```

Paths in `inline` are relative to the image root at `/work`. Start each prompt
with any text common to the batch, then add task-specific instructions. AgentOS
sends the shared system prompt first, followed by the task prompt and the
requested files in order. It includes up to `--inline-max-bytes` bytes of file
contents (default 400000) and marks any truncation. The virtual `bash` starts
in `/work` so the model can read more of the image.

The model calls `submit_answer` with a JSON value. The validator supports
`type`, `properties`, `required`, `enum`, `items`, `maxLength`, and
`additionalProperties`. Validation errors include the JSON paths to correct.
Three consecutive identical invalid submissions stop the task, even if the
model uses bash between submissions. `max_turns` sets the per-attempt limit
when present. Otherwise the run's `--max-turns` applies.

An all-read file defaults to `--check-mode schema` and needs no Lean endpoint
or secret. With `--tasks-follow` and `--node-secret-file`, the default is `lean`
so a run can accept proof rows appended after startup. Set `--check-mode schema`
to restrict a follow run to read rows. Mixed files use `lean` or `review` for
their proof rows and schema validation for their read rows. Resuming a follow
run restores its recorded check mode. Start a new run to accept proof rows
after a follow run recorded `schema`.

`OUT/answers.jsonl` records each accepted answer with the provider, model,
turns, usage, and cost of the accepting attempt. `agentos report OUT` includes
spending across all attempts.
`agentos run --resume OUT --no-sandbox` skips tasks with saved answers. Repeat
any inline `--header` flags from the original command when resuming. The
journal excludes their values. `--canary N` runs only the first N input rows,
then prints budget dollars per task, acceptance rate, and median turns.

**Sail Balanced**, with the standard Sail key file and a $1 budget:

```sh
agentos run --tasks read.jsonl --image image.tar.gz --out read-sail \
  --provider sail --sail-tier balanced --lanes 8 --budget-usd 1 --no-sandbox
```

**OpenAI plan**, with Luna. Its budget uses API-equivalent cost and the
recorded inference charge is zero.

```sh
agentos login openai
agentos run --tasks read.jsonl --image image.tar.gz --out read-luna \
  --provider openai-plan --model gpt-6-luna --lanes 4 --budget-usd 1 --no-sandbox
```

**Local key-holding proxy**, with a zero token price:

```sh
agentos run --tasks read.jsonl --image image.tar.gz --out read-proxy \
  --base-url http://127.0.0.1:18431 --model DeepSeek-V4.1-Flash-1017 \
  --key-file none --header X-Arli-Job=rhmap --price 0,0,0 \
  --lanes 8 --budget-usd 0 --no-sandbox
```

### Multiple backends and cache affinity

Save this configuration as `backends.json` to combine the three endpoints:

```json
[
  {"name":"sail-balanced","provider":"sail","sail_tier":"balanced","budget_usd":0.35,"max_inflight":4},
  {"name":"luna","provider":"openai-plan","model":"gpt-6-luna","budget_usd":0.65,"max_inflight":2},
  {"name":"local-proxy","provider":"deepseek","base_url":"http://127.0.0.1:18431","model":"DeepSeek-V4.1-Flash-1017","key_file":"none","price":[0,0,0],"budget_usd":0,"max_inflight":4,"headers":{"X-Arli-Job":"rhmap"}}
]
```

```sh
agentos run --tasks read.jsonl --image image.tar.gz --out read-multi \
  --backends backends.json --lanes 10 --budget-usd 1 --no-sandbox
agentos report read-multi
```

Each backend has its own provider client, optional budget, and concurrent
attempt limit. `weight` defaults to 1. The scheduler compares active attempts
divided by weight among available backends. Each attempt keeps the selected
backend through all turns and transport retries. An exhausted backend budget
or a transient failure that outlasts the provider's retries allows a fresh
attempt on a different backend, with a `cache_cold_restart` journal event.
A restart does not consume a separate `--attempts` slot. The top-level budget
includes API-equivalent plan costs. The zero-price proxy can continue serving
tasks after the paid budget is exhausted.

Backend names distinguish backends even when their provider and model match.
`price` accepts either the CLI price string or an array of three numbers.
Each value in `headers` can be a string or an array of strings. Omit
`budget_usd` to use the shared budget only. `max_inflight` defaults to the
run's request limit. Relative `key_file` paths are resolved from the backend
configuration file's directory. Keep that file available for resume.
The journal, exit reconciliation, and report attribute tasks, accepted results,
budget cost per task, cache-hit rate, and median time to first token to each
backend. A task that restarts can count against multiple backends. A backend
without first-token measurements, such as Sail Flex's background Responses,
has no median TTFT.

## Model request admission

For throughput-oriented `run` and `generate` workloads, use refill admission:
`--admit-target N` limits model requests in flight across the run, and
`--admit-low M` reopens admission when occupancy drops to M or fewer. The gate
admits queued requests together up to N and closes when N is reached. If fewer
requests are queued, it remains open until it reaches N. The default target 0
disables refill; the default low mark is N-1. Set M close to N for continuous
admission, or widen the gap to batch prefills. The lane count must exceed the
target for refill to help. For `run`, `--max-inflight` must also be at least
the target; its default is the lane count. Refill and pulse are alternatives.

On 11/15, a synthetic agent-shaped workload (750 new prompt tokens and 312
output tokens per turn) on 2x B300 measured 5,802 output tokens/s with mixed
admission, 10,707 with a 1s pulse, and 12,110 with refill at target 320 / low
256 or 13,967 at target 384 / low 320. With distinct per-session contexts,
refill reached 12,315 tokens/s with 97% cache hits. Results depend on workload
and hardware. Real AgentOS traffic had P/O ≈ 2.4 uncached prompt tokens per
output token across 38.5K requests on 11/14.

### Refill QoS

With refill enabled, `--priority-lanes N` assigns the first N lanes (zero-based
lanes 0 through N-1) to priority and the remaining lanes to background. The
existing journal numbers lanes from 1, so those are journal lanes 1 through N.
Priority requests can fill an available slot even between refills; background
requests wait for the gate to reopen and for queued priority requests to be
admitted. Each class is FIFO and running requests are never preempted. The
default `--priority-lanes 0` marks all lanes priority; with fair use also off,
the original single-class refill batching is preserved.

`--priority-tok-s A` enables per-priority-lane fair use: a bucket starts with
300×A output tokens, refills at A tokens/s, and is charged for each completed
response, including background responses from a demoted lane. An empty bucket
sends subsequent requests as background until its balance becomes positive;
excess usage is carried as debt. This is a scheduling preference, not an output
limit. Set `--engine-priority` only for a vLLM server started with
`--scheduling-policy priority`; it sends `priority: 0` for priority requests and
`priority: 1` for background requests. The field is omitted by default.

For a simpler timer mode, `--admit-pulse 1s` to `3s` releases queued requests
on a tick or when their combined estimated uncached prompt tokens reach
`--admit-pulse-tokens` (default `32768`), whichever comes first. Pulse defaults
to off and does not wait for running requests. The token threshold applies to
pulse mode only. Tool calls and Lean checks never wait at either gate.

Each `refill` journal event records `size`, `estimated_uncached_tokens`,
`priority_count`, and `background_count`;
`pulse` events also record `trigger` (`tick` or `tokens`). Request and reviewer
request events include `class`, `fair_use_demoted`, `gate_wait_ms`, and
`estimated_uncached_prompt_tokens`
alongside actual `usage.prompt_cache_miss_tokens` for calibration. The first
request of a conversation estimates the whole prompt, including tool definitions;
later requests estimate appended messages at roughly one token per four JSON
bytes. Both commands accept `--metrics-addr` on loopback and write
`metrics-final.prom` at exit (the macOS process sandbox does not support the
metrics listener). Metrics include `agentos_refills_total`, `agentos_refill_size`,
`agentos_refill_estimated_tokens`, `agentos_pulses_total`, `agentos_pulse_size`,
`agentos_pulse_estimated_tokens`, and `agentos_gate_wait_seconds`.

## Run telemetry and reports

An attempt that ends in an operational error is recorded in the journal. The
command exits nonzero if a task's final outcome is an error and no attempt for
that task was accepted. An unsolved task can still be a completed run: outcomes
such as stuck, turn limit, budget, or peak gate are reported in the journal and
do not by themselves make the command fail. Check the report or packets when
accepted proofs are required.

Embed the revision at build time with `-ldflags "-X main.binaryCommit=$(git rev-parse --short HEAD)"`; without it the revision is `dev`. Use `agentos report RUN_DIR` or `agentos report --json RUN_DIR` to summarize the latest run in an appended journal. The report includes per-task attempts, turns, cost, last Lean outcome and elapsed time, request cache hit percentage and connections, retry reasons, tool and Lean outcome counts, Lean timing percentiles, and the top 20 shell command words. Millisecond durations use monotonic elapsed time. Request byte counts are HTTP body bytes or WebSocket frame bytes sent and received, summed across retries; connection IDs are local addresses. A missing first token is recorded as `-1` ms.

An output-limited model response (`finish_reason: length`) is recorded in the transcript but discarded from the conversation, including any partial tool calls. The lane preserves its files and earlier conversation and asks for a smaller next step, at most twice per attempt; a third truncated response ends the attempt as `output_limit`. Continuations still consume the normal turns and budget. The transcript records the discarded completion and the synthetic continuation messages, so it is an audit log rather than a verbatim replay of messages sent to the provider.

Every `journal.jsonl` line has `ts` (UTC RFC 3339 with milliseconds), `run` (random run ID), and `event`. API key values are excluded and redacted from journal string values. The journal contains the following event types:

| Event | Fields |
| --- | --- |
| `run_start` | `commit`, `flags` (including key-file path, never key contents), `task_count`, `lanes`, `budget_usd` |
| `request` | `lane`, `task`, `attempt`, `turn`, `usage` (prompt, prompt cache hit and miss, completion and reasoning tokens), `cost`, `cache_hit_share`, `first_token_ms`, `latency_ms`, `http_status`, `retry_count`, `retry_reasons`, `connection_id`, `connection_ids`, `connection_reused`, `bytes_sent`, `bytes_received`, `finish_reason`, `tool_calls`, optional `error` |
| `tool` | `lane`, `task`, `attempt`, `turn`, `tool`, `args_bytes`, `result_bytes`, `duration_ms`, `result_class`; bash adds `commands` (literal command words) and `exit_status`; Lean adds `client_wait_ms`, `node_time_ms`, `lean_outcome`, `node_cache_hit`, `client_cache_hit`, `slot` |
| `attempt_end` | `lane`, `task`, `attempt`, `attempts_used`, `outcome`, `failure_class`, `turns`, `usage`, `cost`, `wall_ms`, `lean_checks`, `last_lean_outcome` |
| `task_end` | `task`, `attempts_used`, `outcome`, `failure_class`, `turns`, `usage`, `cost`, `wall_ms`, `lean_checks`, `last_lean_outcome` |
| `peak_gate` | `state`, `lane`, `task`, `attempt`, `turn`; the current gate refuses the attempt on a hold, so it does not wait for a release |
| `budget_gate` | `lane`, `task`, `attempt`, `turn`, `error` |
| `error` | `lane`, `task`, `error` for a lane setup failure |
| `run_end` | `stop_reason`, `spent`, `wall_ms` |

`node --log FILE` appends a separate JSONL check log (default `WORK/node.jsonl`) containing `ts`, `sha`, `decl`, `slot`, `queue_wait_ms`, `elaboration_ms`, `axiom_check_ms`, `outcome`, `error_count`, `timeout`, `cache_hit`, and `wall_ms`. Node verdicts include these measurements and use a versioned disk-cache key. Slot 0 means no node slot was acquired, such as a cache hit. Client-side memoization is reported separately from a node cache hit. Client wait includes transport and queueing; node time excludes queueing. A task's wall time spans its first started attempt to its last finished attempt, including any gap between attempts.


Each started attempt writes `transcripts/<task>/<attempt>.jsonl.gz`. Each JSONL record contains a `run` ID and `turn`. `message` records contain the initial system and user messages or a tool result (including its call ID); `completion` records contain the assistant message, reasoning, tool calls and arguments, usage, cost, finish reason, and any request error. The writer flushes each record and closes the gzip stream on attempt exit. Reusing an output directory appends a gzip member, so filter by run ID when reading an attempt from multiple runs. Transcripts contain the full conversation and tool output; protect them accordingly.

In task attempts, `lean_check [path]` in the virtual shell uses the same validation, cache and node as the Lean tool. In standalone `agentos shell` there is no task to check. Python and Perl are unavailable.

#### Text commands

The virtual shell uses C.UTF-8 text behavior. Short switches can be grouped
and a value can follow its option directly or as the next argument. For long
options, use `=` or the next argument for a value. `--` ends option parsing.
Unsupported switches exit nonzero with an `unsupported option` diagnostic.

| Command | Supported options and operands |
| --- | --- |
| `cat` | `-A/--show-all`, `-b/--number-nonblank`, `-e`, `-E/--show-ends`, `-n/--number`, `-s/--squeeze-blank`, `-t`, `-T/--show-tabs`, `-v/--show-nonprinting`. Numbering and blank-line squeezing span inputs. |
| `sort` | `-b/--ignore-leading-blanks`, `-f/--ignore-case`, `-k/--key`, `-n/--numeric-sort`, `-r/--reverse`, `-s/--stable`, `-t/--field-separator`, `-u/--unique`. A key takes a field range with optional character positions and `bfnr` modifiers. A separator takes one byte or `\0`. |
| `head`, `tail` | `-c/--bytes`, `-n/--lines`, `-q/--quiet/--silent`, `-v/--verbose`. A leading `-NUM` selects a line count. A negative `head` count omits from the end and a `+` count starts `tail` at that position. |
| `cut` | `-b/--bytes`, `-c/--characters`, `-d/--delimiter`, `-f/--fields`, `-s/--only-delimited`. Both `-b` and `-c` select bytes. |
| `nl` | `-b/--body-numbering` with `a`, `t` or `n`. Supports default section delimiters. |
| `wc` | `-c/--bytes`, `-l/--lines`, `-m/--chars`, `-w/--words`. |
| `basename` | `-a/--multiple`, `-s/--suffix`, `-z/--zero`. `-s` also enables multiple operands. |
| `tr` | `-d/--delete`. Byte sets support ranges, character classes, escapes and octal bytes. |
| `uniq` | `-c/--count`, `-d/--repeated`, `-i/--ignore-case`, `-u/--unique`. Accepts one input. Use redirection for file output. |
| `ls` | `-1`, `-a/--all`, `-A/--almost-all`, `-d/--directory`, `-l`, `-r/--reverse`, `-R/--recursive`. |

`TestGNUTextCommands` compares stdout, stderr and status against 59 recorded
Bash 5.2 and GNU coreutils 9.7 results in `testdata/gnu-text-commands.json`.

#### Search and comparison commands

`agentos commands` lists the virtual PATH programs in alphabetical order.
Each row contains the program and its embedded definition filename, separated
by a tab. A `-` marks programs without a versioned definition. `egrep` and
`fgrep` share [grep.v1.json](commands/grep.v1.json).

Set `command_options` at the top level of a run spec to limit the options
available in its task shells.

```json
"command_options": {
  "rg": ["--files", "--line-number", "--glob"],
  "grep": []
}
```

Use the canonical command name and list any spelling of each allowed option.
Allowing `--line-number` also allows `-n`, including in a short cluster. An
empty array allows operands only. A command omitted from the map keeps its
default options. Aliases, explicit virtual executable paths, nested shells,
`find -exec`, and `xargs` use the same ceiling. A disabled option exits with
status 2 and rolls back the shell invocation's virtual filesystem changes.

| Command | Supported options and expressions |
| --- | --- |
| `grep`, `egrep`, `fgrep` | [grep.v1.json](commands/grep.v1.json) lists the short and long spellings, including context options, `--glob`, `--include`, and `--exclude`. |
| `rg` | [rg.v1.json](commands/rg.v1.json) lists the short and long spellings, including `--files`, `--glob`, and `--max-count`. Search is recursive and prints file-and-line prefixes by default. `--files` lists paths and `--hidden` includes dotfiles during that traversal. |
| `find` | `-name -iname -path -type -maxdepth -mindepth -newer -empty -size -prune -print -print0 -exec`. Expressions support implicit and explicit AND (`-a`, `-and`), OR (`-o`, `-or`), negation (`!`, `-not`), parentheses and a leading `--`. Use `-exec COMMAND {} \;` for one call per match or `-exec COMMAND {} +` for batches. |
| `xargs` | `-0/--null`, `-r/--no-run-if-empty`, `-n/--max-args`, `-I/--replace` and `--`. The `find -print0 \| xargs -0` idiom preserves spaces and newlines in pathnames. |
| `diff` | Normal output by default or with `--normal`, `-u/--unified` for three lines of context, `-q/--brief` for a difference summary and `--`. Exit status is 0 for identical inputs, 1 for differences and 2 for errors. |

Unsupported options exit nonzero. Search reports option, operand, and regexp
errors with the definition filename. Use `--` before operands that start with
a dash. Include and exclude globs without a slash match basenames. Globs with
a slash match resolved virtual paths, relative to the working directory unless
the glob is absolute. In `rg`, an exclusion takes precedence over an inclusion.
In `grep`, the last matching filter wins.

Both `find -exec` and `xargs` resolve executable paths in the virtual filesystem and support `echo` and `printf` by name. `find -exec … \;` and `xargs -I` check the expanded argument size before allocating replacements. An oversized `find -exec` expansion stops traversal, reports `find: command too long` and exits with status 1.

Recursive traversal uses the virtual filesystem's sorted order. `agentos image` preserves empty directories and source modification times. With a glob filter, it includes the mount directory, matching directories and the parents of included entries. Overlay writes use a deterministic clock. Unified diffs print timestamps in UTC. Repeated lines can admit multiple valid edit scripts. Diff comparisons refuse directory pairs and inputs beyond the comparison limits. Grep regular expressions use Go's regexp engine, with a basic-regexp translation for `grep`.

`TestSimSearchGNUParity` builds and loads a world image from the fixture and compares stdout, stderr and exit status against 93 recorded cases under `testdata/search-gnu`. The reference commands ran under GNU Bash 5.2, coreutils 9.7, grep 3.11, findutils 4.10 and diffutils 3.10 with the C locale and UTC timestamps. From `go/`, run `python3 testdata/search-gnu/record.py --check` to verify the recording against host tools or omit `--check` to print a new recording.

`agentos run --search-tool` opt-in adds `lean_search` to the lane's tools and
prompt. To query, edit the assigned proof with `exact?` or `apply?` at the
current goal, then call `lean_search` (optionally specifying the assigned
path). It runs the submitted prefix and proof in the node's existing jail with
the node secret, a 30-second execution deadline after acquiring a slot, and a
32 KiB Lean output cap. The client also applies `--lean-timeout` to the whole
request including the slot wait. Diagnostics include suggestions and other errors; an output-limit
or timeout error means no complete result was obtained. The search does not
accept or change a proof: replace the tactic with a usable suggestion and call
`lean_check`, which still performs the normal proof and axiom checks. The proof
must satisfy the normal filter, so placeholders such as `sorry` are rejected.
The run journal records `search_tool` and tool timing; it defaults to false.
Deploy a node built from this revision before enabling the flag. The opt-in
real-node test can be run with `AGENTOS_REAL_NODE_URL` and
`AGENTOS_REAL_NODE_SECRET_FILE` set to the tunneled node URL and local secret
file path; without both it prints a skip reason. It makes a read-only search
request to that node, not a model API request.

## Rented box

The rented host serves only vLLM. Run the AgentOS client at home (Mac or
forge2), and run the Lean node at home on Linux, using its normal TCP listener
and secret. If the node is on forge2 and the client is on the Mac, establish
its usual separate Lean tunnel. On Linux the client requires `--no-sandbox`
and a separately isolated, trusted environment, as described in SECURITY.md.
Establish the vLLM tunnel outside AgentOS using
Vast's SSH proxy, with the proxy's actual host, port and identity options:

```sh
ssh -N -L 127.0.0.1:8000:127.0.0.1:8000 <vast-ssh-proxy-host>
agentos run --tasks /path/to/tasks.jsonl --image /path/to/image.tar.gz \
  --out /path/to/output --lanes 128 --max-inflight 64 \
  --budget-usd 50 --box-usd-per-hour 17.588 --base-url http://127.0.0.1:8000/v1 \
  --model deepseek-flash --lean-url http://127.0.0.1:18471 \
  --node-secret-file /path/to/node-secret
agentos report /path/to/output
```

The box cap starts at run initialization and stops starting model requests,
including retries, once elapsed time multiplied by the hourly rate reaches the
budget. Requests already in flight may complete after the cap, so the final
amount may exceed it. This is run-time accounting, not the cloud provider's
actual rental invoice; boot, other phases and post-run rental time are outside
the run. The status and report include box cost and DeepSeek off-peak equivalent
for returned usage. If a stream omits usage, the equivalent excludes unknown
tokens. Enable vLLM `--enable-prompt-tokens-details` for cached-token pricing;
if the field is absent, all reported prompt tokens are priced as uncached.
`--max-inflight` limits model requests independently of lanes and sizes the
HTTP/1.1 connection pool. For a flag-based `run`, including `--tasks-follow`,
`--max-inflight-file PATH` reads one integer at startup and every 15 seconds.
It clamps the value to the lane count with a minimum of one. A higher cap
admits waiting lanes immediately. A lower cap lets existing requests finish
and pauses admission until the count falls below it. A missing or invalid file
keeps the last good limit. Before the first good read, the cap comes from
`--max-inflight` bounded by the lane count. The journal records applied
changes as `inflight_limit` and changes in read errors as `inflight_file_error`.
The client reuses idle connections. The server or SSH
tunnel can close them, in which case the next request reconnects. `--first-token-timeout` (default 10m) bounds the wait for the first model
token, including prefill; `--stream-idle-timeout` (default 2m) bounds inactivity
once streaming begins. Both accept Go durations and must be positive. The run
context can also cancel requests. Non-DeepSeek endpoints skip the peak gate
and need no key unless an explicit `--key-file` is supplied.

For a plain `run --provider=subq`, pass `--subq-shared-slot-dir DIR` and
`--subq-shared-cap N` to coordinate HTTP attempts across processes. Choose a
dedicated, existing mode-0700 directory on a local filesystem. Each jail must
see the same directory and use the same cap. Runs with the same API credential
and service URL share slots even when their key files differ. Add
`--subq-quota-group NAME` to every run that participates in a common quota
across credentials. Supply the same group name when resuming those runs.

A shared slot is held from HTTP dispatch through response close. Kernel file
locks release automatically when a process exits. Keep the directory and its
entries in place while any participant is running. To change the cap, stop the
participants and configure them all with a new private directory. The local
`--max-inflight` limit still applies. Time in the shared queue counts toward
`--attempt-timeout` and is excluded from the inactivity and first-token timers.

The measured run 2–4 averages of 161–233 KB per request imply 1.288–1.864,
3.864–5.592, and 7.084–10.252 Mbps of upstream payload at 1, 3, and 5.5
turns/s respectively. The corresponding p90 range of 293–436 KB implies
2.344–3.488, 7.032–10.464, and 12.892–19.184 Mbps. These use decimal KB and
exclude protocol overhead, retransmissions, and bursts.

The source checkout's run2 and run3 journals contain 337 successful non-retry
requests with 60,000–74,000 reported prompt tokens: mean 67,152 tokens and
219,948 JSON body bytes per turn. At 1, 3 and 5.5 turns/s this is respectively
1.76, 5.28 and 9.68 Mbps of payload upload, excluding SSH/TCP overhead,
retransmissions and bursts. The measured turns average 42.8 within longer
sessions, not 14; the mean is conditional on context size and is not a measured
14-turn session. At the same average, 14 calls resend about 3.08 MB. Upload
capacity can therefore bind; allow headroom and measure on the actual path.

Reconstructing those histories from their redacted transcripts gave 219,125
bytes before compression and 59,580 bytes with gzip level 6, about 73% smaller;
the reconstruction omits tool-schema bytes (about 824 bytes of mean difference
from the recorded body) and is indicative, not a wire capture. The pinned
vLLM chat route takes a FastAPI request model
(`runs/ref/vllm/entrypoints/openai/chat_completion/api_router.py:43`), and its
registered default middleware does not decompress request bodies
(`runs/ref/vllm/entrypoints/serve/middleware/register.py:19`); no gzip request
support was found in these entrypoints. Do not send `Content-Encoding: gzip`
to this server without adding and testing a decompression layer. Optional custom
middleware may change that; this conclusion is from source inspection, not a
live vLLM test.

The pinned vLLM server uses uvicorn and configures its h11 limits in
`runs/ref/vllm/entrypoints/launchers/launcher.py:177` and `:211`; the chat
request exposes `chat_template_kwargs` in
`runs/ref/vllm/entrypoints/openai/chat_completion/protocol.py:381`, and the
streaming delta uses `reasoning` at
`runs/ref/vllm/entrypoints/generate/base/protocol.py:356`, and final usage attaches cached prompt details at
`runs/ref/vllm/entrypoints/openai/chat_completion/serving.py:887` (constructed
at `:96`).

### Model review and subsequent Lean checks

`run --check-mode review --review-effort low --review-max-tokens 16384 --review-max-turns 8` substitutes a separate model review for each `lean_check`. The reviewer uses the worker model unless `--review-model` selects another model; plan reviewers use their own WebSocket per review. The same tasks and image work in the default `--check-mode lean`. Review mode needs no node secret or Lean connection; `--search-tool` and `--lean-ssh` cannot be used in this mode. Reviewer tools are read-only `grep`, `cat`, and `ls` on the lane's virtual world. The response is explicitly labeled **Model review (not Lean)**; a model verdict is never a Lean acceptance.

A Lean-mode lane calls `finish` after a successful final `lean_check`; its summary is saved in the accepted packet metadata. A checked proof without a final submission does not create a packet. The same summary is carried through review-mode final candidates to their accepted packets.

Each reviewed file is retained under `candidates/TASK/SHA.lean` with a JSON sidecar recording lane, attempt, turn, reviewer verdict, and final-submission occurrences. Final submissions also appear under `unchecked/`, without a Lean acceptance. Use a fresh output directory for each review run and preserve it until checking is complete. Run the checker on the home machine with the node tunnel already established:

```
agentos check-candidates --run RUN_DIR --lean-url http://127.0.0.1:18471 --node-secret-file SECRET_FILE --slots NODE_SLOTS
agentos report RUN_DIR
```

The checker defaults to one concurrent request; set `--slots` no higher than the node's configured slot count. It checks distinct file/declaration pairs in final-submission, likely-ok, then remaining order, saves definitive results for resumption, retries infrastructure failures on the next invocation, and creates ordinary accepted packets only after Lean accepts. Its confusion table counts each distinct file/declaration once, using its highest-priority occurrence when shared. Pending means no definitive Lean verdict. Run it again after an interrupted or failed check.

`report` displays accepted per dollar, accepted per session (a started attempt), and total model tokens per accepted task. It includes reviewer requests and separately reports their tokens and DeepSeek-equivalent cost. In review mode accepted counts remain zero until `check-candidates` writes Lean-accepted packets. Compare reports from runs using the same tasks and budget assumptions; tokens per accept is unavailable until at least one task is accepted.

### Local vLLM fixture and draining

`agentos fakevllm --listen 127.0.0.1:18480` serves a local HTTP/1.1
vLLM-shaped streaming fixture. It requires no API key. Use `--script` for the
same JSON rules as `fakeapi`. `--first-token`, `--jitter`,
`--tokens-per-second`, `--rate-5xx`, `--disconnect-rate`, `--stall-rate`,
`--stall-duration`, `--slow-first-token-rate`, `--slow-first-token-duration`,
and `--refuse-for` configure simulated latency and failures. The fixture is
unauthenticated: bind it only on a trusted loopback interface. Its bounded
synthetic prefix cache is not a simulation of vLLM's eviction algorithm.

For `run`, SIGUSR1 or creating `--drain-file PATH` stops admission of new
attempts while existing attempts continue. A drain is journaled. On macOS
with the process sandbox, place the drain file inside the output directory so
the sandbox can see it. `--stall-timeout` defaults to 10 minutes; a lane
without model-stream bytes or completed tools for that interval is canceled
and recorded as `stall`. The watchdog pauses while a Lean check or model review
is in progress. `--lean-timeout` (default 30m) bounds each check or review,
including node queueing. A timed-out check returns a tool error so the model
can retry; parent cancellation still stops the attempt. `--attempt-timeout`
(default 0, disabled) caps each attempt wall-clock time, cancels its model and
Lean requests, records `attempt_timeout`, and moves the lane on. A transport
that ignores cancellation may continue running in the background, but cannot
hold the lane or run open.

For a plain single-backend, token-priced Lean proof run, including
`--tasks-follow`, use `--budget-drain-grace 30s` to stop intake once settled
spend plus the next request estimate exceeds `--budget-usd`. Requests wait
when outstanding reservations alone would exceed the cap. A budget stop
blocks new attempts and model HTTP tries, including retries. In-flight
calls and Lean checks can finish during the grace period. The journal records
`stop_reason: budget` and the unfinished task IDs. Resume with a budget that
covers the recorded spend and the remaining work. The default of zero keeps
the existing per-attempt budget policy.

For runs that use a Lean node, `--lean-stall` (default 15m, 0 disables)
pauses new attempts when checks are outstanding and the node has returned no
verdict for that long. The journal records `node_stall` and the next decoded
verdict records `node_up`, reopening admission. Outstanding checks stay open
until their usual deadlines and keep any verdicts they receive. A check
affected by the stall that ends without a verdict ends its attempt as
`infra_error`. If every outstanding check ends before the node responds,
the run drains and leaves queued tasks for resume. The unresolved stall is
reported in `status.json`.

These controls do not yet provide crash resume, outage-aware backoff, health
classification, or proof of 256-lane reliability. A drained run cannot yet be
resumed. Do not rely on them for the H200 rental without completing those
features and the required fault-injection soak.

### Offline soak and HTTP reconciliation

`agentos run` prints a reconciliation at exit; `agentos report RUN` and
`agentos report --json RUN` reproduce it. The journal has an `http_attempt_start` and a terminal
`http_attempt` event sharing an ID for each model HTTP try, including reviewer
tries. Terminal outcomes are `ok`, an error class, or `unknown_crash` when a
later resume finds an unmatched start. While a run is active, the report shows
pending HTTP and task attempts separately. Request totals count completed
aggregate `request` and `reviewer_request` events; a crash can interrupt one
before its aggregate is written. Upload bytes count body bytes read by the
HTTP transport, not protocol overhead or confirmed network delivery. An
interrupted upload has unknown bytes.

Run `./soak.sh --selftest` offline for the single-lane, socket-free kill/resume
and verifier checks. On the isolated Linux forge host, run `./soak.sh --quick`
for three minutes or `./soak.sh` for twenty minutes. Both create an artifact
directory, run a loopback fake with injected faults, and print per-minute
measurements and independent PASS/FAIL criteria. The default maximum client RSS
is 2097152 KiB; override it with `SOAK_RSS_BOUND_KIB`. `SOAK_DIR` and
`SOAK_PORT` choose the artifact directory and loopback port. The test uses
`--no-sandbox` and only its generated trusted fixture; see SECURITY.md.
### Generating roadmap problems

`agentos generate --spec FILE` reads roadmap items from JSONL and runs one
model lane per item. The run spec supplies the default image, shell directory,
and project settings. Use `--image` to select a different image. Set
`project.id` to the pinned identifier written into generated task rows.
`project.allowed_homes` lists permitted project-relative directories and
their subdirectories. Use `"."` to allow the entire project.
`project.dependency_roots` optionally lists absolute virtual paths to
dependencies. The project root and each dependency root must contain Lean
source. The generator resolves import names relative to these roots.

Lanes can use the virtual shell, `lean_elab`, and `submit_problem`. The
model request retries connection failures, interrupted streams, timeouts, and
HTTP 502/503/504 with capped exponential backoff for 20 minutes by default.
Set `--model-retry-max` to a positive Go duration to change the per-request
retry window. If it expires, generation stops with the active item marked
`model_unavailable` and pending items canceled. Resume the output directory
to retry unfinished items.
The node's authenticated `/elab` endpoint elaborates statements without an axiom
check. Submission checks the file and rejects unused-variable warnings, duplicate names
and normalized signatures, and proofs closed by `exact?`, `simp`, `aesop`,
`nlinarith`, `rfl`, or `decide`. A single lemma suggested by `exact?` is reported as a restatement when it is
qualified or found in the image index; complex suggestion terms are reported as
`trivial: exact?`. `--lean-timeout` (default 30m) bounds each elaboration
and tactic probe, including node queueing and the axiom check. The node has no
per-request execution timeout option, so this deadline also includes queueing;
a timeout or node failure returns a tool error so the model can retry.
The node's `target_module`, when supplied, is a dotted Lean module name; otherwise
`lean_home` is a project-relative Lean file path. Submissions must be in that
file's parent directory or a subdirectory; sibling files are allowed. Declarations
may use any namespace or be at the root, but `AgentOS` and `Sketch*` path and
namespace components are forbidden. For legacy items `lean_home` is used when supplied. Lean may suppress
unused-variable warnings for a `sorry` body, so this lint check does not prove
that every hypothesis is necessary. Legacy items without `lean_home` derive
the area using `project.roadmap_homes`. Its keys are roadmap path prefixes
and its values are project-relative homes. The longest matching prefix is
replaced with its configured home. If no area can be inferred, the item must
supply `lean_home` for submission. These textual checks are
conservative approximations, not a Lean parser or a semantic equivalence test.

Pass `--dedupe-file ACCEPTED.jsonl` to exclude previously accepted statements. Each nonempty JSONL row must contain an inline Lean `file` and its target `decl`, or a complete declaration including its proof in `statement`; invalid rows fail the run. The task row also contains a SHA-256 `statement_hash`. Duplicate admission is serialized across lanes. Hashing ignores whitespace and normalizes explicit named declaration binders, but is a lexical approximation: it does not normalize binders nested in propositions or infer surrounding Lean context. It can miss equivalent statements and requires review.

Pass the same connection and sandbox options as `run`, replacing `--tasks`
with `--items`. Use a fresh output directory for a new run. To restart, pass
`--resume DIR` with the same sandbox choice. Resume inherits saved options and
verifies the roadmap, image, and model settings. Older generate journals
require the original options. Resume skips completed and skipped items,
preserves accepted rows and statement hashes, and continues unfinished nodes
at the next unprocessed sketch. The new attempt starts a fresh conversation.
You can adjust the budget, concurrency and timeouts when resuming.

`--max-inflight` limits concurrent model requests and defaults to the lane count.
`--stall-timeout` (default 10m) bounds time without model stream bytes or
completed tools, excluding waits for model admission and Lean checks.
`--attempt-timeout` bounds wall time per item, including those waits (default 0,
disabled). Creating `--drain-file PATH` stops new items from starting and lets
active items finish. To resume with the marker still present, pass
`--drain-file=""`. With the macOS sandbox, put the marker inside the output directory.

`problems/<item>/` contains the submitted Lean files. `tasks-gen.jsonl`
records the request model and the provider label (set with `--provider`, or
inferred from the model URL). `transcripts/<item>/1.jsonl.gz` contains redacted
conversation and shell history. `journal.jsonl` records shell commands and
tool results, and `agentos report --json DIR` reports generate mode, the number
of accepted problems, and cost per accepted problem.

The generator detects repeated rejected submissions per item. Consecutive
submissions in the same rejection class produce an escalation on the third
and end the item as `stuck_rejection` on the fifth; an accepted submission or
a different class resets the streak. Other tool calls do not reset it. Set
`--rejection-warn` and `--rejection-stop` to change these thresholds (defaults
3 and 5). The model may call `give_up` when it cannot resolve the rejection.
Every rejected `submit_problem` tool event records its submitted path,
declaration and observed namespace, each truncated to 300 bytes, and a
`stuck_rejection` event records the class, count and last message. Run mode
uses the same flags for repeated identical deterministic file/edit/check
interface errors within an attempt; changing Lean proof diagnostics are not
counted as identical interface errors.

By default the yield guard stops admitting new items after both 20 submits
and $0.50 spent, if the rolling cost per accepted problem exceeds $0.05 or
acceptance is below 15%. Already admitted items continue. The guard reports
its window and leading rejection classes to stderr and a `yield_guard` journal
event, and the command exits nonzero. Use `--yield-guard=false` to disable it;
`--yield-warmup-submits`, `--yield-warmup-usd`, `--yield-window` (default 100
submits), `--max-usd-per-problem`, and `--min-accept-rate` tune it. Window cost
is total model spending since the submit immediately preceding the window,
including spending incurred after the latest submit; overlapping lanes share
that cost. Zero accepted problems is a failed yield, with a null cost per
problem in the journal.

`--canary N` (default 0, disabled) runs only the first N input items and waits
for them all to finish before evaluating the same rolling thresholds, without
the warmup. A failing canary exits nonzero without admitting the rest; a passing
one continues. Its report is written to stderr and a `canary` journal event.
The canary still evaluates when `--yield-guard=false`; skipped input rows count
toward N, and a canary with no accepted problems fails.

`--items` also auto-detects merged roadmap node rows. Each lane processes the
node's `problems` in order, using zero-based `sketch_index` values; it may
submit additional helpers (whose task rows have a null index). A sketch must
be submitted or explicitly skipped with a reason before the lane can finish.
The journal records `skipped_sketch` and reports unfinished sketches as
`unprocessed_sketch` if a lane stops. Nodes with status `done`,
`claimed_other`, or `embargoed` are skipped with a journal reason. Node task
paths are under the parent directory of `target_module` (or `lean_home`), and files are saved under
`problems/<node_id>/<module path>/`. Node task rows include `node_id`,
`source`, `roadmap_ref`, `sketch_index`, model-supplied `difficulty` (`easy`,
`medium`, or `hard`), and zero-based `ladder_position`. The prompt requests a
main theorem and 2–4 substantive supporting lemmas with intended proof
dependencies documented in their docstrings. These dependencies, the number of
helpers, and the difficulty are not verified; generated files remain independent. The image supplies the only allowed imports, so generated
unproved files cannot be imported into later problems. Each accepted file is
still an unproved statement, and whether it faithfully captures its sketch
requires human review. A lane
can reach its turn or budget limit before covering its input; the runtime
cannot guarantee that a problem takes fewer than 100 turns to prove. Inspect
the outputs before using them.

For example, with `SPEC`, `ITEMS`, `IMAGE` and `NODE_SECRET_FILE` set to local files,
and the node reachable at the default loopback URL:

```sh
head -n 20 "$ITEMS" > /tmp/agentos-pilot-items.jsonl
./agentos generate --spec "$SPEC" --items /tmp/agentos-pilot-items.jsonl --image "$IMAGE" \
  --out runs/generate-pilot --lanes 8 --budget-usd 1 --model deepseek-flash \
  --effort low --max-turns 100 --node-secret-file "$NODE_SECRET_FILE"
```

## Offline commit scoreboard

From the repository root, run `./go/scoreboard.sh --report-only` to write
`scoreboard.json`. Use `--output PATH` to choose a destination or `--selftest`
to check strict exit behavior without running Go tests. The default strict
mode exits nonzero for test or matrix failures, search errors, or a search
p95 over 300 ms. Both executions write the measured results, including failures.
The harness uses the local Go toolchain and vendored dependencies. Test doubles
use in-process transports or loopback sockets. An optional `GOCACHE` can reuse
compiled packages. Test files and the test process home live under `TMPDIR`.

Test counts include each named test and subtest once. Search p95 includes all
16 calls in one concurrent batch, including cap and busy errors. The virtual
search fixture contains 10,000 source files and exactly 510 MiB of source text.
The matrix publishes each required test's result. Missing tests and skipped
checks keep their scenario from passing. To add coverage for the remaining
providers, supply `TestScoreboardSailFlex` and `TestScoreboardOpenAIPlanWSFallback`
under the `scoreboard` build tag with offline transport and reconciliation
assertions. The isolated Linux namespace probe runs unprivileged on supported
hosts and is blocked on the host named exactly `forge`.

## Generate proof tasks

The `run` command with legacy flags accepts `kind: "decompose"` and
`kind: "formalize"` alongside ordinary proof tasks. Both use
`--check-mode lean`.

- Add `kind: "decompose"` to a target theorem task. The runner inserts
  `-- BEGIN HELPERS` and `-- END HELPERS` immediately above the target when
  the file has no helper markers. The worker edits that region and the target
  proof. Lean checks the file and audits the dependencies of the target
  and the independent helper statements.
- Pass cited corpus JSONL as `--tasks`. New corpus rows opt in with
  `"formalize": true`. The runner selects `corpus: "proofwiki"` for `np1123-`
  IDs and accepts `stx1123-` rows under the legacy rules.
  It uses `import Mathlib` on base `b608709` and puts the source and citation
  in a docstring. A prepared `kind: "formalize"` task can provide a narrower
  Mathlib import list and the same `theorem name : _ := sorry` skeleton.
  Select a model endpoint that serves the worker and the fidelity model.
  `--fidelity-model` defaults to `gpt-6.2-sol`. The default is available
  through `--provider openai-plan`. The node reports trivial statements and
  records a lemma when Mathlib search closes the goal. Only a novel,
  elaborated statement with a fidelity verdict of `match` is exported.

Each accepted generator writes `OUT/feed/ID.tasks.jsonl` atomically. Point the
proof feed reader at that directory. Helper rows carry their target as
`parent` with incremented `dag_depth`. Formalizations append `.proof` to
the source ID so the proof is a distinct task, with depth zero. Generated
rows have proof stubs and go through the ordinary proof check when admitted.
