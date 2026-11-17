# Next run: ChoiConverse completion experiment

Use the committed `runs/run3/tasks-next.jsonl`, in its existing order:

1. `tc-skel-tc-cstar-choi-converse-completelyPositive_iff_choi_posSemidef`
2. `tc-skel-tc-cstar-choi-converse-nPositive_iff_choi_posSemidef`
3. `tc-skel-tc-cstar-choi-converse-exists_minimal_kraus`

These are the three rows without packets in the eight-row `ChoiConverse.lean` task set; all five other row IDs are present in `runs/allpackets`. This is a concrete chance to finish one whole file, not a prediction that the three proofs are easy. The supplied packet inventory is not revalidated by this change: a real complete-file result requires assembling all eight proofs and checking the resulting file and axiom closure. Two of these three run3 attempts terminated at the output limit; both the first two had candidate proofs rejected for `sorryAx`, so the continuation and revised proof guidance directly target observed failures. Run2's last two turns at 100 were not proof acceptance. The exact original task rows are copied from `runs/tasks.jsonl`; the run-specific input task files were not present in the supplied run directories.

Build the committed revision for both client and Linux node using the repository's offline vendored build settings. The node command, run on the Lean host, is:

```sh
"$AGENTOS_NODE_BIN" node --base "$AGENTOS_LEAN_BASE" --env "$AGENTOS_LEAN_ENV" --listen 127.0.0.1:18471 --slots 3 --work "$AGENTOS_LEAN_WORK" --secret-file "$AGENTOS_NODE_SECRET_FILE"
```

Run the client from the clone's `go` directory, inside the operator's outer sandbox:

```sh
"$AGENTOS_CLIENT_BIN" run --tasks runs/run3/tasks-next.jsonl --image "$AGENTOS_IMAGE" --out "$AGENTOS_OUT" --lanes 3 --attempts 1 --max-turns 100 --max-tokens 16384 --effort high --model deepseek-flash --budget-usd 1.00 --lean-url http://127.0.0.1:18471 --lean-ssh "$AGENTOS_LEAN_SSH_HOST" --node-secret-file "$AGENTOS_CLIENT_NODE_SECRET_FILE" --key-file "$AGENTOS_KEY_FILE" --no-sandbox
```

The two secret-file paths are on their respective hosts and must contain the same shared secret, at least 32 bytes, provisioned privately by the operator. The client sets `X-AgentOS-Secret` itself through the SSH tunnel; neither secret belongs in the command line, task files, logs, or environment. Variables shown here name paths or the SSH host, not secret values. The default peak gate remains on. Select a fresh output directory. `--no-sandbox` bypasses AgentOS's unimplemented process sandbox and is not an isolation guarantee; use the outer sandbox and account for the remaining blockers in `SECURITY.md`, including the node's broad read-only root bind and missing resource limits.

Success means all three newly accepted packets plus the five existing packets assemble into one independently checked, axiom-clean file, measured per actual dollars spent. Intermediate evidence: a `length` completion followed by a successful subsequent tool call, fewer terminated output-limited attempts than run3's two out of these three, and no repeated reliance on prefix `sorryAx`; compare turns, cost, and acceptance with run3. These are a small, unpaired sample and cannot by themselves establish a rate improvement. If the budget is exhausted, report actual spend and incomplete rows; do not call a partial file complete.
