# A named computer

This is the earlier Python prototype. It's kept for reference and isn't maintained; the current harness is in `go/`.

Build the parse-only helper once (Go 1.27):
```
(cd lanekit/agentos/parser && go build -p 2 -o parse .)
python3 lanekit/agentos/computer.py lanekit/agentos/WORLD.json 'cat notes/hello.txt | head -n 1'
python3 lanekit/agentos/computer.py lanekit/agentos/WORLD.json 'query counter/value --select count'
```
The command returns stdout, stderr and its actual exit status.
`help` lists commands; unsupported forms return an error and a nonzero status.
Each invocation starts a disposable fork. The Python `Computer` API keeps a
conversation's edits and cwd across calls; `fork()` isolates a new conversation.
A world grants only its JSON keys, objects and named computers. No host path,
interpreter, environment or executable is available through the command tool.
Import a trusted pinned repository with `import_world.py REPO REV OUTPUT.json`.
The importer runs Git; the computer only reads the resulting JSON objects.
The parser executable is configured by the trusted `COMPUTER_PARSER` binding.
`ls -l` (including `ls -la`) lists UTF-8 byte sizes with fixed virtual modes,
owner/group `world`, link count 1 and Jan 1 00:00; no host metadata is read.

## World references

The CLI and `Computer(manifest, parser)` share `world.load_world`. It accepts a
version-1 manifest dictionary or JSON text and returns a validated deep copy.
Invalid grants raise `ValueError` with a `WORLD` field location (CLI exit 2),
before parser setup or command parsing, including grants in unused child
computers. Duplicate JSON keys, non-JSON values, cycles and non-text file values
are rejected. The caller's manifest is never edited; `fork()` also isolates files,
objects, child worlds, policy state and conversation edits.

File, directory, object, computer, method-target and sealed-file references use
canonical relative keys separated by `/`. Absolute keys, NUL, empty components,
and whole `.` or `..` components are invalid. Only directories may use `""` for
the world root. Dotfiles, names containing spaces, and names like `a..b` are valid.
References are compared as literal JSON keys: no expansion, host resolution,
filesystem access or ambient authority follows from a grant. Commands may use
`/` for the virtual root and normalize `.`/`..` within that root as before.
Directory ancestors are inferred; files cannot also be directories or ancestors
of other files. Object and computer namespaces are independent of file paths.
Object payload keys and secret strings are literal data, not references.
Methods must name supplied objects and select `get`, `set` or `update`.

Optional Git data uses full lowercase SHA-1 commit ids. The head must name a
supplied commit whose text file map equals the initial world files. Each commit's
`sha` must equal its map key, and every historical file and changed-path key
obeys the same reference rules. Commit metadata is text; parents and changed
paths are lists. Historical files grant explicit snapshot reads, including files
absent at head. Shallow histories may omit parent commits; those absent ids grant
no snapshot or revision comparison. Ancestry expressions such as `HEAD~1` and
`HEAD^` fail with a bad-revision error if any traversed parent is not supplied.
Optional version-1 fields retain their defaults, including virtual
listings and empty objects, methods and child-computer maps.

## Named child computers

`ssh NAME 'SOURCE'` accepts exactly two arguments and sends a native message.
Names are opaque, exact keys in the current computer's `computers` map; they
never trigger SSH transport, DNS, an executable or a host process. Each value is
a complete version 1 world with its own explicit `files` map, for example:

```json
{"version":1,"files":{"parent.txt":"parent only"},"computers":{
  "child":{"version":1,"files":{"note.txt":"child only"},"computers":{
    "leaf":{"version":1,"files":{"leaf.txt":"leaf only"}}
  }}
}}
```

`ssh child 'cat note.txt'` reads only the child grant. `ssh child 'ssh leaf
"cat leaf.txt"'` follows a further explicit reference; the parent cannot name
`leaf` directly. A missing name returns 255. Parent files, objects, methods,
other computer references, variables, secrets and policy state are never
inherited. As with other commands, expansions in the caller's source happen
in the caller; quote the child source to expand variables in the child.

