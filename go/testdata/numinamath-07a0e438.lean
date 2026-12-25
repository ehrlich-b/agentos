import Mathlib

open Real Set
open scoped BigOperators

/--
Given a quadratic equation in terms of $x$: $x^{2}+4x+k=0$ has real roots, find the range of values for $k$.

Citation: {"source": "NuminaMath-LEAN (AI-MO), problem 07a0e438-52d0-58ee-9a14-579f19e0a9f9", "url": "https://huggingface.co/datasets/project-numina/NuminaMath-LEAN/tree/51fa67f1f647ae1ecd81eef9f19306aa8a7b3a94", "license": "Apache-2.0"}
-/
theorem nl1130_07a0e438_52d0_58ee_9a14_579f19e0a9f9_3e7fa6d69d (k : ℝ) :
(∃ x : ℝ, x ^ 2 + 4 * x + k = 0) ↔ k ≤ 4 := sorry
