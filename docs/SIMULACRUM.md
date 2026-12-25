# The simulacrum

A **simulacrum** is an agent runtime that models a reference computer at its command and tool interfaces without running a guest kernel or a hypervisor for the session.

When an agent calls `cat notes.txt`, AgentOS parses the command in Go, reads
from the session's virtual world, and returns the result at the tool interface.
The reference for that command is Bash and the relevant utility on a declared
Linux environment with equivalent inputs. The apparent computer is made of
modeled behavior and state. The ordinary host OS runs the AgentOS process.

## Contract

### A simulacrum must

- **M1. Match the reference system for modeled commands and tool calls.** Given the same starting state and inputs, match observable stdout, stderr, exit status, tool results, and state changes. Set the reference environment and tool versions for conformance tests.
- **M2. Refuse unmodeled operations explicitly.** Return a failure status or a structured tool error that identifies the unsupported command, option, syntax, or call. Mark incomplete results as incomplete when a limit is reached.
- **M3. Record every observable effect so the run can be verified from its run spec and evidence.** Bind the resolved spec and inputs to the run. Keep a record of tool calls and outcomes, state changes, external tool effects, and verifier decisions sufficient to check how each result was produced. Verification can use recorded model responses as inputs.
- **M4. Run many concurrent sessions per core.** Share immutable resources and keep the cost of creating a session proportional to its own state. Measure concurrency per core on a stated workload and report the workload and resource use with the result.

### A simulacrum must not

- **N1. Return silent wrong answers.** Never drop an unsupported flag or pass off guessed, truncated, or incorrect output as success.
- **N2. Execute arbitrary binaries or grant implicit access to the host.** Treat agent commands as input to the interpreter. Route any real execution or external I/O through an explicitly configured tool interface, such as a separate Lean verifier.
- **N3. Let one session's writes affect the shared base or another session.** Keep writable state scoped to the session.
- **N4. Depend on a guest kernel, a hypervisor, or a host syscall interface presented to the agent.** The harness can use ordinary host OS services and run inside an outer sandbox.

The [test map](simulacrum-contract.json) records the scope of existing tests
and the gaps in enforcement for each clause.

## How it compares

The boundary column describes the mechanism each environment uses. Startup and
density depend on the workload, implementation, and host configuration.

| Environment | Isolation boundary | What is real and what is modeled | Startup | Density | How fidelity fails |
| --- | --- | --- | --- | --- | --- |
| **Simulacrum** | Interpreter, session state, and explicitly exposed tool interfaces in a shared process. | The harness and declared tool services are real. The agent-facing commands, filesystem, and results are modeled. | Allocate session state over an already loaded base. | Sessions share a process and base. Changed files, transcripts, and tool activity add cost. | A handler can diverge from reference behavior. Unsupported forms require an explicit refusal. |
| **Virtual machine** | Hypervisor and virtual devices separate guests from the host and one another. | Guest kernel and applications run on virtual hardware, usually with hardware-assisted CPU execution. | Boot or restore a guest. | Guest memory and virtual devices cost resources per VM. | CPU features, device models, or guest configuration can differ from the reference machine. |
| **Container** | Host kernel isolation, typically namespaces, cgroups, and filesystem policy. | Real processes call the shared host kernel through an isolated resource view. | Set up the resource view and start a process. | Containers share a kernel and can share image layers. Running processes consume memory and CPU. | Kernel version, mounts, permissions, or resource limits change what the same program observes. |
| **Unikernel** | Usually the VM or monitor around a specialized image. | A real application links to the OS components it needs as a single bootable image. | Boot the specialized image. | Small images can reduce overhead. Each instance still uses memory and resources for its linked OS and application. | Omitted OS services, drivers, or APIs limit what the image can run. |
| **Emulator** | Depends on how the emulator process is confined on the host. | In full-system emulation, real guest code runs against a model of the CPU and devices. | Initialize the model and boot or restore the guest. | Guest state plus instruction translation and device modeling consume host resources. | Instruction semantics, device behavior, and timing can diverge from the target hardware. |
| **Application sandbox** | OS policies, a mediation layer, or another boundary selected by the runtime. | Real application code runs with constrained access. A sandbox such as gVisor implements Linux syscall behavior in a userspace kernel. | Establish the policy or mediation layer and start the application. | Sharing and per-sandbox overhead depend on the boundary. | Policy can deny calls the application expects, and a mediation layer can omit or change syscall behavior. |