The entire nested manifest is validated before parser setup or any command;
invalid grants, cycles and more than 32 child levels are rejected. Bindings
are snapshots taken when the parent `Computer` is constructed. Every message
creates a disposable child from that snapshot: edits, cwd, variables, objects,
policy state and receipts last within that message and are discarded on return,
even when the parent API conversation continues. Reusing a name does not start
a persistent session. Child source uses the same parse-only helper boundary.

Text reads use UTF-8 only. `head`/`tail -c N` select UTF-8 **bytes**; a
selection that cuts a codepoint returns empty stdout, a named refusal and
status 2 because binary output is unsupported. No replacement characters or
extra bytes are emitted. Decimal counts support zero, negative counts (head
excludes the final N units; tail selects the final N), and `tail -c +N` or
`tail -n +N` starts at the one-based byte or line N (`+0` also starts at the
beginning). `head -c +N` and `head -n +N` select the first N units. `-n`
counts LF-delimited lines, including a final
unterminated line; `wc -l` counts only LF characters. CRLF bytes are preserved,
and CR or Unicode separators alone do not terminate a line. Combining `-n`
and `-c`, or using count suffixes, is unsupported.

## Standalone checkout

With Python 3 and the Go toolchain available, run `python3 -m unittest
test_computer test_score` and `python3 computer.py WORLD.json 'ls -la'`
directly from this directory. The executable `parser/parse` builds the pinned
Go parser on first use. Generated parser files stay in this checkout.
The scorer regression fixtures use the bundled, unchanged conformance helpers;
COMPUTER_PARSER and TMPDIR remain optional overrides.

Run `python3 make_world.py` to regenerate `WORLD.json`. The builder creates a
temporary repository containing `notes/hello.txt`, commits it with fixed author,
committer and dates, and imports its pinned head. The desk name, directories,
counter object and methods are preserved. `python3 computer.py WORLD.json 'git
log -1'` returns the imported Git log verbatim; `ls -la` lists the same names as
the rebuilt checkout, ignoring `.git`, with the virtual metadata described above.

## Nine recorded DeepSeek sessions

[`sessions/nine-sessions.tsv`](sessions/nine-sessions.tsv) and
[`sessions/summary.json`](sessions/summary.json) report **9/9 functional, 8/9
strict**. The original answers and patches were re-checked against the real-bash
answer key and live SQLite WAL without a model rerun.

The only strict miss is `computer/3/3`, attributed to the model. Its recorded
SQLite call was `PRAGMA busy_timeout=10000; VACUUM INTO '/tmp/tmp.hhwX35wj78/read.db';`.
The snapshot preserved committed WAL rows, but the model did not issue the
explicit `wal_checkpoint` required by the strict answer key. The table's
attribution column names that miss and quotes the call.

Frozen replay is out of scope: 348/426 sessions lack commits, and 46 further
commits are unresolved. These recorded scores do not claim strict nine-of-nine.

## Everyday repository reads

For an offline PM public-read binding, caller-supplied dry run, capture contract
and daily report, follow [PM_READ_HANDOFF.md](PM_READ_HANDOFF.md). Its synthetic
two-date fixture reports missing capture intervals and makes no real-day claim.

`python3 read_path_check.py /path/to/public.git FULL_COMMIT --scratch /path/to/scratch`
compares the twenty reviewed forms in `conformance/read_path.json` with real Bash.
It clones locally at depth five, imports the pinned tree, and compares stdout,
stderr and exit status without normalization. The temporary world is discarded.
The runner is trusted test code; Bash never runs inside the computer.
The parser is built before measurement, using cached Go dependencies with network
resolution disabled. A nonzero runner exit means an unaccounted miss.

Imported repositories use `listing_mode: content-only`: long listings return a
named refusal because host metadata and `.git` are absent. The shipped desk uses
`listing_mode: virtual` and retains its documented synthetic `ls -la` output.
The corpus records the refusal reason and requires the exact named diagnostic.
Its standalone listing retains nonzero status and empty stdout. Other forms
must match exactly.
`git diff --stat PARENT CHILD` supports imported single-parent edges using their
stored stat, and refuses other revision comparisons. Recursive grep searches
only granted text files, preserving the directory operand prefix; host-only
files and filesystem traversal order are outside that grant.

