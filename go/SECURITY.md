# Security status

**This prototype is not safe for untrusted model input.** On macOS, `run`
now attempts to re-execute under a deny-by-default `sandbox-exec` profile. It
fails closed if sandbox setup fails. An earlier profile was rejected on macOS
because its network filters contained literal IP addresses. The corrected
profile still requires enforcement testing outside the development session's
outer sandbox, which prohibits nesting; it is not a verified security boundary. On Linux and other
platforms the default still refuses to run. `--no-sandbox` explicitly bypasses
process isolation and is suitable only for trusted input in a separately
isolated environment. The separate `shell` command is not sandboxed.

## macOS run profile

The parent resolves the model host to IPv4 addresses, reads the system CA
bundle (`/etc/ssl/cert.pem`), creates the output directory and a private
mode-0700 temporary directory, then invokes `/usr/bin/sandbox-exec`. The child
receives a minimal environment and CA bundle/network configuration through an
inherited pipe. Setup occurs before sandbox entry. The profile permits:

- File reads of the canonical executable, image, tasks, model key, node secret,
  macOS runtime under `/System/Library` and `/usr/lib`, and `/dev/null`,
  `/dev/random`, and `/dev/urandom`; metadata reads on their ancestor
  directories and ancestors of the writable directories, plus the `/var`,
  `/tmp`, and `/etc` symlinks.
- Reads and writes within the canonical output directory and private temporary
  directory. The output directory must not contain an input, executable, or
  protected runtime path. An operator should choose a dedicated output
  directory; everything already inside it is writable by the child.
- Outbound connections to **any host** at the model URL's port and to
  localhost at the Lean node URL's port. SBPL network filters accept only `*`
  or `localhost` as the host, so the kernel cannot enforce the resolved model
  IP addresses. A compromised child could connect to any address on the model
  port, including when the model URL uses HTTPS; the kernel does not enforce
  TLS or a hostname. The Lean URL must be HTTP and use `127.0.0.1`. The model
  client pins connections to the IPv4 addresses resolved before sandbox entry,
  disables proxies and redirects, and verifies TLS against the model hostname
  using the system CA bundle. These are client-level restrictions, not a
  kernel boundary against arbitrary code in the child. HTTP model URLs are
  allowed and do not have TLS protection. DNS changes require a new run;
  IPv6-only hosts are not supported. The node client also disables proxies and
  redirects. If the model and node ports coincide, the wildcard rule permits
  connections to any host on that port.
- Execution of the same executable, and sysctl reads. Other profile operations,
  including execution of SSH and outbound network to other endpoints, are
  denied by default. Standard input, output, and error remain inherited file
  descriptors and can refer to resources opened by the caller before entry.

`--lean-ssh` is refused in sandboxed mode: SSH needs access to its remote host,
configuration, host keys, and authentication material, which this profile does
not grant. Establish the tunnel outside the run and use the loopback Lean URL,
or use the explicit `--no-sandbox` escape only in a separately isolated,
trusted environment. No Linux Landlock implementation is included.

The profile is an additional process boundary, not a memory or CPU limit or a
replacement for the virtual-shell and node controls. Apple `sandbox-exec` is a
deprecated interface. The macOS profile, its system-runtime dependencies,
filesystem and network denials, and a complete confined mock run still require
verification on a Mac where a sandbox can be applied. The bundled tests print
skip reasons when nesting or local sockets are unavailable.
Set `AGENTOS_SANDBOX_DEBUG=1` to add SBPL denial logging. The optional
`AGENTOS_SANDBOX_DEBUG_PROFILE` path writes the exact generated profile before
execution; it contains local paths. See README-go.md for the offline diagnostic
test and log command.

For `openai-plan`, the credential is stored in
`~/.config/agentos/openai-plan.json` (mode 0600); its lock and temporary file
are in the same directory, alongside the stable `openai-host-id`. The model
client and refresh process run inside AgentOS. Access, refresh, and ID tokens
are redacted from errors, journals, transcripts, and model output before tools
can write to a world. The plan profile grants literal read/write access to the
credential, lock, and temporary paths and read access to the host ID. The
sandboxed HTTP client pins `api.openai.com:443` and `auth.openai.com:443` to
addresses resolved by the parent; as above, the kernel profile itself can only
restrict the port, not the hostname. Live sandbox enforcement remains to be
verified on a Mac that allows nesting.

