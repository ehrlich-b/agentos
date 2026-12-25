"""Record or check the search fixture with the host's GNU shell and tools."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile


def populate(root, fixture):
    epoch = 1767225600  # 2026-01-01 UTC
    for name in fixture["dirs"]:
        (root / name).mkdir(parents=True, exist_ok=True)
    for name, file in sorted(fixture["files"].items()):
        target = root / name
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(file["data"].encode())
        target.chmod(0o644)
        modified = file.get("seconds", epoch) * 10**9 + file.get("nanos", 0)
        os.utime(target, ns=(modified, modified))
    for directory, _, _ in os.walk(root):
        os.utime(directory, ns=(epoch * 10**9, epoch * 10**9))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="compare with expected.json")
    args = parser.parse_args()
    testdata = Path(__file__).resolve().parent
    fixture = json.loads((testdata / "fixture.json").read_bytes())
    env = {"LC_ALL": "C", "TZ": "UTC", "PATH": os.defpath}
    observed = []
    for case in fixture["cases"]:
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            populate(root, fixture)
            result = subprocess.run(
                ["bash", "--noprofile", "--norc", "-c", case["command"]],
                cwd=root, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            )
        observed.append({"id": case["id"], "status": result.returncode,
                         "stdout": result.stdout.decode(), "stderr": result.stderr.decode()})

    if not args.check:
        print(json.dumps(observed, indent=2))
        return
    expected = json.loads((testdata / "expected.json").read_bytes())
    if len(expected) != len(observed):
        raise SystemExit(f"{len(expected)} expected results for {len(observed)} commands")
    for want, got in zip(expected, observed):
        if want != got:
            raise SystemExit(f"GNU output changed for {got['id']}\nexpected {want!r}\nobserved {got!r}")
    print(f"Matched {len(observed)} recorded GNU stdout, stderr and exit statuses")


if __name__ == "__main__":
    main()