## Git output policy boundary

Imported history is data, not permission to read it. Commands can request old
blobs, patches containing removed lines, commit messages, names and statistics.
The threat considered here is a caller using those views to bypass the same
reference policy that rejects a working-tree `cat`.

Git results pass a read check on the complete output at `git/SUBCOMMAND` before
publication. Blob reads also check their repository-root path using the actual
historical value. Commit views check changed paths and their parent values,
including deletions; working-tree diffs check both original and current values.
Merge imports record the union of paths changed against every parent with
rename detection disabled and NUL-delimited path parsing. Commit reads also
derive that union from the stored snapshots, protecting older imports with
incomplete changed-path lists, and check values from every parent. This covers
resolved combined patches and removed parent content under path policy.
The checks also precede `--cached` output selection, including name-only and
whitespace diagnostics that inspect working-tree changes in this interpreter.
These checks retain the policy world's path labels and repository identities
without replacing its files. Git grep uses the existing working-tree read path.
`git log -p` and `--patch` emit checked stored patches. Log selection by `--grep`
or `-S` checks the inspected metadata/patches before filtering, so a zero-row
answer cannot skip their policy. Names, formatted metadata and stats receive
the final content check as well.

This is deliberately conservative: a commit view can be refused when a changed
path is protected even if its selected format would omit that path's content.
Public blobs remain individually readable alongside protected blobs. Policy
configuration and the imported world are trusted inputs; these small synthetic
interpreter regressions are not a general security proof, a host isolation
audit or a claim about timing and other side channels. They do not change the
legacy policy evaluator or replay historical sessions.

## Offline request reports

`python3 score.py --requests requests.json --output report.json` only reads
recordings; it never executes commands. The manifest has `request_ids` (the
committed denominator) and `requests`. Every request has a unique stable `id`,
`actual` and `expected` results with `stdout`, `stderr` and integer `exit_code`.
Use `request_id(session, index)` for a stable occurrence ID, or retain reviewed
case IDs. Missing results or an explicit `unavailable` input reason retain their
row. Duplicate IDs, missing/extra requests and preclassified `status` overrides
are rejected. The caller must preserve the manifest's request ID commitment.

Counts are disjoint: `match`, `refusal`, `policy-denied`, `unavailable`, `mismatch`.
Only exact stream/status equality with no refusal or denial counts as a match.
Use `Computer.run(command).recording()` or
`python3 computer.py --record recording.json WORLD.json COMMAND` to capture
`actual` plus trusted `decisions` events (`status` and exact `diagnostic`). Keep
both fields in each request: `Result.json()` alone contains only shell output
and cannot establish whether a hidden child refused. Events survive command
substitution, pipelines and stream redirection, even when the final result
matches Bash. Policy denial takes precedence if both decisions occur.
An explicit decision list is authoritative; printed text cannot invent events.
Older recordings without `decisions` use diagnostics at the start of stderr
lines as a compatibility fallback and cannot recover discarded child evidence.
Ordinary nonzero results can still match. Optional `refusal` contains the exact
required named diagnostic line; other output may accompany it, but a different
diagnostic cannot satisfy that contract.
`first_difference` compares stdout, stderr, then exit_code without normalization;
`refusal_difference` separately records a broken refusal contract. Attribution
is `input` for unavailable evidence and otherwise defaults to `unknown` on
nonmatches. Trusted evidence may supply `attribution` with `responsible`
(`computer`, `model`, `input`, `unknown`) and a `reason`; comparison alone cannot
identify a model mistake. Diagnostics and attribution annotations must come
from trusted recordings, not untrusted model-authored labels.

The read-path runner uses this classifier and accepts `--output report.json` for
its exact per-request evidence. Frozen-replay partitions and recorded nine-session
scores remain separate; this report never fills unavailable rows with successes.

