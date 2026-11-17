# Next-but-one run: paired lemma-search experiment

Keep the immediate continuation experiment in `runs/run3/NEXT.md` unchanged,
with `--search-tool` absent. After it finishes, run this experiment with the same
new binary and node in both arms. `tasks-ab.jsonl` contains these original task
rows in this order:

1. `tc-skel-tc-vna-two-projections-generated-corner_commutative`
2. `tc-skel-tc-vna-two-projections-generated-corner_generated_by_compression`
3. `tc-skel-tc-vna-gleason-regularity-continuousOn_sphere`
4. `tc-skel-tc-vna-two-projections-halmos-exists_linearIsometryEquiv_withLp_of_generalPosition`

The first two are the two missing packets of `TwoProjectionsGenerated.lean`;
each of the other two is the sole missing packet of its own file in the
supplied inventory. The run2/run3 lanes reported missing theory or hit a limit
on these rows. These are hard tasks, and the reports do not establish that the
needed theory exists. Use the same frozen inventory, task file, image, model,
node and initial conditions for both arms; neither arm should consume the
other's packets. If the immediate run or an intervening run supplies a packet
for one of these rows, record that fact and keep both arms' inputs identical;
score incremental file completion against the inventory frozen before this
experiment.

Run control first and treatment second, in fresh output directories, with the
same flags below. The only difference is the appended treatment flag; both
retain the output-limit continuation. Budget is a ceiling per arm, not a claim
that all rows will finish. Stop and report if either arm hits its budget or a
node error; do not silently replace rows or alter the cap.

```sh
"$AGENTOS_CLIENT_BIN" run --tasks runs/lemma-search/tasks-ab.jsonl --image "$AGENTOS_IMAGE" --out "$AGENTOS_CONTROL_OUT" --lanes 3 --attempts 1 --max-turns 100 --max-tokens 16384 --effort high --model deepseek-flash --budget-usd 1.00 --lean-url http://127.0.0.1:18471 --lean-ssh "$AGENTOS_LEAN_SSH_HOST" --node-secret-file "$AGENTOS_CLIENT_NODE_SECRET_FILE" --key-file "$AGENTOS_KEY_FILE" --no-sandbox
"$AGENTOS_CLIENT_BIN" run --tasks runs/lemma-search/tasks-ab.jsonl --image "$AGENTOS_IMAGE" --out "$AGENTOS_SEARCH_OUT" --lanes 3 --attempts 1 --max-turns 100 --max-tokens 16384 --effort high --model deepseek-flash --budget-usd 1.00 --lean-url http://127.0.0.1:18471 --lean-ssh "$AGENTOS_LEAN_SSH_HOST" --node-secret-file "$AGENTOS_CLIENT_NODE_SECRET_FILE" --key-file "$AGENTOS_KEY_FILE" --no-sandbox --search-tool
```

Use the outer sandbox and node setup described in `runs/run3/NEXT.md`, with a
node built from this revision. First run the opt-in `TestRealNodeSearch` against
the tunneled forge2 node. Record node capacity, order, actual spend and all
terminal outcomes. For each arm independently assemble its accepted packets
with the frozen prior packets and check each whole file and its axiom closure.
Primary result: incremental complete files per actual dollar. Secondary:
accepted rows, spend, turns, search calls, successful suggestions subsequently
used in accepted proofs, timeouts, output caps, and `sorryAx` or unavailable-import
failures. A useful result is more independently checked complete files per
dollar, supported by actual search use; a successful tool call alone is not a
completed file. Four paired rows and one fixed arm order cannot establish a
reliable causal rate: model variance, cache/order effects, incomplete arms and
hard absent theory can dominate. Repeat with reversed order and independent
outputs before drawing a strong conclusion.