Architecture references for the comparison are available from [QEMU](https://www.qemu.org/docs/master/glossary.html), [Docker](https://docs.docker.com/learn/content/what-is-a-container/), [MirageOS](https://mirage.io/docs/install), and [gVisor](https://gvisor.dev/docs/architecture_guide/intro/).

## AgentOS today

- **Fidelity.** The Go shell covers a subset of shell syntax and Unix utilities. It refuses constructs such as loops and shell functions. Golden tests check stdout, stderr, and status for selected commands. The historical November 22 probe found eight wrong answers with exit status 0 across 94 commands; subsequent fixes include ascending numeric sort. Shell-wide conformance remains open.
- **Verification.** Run artifacts include the resolved spec, input digests, journal, transcripts, and verifier outputs. Canary binding and legacy-flag parity are tested on fixtures. Recording and independently verifying every effect from the spec and run evidence remains open.
- **Density.** The Go harness shares a read-only image across sessions and allocates writable overlays on demand. A [documented run](../go/README-go.md#numbers) held 1,000 sessions active at a barrier using an in-process fake model and `GOMAXPROCS=2`. That fixture measures concurrency for one workload. A repeatable sessions-per-core target under real workloads remains open.
- **Isolation.** The interpreter and overlays provide session-level separation. AgentOS remains a prototype for trusted inputs. The standalone shell runs without a process sandbox, and the Linux runner requires explicit sandbox opt-out. See the [security status](../go/SECURITY.md) for current limits and the separate Lean node's controls.

## Reproduce the benchmark

From the repository root on a non-root Linux host that permits user
namespaces, build the vendored CLI and run the benchmark in the batch slice
with the existing tools and world archive.

```bash
systemd-run --user --scope -q --slice=shr-batch.slice -p CPUWeight=20 nice -n 15 bash -ec '
  mkdir -p ../bin
  (cd go && env GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOWORK=off \
    go build -p 2 -mod=vendor -o ../../bin/agentos .)
  ../bin/agentos bench-simulacrum \
    --world /work/cache/proofburn-1122/image-tauceti-b608709-1121.tar.gz \
    --world-sha256 1f9bd41cba4f3fc0d29023f78fa25cfeb834d04217e822609a98ddd78b0c4611 \
    --out ../evidence
'
```

The command writes `../evidence/BENCH.md` and links to its per-command
conformance rows, environment, and density samples. The tool manifest pins
the binaries under `/usr/bin` by SHA-256, including GNU Bash 5.2.37 and GNU coreutils 9.7.
The reference uses host shared libraries and the declared fixture in a
Bubblewrap namespace with a read-only bind and private tmpfs. Each
conformance row compares stdout and stderr separately and records the original
byte counts and digests of the exposed streams.

The transcript manifest preserves literal commands, compressed-source digests,
and line and tool-call positions. To regenerate and check it from the raw
November 22 runs, use the following command from the repository root.

```bash
set -o pipefail
python3 go/testdata/bench-simulacrum/extract.py /work/cache/proofburn-1122/runs |
  cmp - go/testdata/bench-simulacrum/transcripts.jsonl
```

Density uses the same ordered reads and private scratch write on each
backend, with 64 and 256 sessions held open before the first query. The
reported latency includes tool execution and the round trip to the session.
The fork-plus-query metric starts from the prepared world, while whole-worker
wall and CPU time include AgentOS's image load. RSS is sampled process-tree
RSS, so shared mappings are counted for each process and kernel page cache
is outside the measurement.

Docker and gVisor use a local rootless Docker daemon and an existing local
image ID supplied with `--docker-image sha256:…`. The image needs a Linux
filesystem layout compatible with the pinned host tools. The benchmark uses
the daemon's `runsc` runtime for gVisor when advertised. The report records a
specific reason for each unavailable baseline. Firecracker requires a
provisioned guest kernel, world disk, and non-root guest runner.