## Native rg definition

`commands/rg.v1.json` is the closed version 1 command definition. Its typed
options are validated by `command_definition.py` before the adapter passes an
immutable `SearchArguments` to native search over granted world keys. Unknown
flags fail with a named diagnostic; there is no executable or passthrough mode.
In particular, `--pre`, `--pre-glob` and `--search-zip` remain refused.

Patterns and globs are strings, paths are an ordered tuple, switches are booleans,
and `-m`/`--max-count` accepts a nonnegative integer (zero selects no matches).
The first positional is the pattern unless `-e` or `--files` is present. `--`
ends option parsing, including for patterns and paths beginning with a dash.
Short switches may be bundled; a valued switch consumes its attached remainder
or the next word. Duplicate valued options use the last value, including across
aliases. Repeated `-e` and glob options retain this single-value subset rather
than ripgrep's multiple-pattern/glob semantics.

This preserves the existing native dialect; it does not implement every option
of the installed ripgrep CLI. In particular `-E`, `-r` and `-R` retain their
historical compatibility behavior (regex/recursive search already defaults on),
`-h` suppresses filenames, and `--include` filters basenames. `--no-heading` is a
compatibility switch because native output already has no headings. Regexes use
Python's engine and globs use the existing world-key matcher. No commands are
added to `help`. Run `python3 -m unittest test_computer.TypedRg` for small argument
and execution-boundary fixtures.

## Ordered offline read replay

Build the trusted parser first with `GOPROXY=off GOSUMDB=off parser/parse --build`,
then run `python3 replay_reads.py records.json public-worlds.json > result.json`.
Replay uses the prebuilt `parser/parse.bin`; it never builds, imports repositories,
calls a model, or executes recorded text on the host. The Python `replay` API also
accepts an explicit trusted parser executable.

`records.json` has `{"version":1,"records":[...]}`. Each record has exactly
`session`, `sequence`, `time`, `world_revision`, and `command`. Sessions are opaque
identifiers (letters, digits, `_`, `-`, at most 80 characters). Sequence numbers
start at 1 and are contiguous per session, including refusals and unavailable
requests. Times use UTC `YYYY-MM-DDTHH:MM:SSZ` and never decrease in input order;
ties retain input order. Revisions are full lowercase 40-character commit hashes.
Invalid streams fail before replay; records are never sorted or deduplicated.

The trusted public allowlist is separate from recorded input:

```json
{
  "version": 1,
  "public_repositories": ["https://example.org/public"],
  "worlds": {
    "1111111111111111111111111111111111111111": {
      "public_repository": "https://example.org/public",
      "file": "world.json",
      "sha256": "<SHA-256 of exact world.json bytes>"
    }
  }
}
```

The operator vouches that listed repositories and whole imported worlds are
public. Replay does no online visibility lookup. World files must stay below
the allowlist directory, match their exact byte hash and imported revision, and
use content-only listing mode. Objects, methods, nested computers and marked
secrets are rejected. Entries for repositories outside `public_repositories`
are never opened. Commands cannot grant worlds or select host paths.

Each session keeps its own cwd, variables and status. A revision change uses
the new public snapshot while retaining session state; a missing cwd or revision
is `unavailable` and leaves the prior state intact. A supported nonzero read is
`failed` and retains its session state. Unsupported forms and writes are
`refused` and discard the entire request's state changes. Successful reads are
`replayed`. The imported `ls -la` refusal retains its exact named diagnostic.
Other failure diagnostics omit rejected text and paths. The result contains one
classification per request, deterministic totals, command hashes, and an input
manifest hashing exact record, allowlist, world and parser bytes. Host file names
and world bodies are absent; successful reads can return granted public content.

The twenty forms in `conformance/read_path.json` and the small two-session
`LIFECYCLE_FIXTURE` in `test_computer.py` provide **synthetic qualification**.
They are not a real day of PM usage or a historical session replay. The original
nine-session results and model attribution above remain separate.