## Threat model and current controls

Model-generated shell commands and Lean proofs are hostile. They must not read
or modify host data, leak credentials, affect another lane, exhaust the host,
or forge an accepted proof. The intended trust boundaries are the virtual
filesystem, the model API, and a separately jailed Linux Lean node.

The shell evaluates its embedded policy on parsed shell calls and their expanded
arguments before dispatch. It also checks each argument vector produced by
`xargs` or `find -exec`. Variable expansion, command substitution, stream
input, and traversal results can supply data operands. Computed command names
cannot select protected effects, and computed arguments cannot become nested
shell code. Shell aliases, traps, and Git configuration overrides are refused.
A named refusal restores the virtual overlay, metadata, and working directory
from before the script. The shell also refuses process substitution, background
jobs, loops, shell functions, and timed commands.
It caps the input command at 1 MiB, the
overlay at 64 MiB and 8192 entries, paths at 4096 bytes, `seq` at 100000 lines,
and stdin grep input at 64 MiB. Recursive expression searches retain the
4096-entry traversal limit. The same limit applies to unfiltered `find`.
Literal filename filters, `find -type f` with a name or path filter, and
case-sensitive, non-inverted literal text searches can cover the loaded image
and overlay. The immutable index uses a
2 KiB trigram signature per file plus path metadata. Four multi-file searches
may run concurrently. Others wait up to one second or until cancellation.
Single-file and stdin-only searches bypass the shared slots. These are partial
limits. The vendored interpreter no longer consults the host user database for
named tilde expansion or system randomness for `SRANDOM` and unseeded `RANDOM`.

The Lean node requires a secret header (with a secret of at least 32 bytes from
`--secret-file`) and caps concurrent HTTP requests at twice its slot count. Its
client takes the corresponding `--node-secret-file`; the secret must be sent
only over a trusted loopback or SSH tunnel. The request body is capped at 16
MiB. Proof filtering rejects declaration keywords at any position, invisible
control characters, invalid UTF-8, and block-comment delimiters, and the axiom
check requires randomly generated markers around server-appended output. Cached
verdicts use a new version. This filter is intentionally conservative, including
rejecting all block comments. Random markers are a defense in depth, not proof
that an adversarial Lean elaborator cannot learn or forge them.

Journal and transcript JSON values are redacted recursively, including typed
messages and arrays. Model-client errors redact the API key. The API key is
still retained by both run state and the model client to support redaction; it
is not yet confined solely to the client. No claim is made about secrets hidden
inside arbitrary encodings or process crash dumps.

## Experimental ChatGPT plan credentials

`agentos login openai` and `agentos logout openai` are trusted interactive
commands and do not enter the run sandbox. Credentials are stored in
`~/.config/agentos/openai-plan.json` (mode 0600); the stable host identifier is
in `~/.config/agentos/openai-host-id` (mode 0600). Refresh uses an adjacent
lock and writes `openai-plan.json.tmp` before renaming. Revocation failures are
reported after the local credential file is removed. The authorization URL for
a returning login contains an ID token hint and is printed for the user; treat
terminal output from login as sensitive.

Plan inference is not yet connected to worlds, journals, or the sandboxed run
client. Before enabling it, the sandbox needs provider-specific literal file
grants and an auth-host network path. This will weaken the guarantee: a
compromised client process can rewrite its plan credential file and reach the
OpenAI authentication host. Existing model-host restrictions are client-level,
not kernel hostname enforcement, as explained above. The implementation must
keep all plan tokens out of worlds, journals, transcripts and logs, including
across refreshes; that property has not yet been verified for a running plan
inference.

## Remaining blockers

- The corrected macOS sandbox profile has not yet been tested outside the outer
  sandbox. Linux and other non-macOS clients still refuse sandboxed runs. The
  standalone shell has no process sandbox.
