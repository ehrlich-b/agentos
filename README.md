# AgentOS

An experimental agent harness, currently intended for Bryan Ehrlich's own use. It changes often, parts of it are
unfinished, and there's no support. Pull requests and issues may go unanswered.

## What it is

A single Go binary (`go/`) that runs many model-driven agent sessions in one process.

- Each session gets an in-memory, copy-on-write "world": a read-only image of a project plus a virtual shell that
  implements a subset of common Unix commands. Agents never get a host shell.
- Lean 4 checks go to a separate `agentos node` process. On Linux the node runs Lean inside bubblewrap with resource
  limits.
- The model client streams OpenAI-style Chat Completions with tool calls. Providers are DeepSeek (the default) and
  Sail Research (`--provider sail --sail-tier asap|balanced`).
- `--provider openai-plan` uses a ChatGPT plan through OpenAI's documented "ChatGPT plan usage" flow for open-source apps
  (Sign in with ChatGPT), which calls the public Responses API. Sign in with `agentos login openai`. Usage counts against
  your plan's limits like any other app. This path is new and has had little live testing.
- Runs write a journal, status and accepted results to disk, enforce a dollar budget, and have admission control for
  how many model requests are in flight.

Today it is used to prove, and to generate, one-hole Lean problems for the
[Tau Ceti](https://github.com/TauCetiProject/TauCeti) project.

## Status

- No security review. `go/SECURITY.md` lists the known isolation gaps. `run` refuses to start without the macOS
  process sandbox unless you pass `--no-sandbox`.
- Paid model APIs cost real money. Set `--budget-usd`.
- Command-line flags and file formats change without notice.

## Build and test

Requires Go 1.26 or newer. Dependencies are vendored, so builds work offline:

```sh
cd go
GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off go build -o agentos .
GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off go test ./...
```

Some tests skip on hosts that forbid local sockets or nested sandboxes, and the jail tests need Linux. `go test -v` shows
the reasons. `go/README-go.md` documents the subcommands (`image`, `shell`, `node`, `run`, `generate`, `fakeapi`, `peak`,
`report`) and the run options.

## Layout

- `go/`: the harness.
- Everything else at the top level is an earlier Python prototype of the virtual-computer idea. It's kept for reference
  and isn't maintained. See `README-prototype.md`.

## License

MIT. See `LICENSE`.
