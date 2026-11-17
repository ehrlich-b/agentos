# run3 learn step

The primary label records the observed termination or, for explicit stuck reports, the lane’s stated missing supporting theory. It is not a proof that a theorem is false or that a lemma is absent. Counts are per failed attempt and mutually exclusive; limits can coexist with search, Lean errors, or unavailable imports. `length` is a provider output-token limit, not the turn limit.

| Task | Primary cause | Evidence |
|---|---|---|
| `pa-98bd12c2b343` | Missing supporting theory (lane report) | turn 38, stuck: “The goal '0 ≤ traceForm x x' (i.e. '0 ≤ tr(L_{x*x})') is the deep positive-semidefiniteness of the Jordan trace form on a finite-dimens…” |
| `pa-aa1aff79f786` | Missing supporting theory (lane report) | turn 24, stuck: “Could not prove 'orderIso_preservesJordan' in this file's import closure. Situation. The statement is the Koecher–Alfsen–Schultz theore…” |
| `pa-aa8f47de58ef` | Turn limit | turn 100 reached with no accepted packet; turn 97: `error: Unknown identifier 'EuclideanJordan.jpow'`. |
| `pa-da7ca5f7691a` | Turn limit | turn 100 reached with no accepted packet; turn 99: `error: Unknown constant 'LinearMap.charpoly'`. |
| `tc-skel-tc-cstar-choi-converse-completelyPositive_iff_choi_posSemidef` | Output limit | turn 26: `finish_reason: length` (response cut off). |
| `tc-skel-tc-cstar-choi-converse-exists_minimal_kraus` | Turn limit | turn 100 reached with no accepted packet; turn 84: `error: Application type mismatch: The argument`. |
| `tc-skel-tc-cstar-choi-converse-nPositive_iff_choi_posSemidef` | Output limit | turn 95: `finish_reason: length` (response cut off). |
| `tc-skel-tc-cstar-cp-radon-nikodym-compression_order_iff` | Turn limit | turn 100 reached with no accepted packet; last action: `cd /work && grep -rn "theorem smul_apply\\|lemma smul_apply\\|theorem sub_apply\\|lemma sub_apply\\|`. |
| `tc-skel-tc-cstar-cp-radon-nikodym-cp_radonNikodym` | Output limit | turn 15: `finish_reason: length` (response cut off). |
| `tc-skel-tc-cstar-cp-radon-nikodym-identity_domination_scalar` | Turn limit | turn 100 reached with no accepted packet; turn 91: `axiom verification failed`. |
| `tc-skel-tc-jordan-spectral-idempotent_primitive_refinement` | Output limit | turn 19: `finish_reason: length` (response cut off). |
| `tc-skel-tc-jordan-spectral-primitive_spectral_resolution` | Output limit | turn 41: `finish_reason: length` (response cut off). |
| `tc-skel-tc-jordan-spectral-spectral_resolution` | Turn limit | turn 100 reached with no accepted packet; turn 93: `error: Tactic 'contradiction' failed`. |
| `tc-skel-tc-vna-gleason-regularity-continuousOn_sphere` | Missing supporting theory (lane report) | turn 77, stuck: “The target 'continuousOn_sphere' is precisely Gleason's regularity theorem for nonnegative frame functions on the real unit sphere S²: …” |
| `tc-skel-tc-vna-gleason-theorem-exists_unique_positive` | Missing supporting theory (lane report) | turn 64, stuck: “The target is the finite-dimensional Gleason theorem for bounded nonnegative complex frame functions in dimension n ≥ 3. The only avail…” |
| `tc-skel-tc-vna-gleason-theorem-real_continuous_quadratic` | Missing supporting theory (lane report) | turn 94, stuck: “The target is the signed real three-dimensional Gleason frame theorem. A proof requires classifying continuous frame functions on S² as…” |
| `tc-skel-tc-vna-two-projections-generated-corner_commutative` | Output limit | turn 27: `finish_reason: length` (response cut off). |
| `tc-skel-tc-vna-two-projections-generated-corner_generated_by_compression` | Output limit | turn 7: `finish_reason: length` (response cut off). |
| `tc-skel-tc-vna-two-projections-halmos-exists_linearIsometryEquiv_withLp_of_generalPosition` | Missing supporting theory (lane report) | turn 90, stuck: “Could not produce a 'sorry'-free proof. The target is Halmos's normal-form theorem for two projections in general position. Its proof n…” |

Counts: Missing supporting theory (lane report): 6, Output limit: 7, Turn limit: 6; total 19.

## Successful contrast

Run3 has no accepted attempts. See run2/LEARN.md for two successful contrasts.

## Statements to send back

No specific statement was established false or unprovable. Several lanes report missing substantial theory or imports; those are implementation obstacles, not counterexamples. `sorryAx` failures show particular candidate proofs depend on unfinished prefix declarations, not that their statements are false.

## Other observed obstacles

The termination labels do not exclude other causes: searches repeatedly hit scan limits, names found in source sometimes failed as unknown in the fixed import closure, and several candidates elaborated only to fail the axiom audit because they depended on `sorryAx`. Run3 `exists_unique_positive` turn 52 also hit a Lean heartbeat timeout. The reports measure events rather than independent task causes, so these are not added to the mutually exclusive counts above.
