# Generate friction findings, November 15

Counts below are tool-result or journal-event counts from the November 14 gen2, gen3, and gen4 journals, respectively. The runs used 8 lanes and a 100-turn limit per node; gen2 and gen3 started 24 nodes, gen4 started 23. All had a $1.50 budget.

| Measurement | gen2 | gen3 | gen4 |
| --- | ---: | ---: | ---: |
| Results mentioning `/dev/null` | 191 | 190 | 163 |
| Results mentioning `scan limit exceeded` | 116 | 122 | 115 |
| `target proof must be exactly sorry` rejections | 17 | 18 | 18 |
| `docstring must cite item id and roadmap reference` rejections | 12 | 17 | 8 |
| `sketches must be submitted in order` rejections | 6 | 6 | 20 |
| Sketches accepted / skipped / unprocessed | 87 / 2 / 64 | 79 / 0 / 77 | 84 / 6 / 62 |
| Total input sketches | 153 | 156 | 152 |

1. The shell's open handler only consulted its virtual filesystem, which had no `/dev/null`. A virtual null device now discards writes and returns EOF, including for redirections and direct virtual file operations, without opening a host device or consuming overlay space.
2. `find` uses the shared 4,096-entry scan cap in `search.go`, and already emits matching entries as it scans. Its diagnostic now identifies the output as incomplete and tells the model to list the search root, choose a subdirectory, or use `-maxdepth`. `-maxdepth 0` now correctly avoids traversing the root. The journals log `args_bytes`, not command arguments, and the run directories have no transcripts, so the actual failed `find` commands cannot be recovered from these records; their results alone show the limit was hit. This prevents attributing those failures to specific roots or predicates.
3. The proof check compares the entire text after `:=` with `sorry` after trimming whitespace; `by sorry`, trailing comments, and `end` therefore fail. Docstrings must contain the exact item ID and either an entire node roadmap reference, when present, or the legacy `file:line` reference. The node index advances only after a sketch is accepted or skipped; helper submissions omit the index and do not advance it. Rejections now give the required form and relevant values, and the prompt explains these distinctions. The validation checks are unchanged.
4. Every unprocessed-sketch event reports `turn_limit`: 64/153 (41.8%), 77/156 (49.4%), and 62/152 (40.8%). There were 15, 17, and 10 nodes ending at the 100-turn limit, respectively. One gen3 node ended `stuck` after all its sketches had been processed, and no unprocessed sketch was attributed to budget or cancellation. The ordering rejections may consume turns but the journal lacks tool arguments and model reasoning, so it cannot establish how much they contributed or whether individual sketches were abandoned. The lane records every remaining index at exit; the evidence does not establish a bug in that accounting, so its behavior is unchanged.

## gen5a: path, namespace, and missing files

In the gen5a journal, 750 `submit_problem` calls produced 324 `path outside roadmap lean_home`, 185 `file not found`, and 74 `namespace outside roadmap lean_home` rejections. `N-EJA-annihilator` had 22 path rejections and 3 missing-file rejections. The status snapshot reports 37 accepted problems; the journal contains 38 accepted tool results and ends amid cancellation, so these are different snapshots. The 185 missing-file count is submissions alone; `lean_elab` had another 184 missing-file results. Tool arguments were not journaled, so the exact rejected paths cannot be recovered from these results.

The b947a17 area rules normalize every dot in `lean_home` or `target_module` to a slash, including the `.lean` suffix, and require the submitted absolute path to be below `/work/tauceti/<normalized home>/` and the effective declaration name below the corresponding dotted namespace. Thus `TauCeti/Algebra/Jordan/Annihilator.lean` means directory `/work/tauceti/TauCeti/Algebra/Jordan/Annihilator/lean/` and namespace `TauCeti.Algebra.Jordan.Annihilator.lean` under the existing rules. The prompt supplied the raw item but neither this normalization nor the resolved path and namespace; the rejections gave only a category. Relative tool paths resolve from the virtual shell's current directory, initially `/work/tauceti`. `file not found` means the requested file could not be read from that lane's virtual filesystem, before area validation or elaboration; it does not mean a roadmap reference was missing.

The lane already creates the normalized home and the virtual shell supports `mkdir -p` for additional subdirectories, but this was not communicated, and preflight used the raw home instead of the directory the lane actually creates. The prompt and rejection messages now expose the existing rules, received values, relative-path resolution, and missing reference availability; preflight uses the same home as the lane. A regression exercises a new nested file, missing files, the original-looking path and a wrong namespace, followed by a valid submission with mocked elaboration. The area checks themselves are unchanged.


## Automatic waste detection follow-up

Generate now escalates repeated submission rejection classes on the third
consecutive rejection and stops an item on the fifth, with configurable
thresholds and a `stuck_rejection` journal event. Rejected tool events include
the submitted path, declaration and observed namespace. A rolling yield guard
stops new admissions after the configurable warmup when the cost per accepted
problem or acceptance rate crosses its limit; admitted tasks finish. A canary
places a completion barrier after the first N input items and tests the same
thresholds before continuing. Both decisions report their measurements and
rejection classes. Run mode applies the streak breaker to repeated deterministic
tool interface errors within an attempt. These controls address the gen5a waste
without changing the existing submission acceptance checks.

## Area rule corrected

The roadmap's `lean_home` names a Lean file, while `target_module` names a dotted module whose slash form plus `.lean` is the file. The allowed directory is that file's parent; sibling files and subdirectories are allowed. The full declaration no longer needs a namespace matching that directory, so Tau Ceti namespaces and root-level declarations work. AgentOS and Sketch* path and namespace restrictions remain. The prompt and area rejections now show the expected file and permitted alternatives. Regression coverage includes the original annihilator path and a gen4 FormallyReal item.
