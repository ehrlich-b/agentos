#!/usr/bin/env python3
"""Probe an already running node through a trusted tunnel; makes no mutations."""

import argparse
import json
import os
from pathlib import Path
import sys
import urllib.error
import urllib.request

HEADER = """/-
Copyright (c) 2025 Tau Ceti. All rights reserved.
Released under Apache 2.0 license.
-/
module
public import Mathlib

/-! A small elaboration probe. -/

/-- A theorem used to check the node's elaboration endpoint. -/
"""


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--elab", action="store_true", required=True,
                        help="run the /elab probe")
    parser.add_argument("--url", default=os.environ.get("AGENTOS_REAL_NODE_URL"))
    parser.add_argument("--secret-file", default=os.environ.get("AGENTOS_REAL_NODE_SECRET_FILE"))
    args = parser.parse_args()
    if not args.url or not args.secret_file:
        parser.error("provide --url and --secret-file, or set AGENTOS_REAL_NODE_URL and AGENTOS_REAL_NODE_SECRET_FILE")
    secret = Path(args.secret_file).read_text(encoding="utf-8").strip()
    cases = [
        ("sorry_only", HEADER + "theorem probeElab : True := by\n  sorry\n"),
        ("errors", HEADER + "theorem probeElab : True := by\n  exact (0 : Nat)\n"),
    ]
    failed = False
    for expected, text in cases:
        request = urllib.request.Request(
            args.url.rstrip("/") + "/elab",
            data=json.dumps({"text": text, "decl": "probeElab"}).encode(),
            headers={"Content-Type": "application/json", "X-AgentOS-Secret": secret},
            method="POST",
        )
        try:
            with urllib.request.urlopen(request, timeout=180) as response:
                result = json.load(response)
        except (urllib.error.URLError, ValueError, OSError) as exc:
            print(f"FAIL {expected}: request failed: {exc}")
            failed = True
            continue
        actual = result.get("outcome") if isinstance(result, dict) else None
        if actual != expected:
            print(f"FAIL {expected}: {json.dumps(result, ensure_ascii=False)}")
            failed = True
        else:
            print(f"PASS {expected}")
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
