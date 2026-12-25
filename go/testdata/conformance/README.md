# GNU shell conformance

The battery compares 160 recorded GNU Bash and userland commands against the
AgentOS virtual shell. The corpus includes all 94 commands from
[`shell-gnu/probe.json`](../shell-gnu/probe.json). Each simulated case starts
with a fresh overlay over the same nine files, using the recorder's fixture
timestamp of 2026-01-01 00:00 UTC.

Both exact and whitespace-only matches require identical numeric exit codes.
The GNU recordings store one combined output field, so the test compares it
with simulated stdout followed by stderr. A mismatch counts as a refusal when
`Shell.Run` returns a terminal `shellRefusal` and its diagnostic is visible in
stderr. The diagnostic controls exercise the same text from a typed refusal and
an ordinary failure, and verify that typed refusals roll back virtual filesystem
and working-directory changes. The battery fails on any wrong result missing
from `known-wrong.txt` and on any entry that no longer scores as wrong.

Run from the repository root with the vendored Go dependencies.

```sh
cd go
env GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOWORK=off \
  go test -p 2 -mod=vendor -count=1 -v -run '^TestConformance(RefusalDiagnostics)?$' .
```

Verify the recordings from the repository root on Linux with GNU Bash and
the GNU userland. The recorder creates a temporary fixture for each invocation
and gives the network and install probes an empty `PATH` so Bash records a
failed command lookup.

```sh
python3 go/testdata/conformance/record.py --check
```

## Score

Measured on AgentOS base `a4b85d92cd37e23ab86a04100776cdd58945ce2c`.

```text
CONFORMANCE match 118 whitespace 2 refused 35 wrong 5 of 160
```

| Wrong ID | Command | Difference |
| --- | --- | --- |
| `awk-begin` | `awk 'BEGIN { print 2+3 }'` | Simulated exit 0 with no output, GNU prints `5`. |
| `find-missing` | `find nope -type f` | The missing-path diagnostics use different quotes. |
| `grep-invalid-pattern` | `grep '[' README.md` | The invalid-pattern diagnostics differ at exit 2. |
| `shell-redirection-error` | `cat < missing.txt` | The missing-input diagnostics differ at exit 1. |
| `xargs-compact-limit` | `xargs -n1 < data/nums.txt \| head -2` | The simulated shell also prints an `xargs` broken-pipe diagnostic. |

The ten most frequent refusal forms are grouped by exact diagnostic. Ties are
ordered alphabetically.

| Count | Diagnostic |
| ---: | --- |
| 4 | `policy [shell-construct]: unsupported construct: loops and functions unavailable` |
| 2 | `git: unsupported invocation without a virtual repository` |
| 1 | `awk: unsupported or invalid program: 1:1: expected operand, found '{'` |
| 1 | `awk: unsupported or invalid program: 1:1: illegal character U+0024 '$'` |
| 1 | `awk: unsupported or invalid program: length > 20` |
| 1 | `bash: unsupported "apt-get": command not found` |
| 1 | `bash: unsupported "curl": command not found` |
| 1 | `bash: unsupported "du": command not found` |
| 1 | `bash: unsupported "file": command not found` |
| 1 | `bash: unsupported "jq": command not found` |