- The Linux node uses explicit read-only mounts for the system runtime, Lean
  toolchain, project, environment file, and configured extra paths. The check
  directory is its only writable host filesystem bind; it also has a private
  tmpfs, a minimal /dev, and /proc. It clears the inherited
  environment and drops capabilities. Each invocation has a deadline, a 1 MiB
  combined output cap, and a default 32 GiB per-process RLIMIT_AS, configurable
  with `AGENTOS_LEAN_AS_BYTES` in bytes (0 disables it). RLIMIT_AS is a coarse
  runaway guard: Mathlib's mapped .oleans and Lean thread stacks consume virtual
  address space, so a real forge2 import failed at 8 GiB and passed at 16 and
  32 GiB. The node's systemd
  unit must set `TasksMax=512`; its cgroup pids limit bounds the node's own
  processes and threads without counting other work under the same UID. The
  limit applies only when the node runs in that configured unit. The unit's
  `MemoryMax=32G` cgroup limit is the aggregate memory bound across the node,
  including private tmpfs; it applies only in that unit. Per-check memory is not
  separately bounded: the shared cgroup and bounded concurrent slots limit the
  total resource exposure for now, although one check can consume the shared
  budget and affect other checks. Run under an unprivileged account. A real
  jailed proof and axiom pass under the new limit still need verification.
- The interpreter and all native commands have not been comprehensively audited
  or bounded. Variable and expansion growth, nested substitutions, pipelines,
  huge input and allocation behavior, other builtins, and cross-lane contention
  require adversarial verification. The guards do not establish a hard memory
  bound; a lane can still exhaust or hang the process.
- The proof filter does not implement Unicode normalization. It is a textual
  denylist, not a Lean lexer or a proof of declaration integrity. No real Lean
  test verifies the marker protocol, comments, axiom parsing, or exact output.
- API authentication and the work queue do not isolate mutually untrusted local
  users with access to the secret. Permissions and delivery of that secret are
  the operator's responsibility. The request cap has not been load-tested.
- The offline scoreboard measures literal search on a synthetic 510 MiB,
  10,000-file image with 16 concurrent lanes. Production image timings depend
  on content and query selectivity.

## Regression corpus and measurements

`testdata/redteam-*.json` is replayed by `hardening_test.go` against isolated
fixtures. The host canary test attempts to create files in HOME and the system
temporary directory; if the environment denies writing to HOME it logs that
fact and uses a second temporary file, so that fallback does not prove HOME
isolation. Tests do not read a real API key or contact the real API.

Before indexing, Apple M4, darwin/arm64, Go benchmarks with a synthetic 1000-file, ~20 MiB
source tree and `-benchtime=1s` measured: `cat` 20 KiB 20,825 ns/op, 89,976
B/op, 104 allocs/op; literal `rg` 46,016,192 ns/op, 19,241,039 B/op, 11,494
allocs/op; 20 KiB edit 2,380 ns/op, 22,256 B/op, 14 allocs/op; world fork
44.93 ns/op, 144 B/op, 3 allocs/op. These are fixture measurements, not a
production-image benchmark or a security guarantee.

Model review mode is feedback only, not proof verification. The reviewer receives the task and candidate and can read the lane's virtual world through bounded read-only tools; its verdict cannot create an accepted packet. Candidate sidecars and unchecked files contain proof content and task metadata. `check-candidates` must be run against a trusted loopback node or SSH tunnel; it validates candidate hashes and the proof skeleton again before sending checks and only publishes accepted packets after definitive node acceptance.

## Metrics endpoint

The optional `--metrics-addr` listener binds only loopback addresses and exposes
operational counters and run metadata without authentication. Other local users
can read it; do not treat loopback as a boundary against untrusted local users.
The macOS sandbox currently rejects `--metrics-addr` because its policy does not
permit inbound listeners. `--no-sandbox` is appropriate only for trusted input
in a separately isolated environment.
## Generated statements

The authenticated `/elab` endpoint uses the same jailed runner and slot limit
as `/check`, but accepts `sorry` and does not check axioms. Statement filtering
allows imports, declarations and simple docstrings, so it is necessarily broader
than the proof-only filter. It remains a textual filter rather than a Lean parser
or a security proof. Generated problems and duplicate detection require review;
a successful elaboration is not a proof that a statement is useful, nontrivial,
or free of dependencies on axioms. The triviality probe only tries four cheap
tactics. The existing sandbox and jail limitations above also apply to generate.
