#!/usr/bin/env python3
"""Record the trusted conformance cases with the Linux GNU userland."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile


ROOT = Path(__file__).resolve().parent
SYSTEM_PATH = "/usr/bin:/bin"
VIRTUAL_FIXTURE = b"/work/fx"
FIXTURE_MTIME = 1767225600  # 2026-01-01 00:00 UTC
OFFLINE_COMMANDS = {
    "curl -s https://example.com",
    "sudo ls",
    "apt-get install -y jq",
}


def copy_fixture(destination):
    fixture = ROOT / "fixture"
    destination.mkdir()
    for source in sorted(fixture.rglob("*")):
        target = destination / source.relative_to(fixture)
        if source.is_dir():
            target.mkdir()
        else:
            shutil.copyfile(source, target)
            target.chmod(0o644)
            os.utime(target, (FIXTURE_MTIME, FIXTURE_MTIME))


def record(cases):
    env = {
        "PATH": SYSTEM_PATH,
        "HOME": "/home/agent",
        "LC_ALL": "C.UTF-8",
        "TZ": "UTC",
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_CONFIG_GLOBAL": os.devnull,
    }
    tools = {
        "bash": "GNU bash, version 5.",
        "ls": "GNU coreutils",
        "grep": "GNU grep",
        "sed": "GNU sed",
        "find": "GNU findutils",
        "diff": "GNU diffutils",
    }
    for name, expected in tools.items():
        version = subprocess.check_output([name, "--version"], env=env, text=True).splitlines()[0]
        if expected not in version:
            raise SystemExit(f"{name}: expected {expected}, found {version}")
        print(version)
    for name in ("awk", "file", "git", "jq", "python3", "rev"):
        if not shutil.which(name, path=SYSTEM_PATH):
            raise SystemExit(f"missing reference tool: {name}")

    result = {}
    with tempfile.TemporaryDirectory(prefix="agentos-conformance-") as directory:
        root = Path(directory)
        empty_path = root / "empty-path"
        empty_path.mkdir()
        for case in cases:
            command = case["command"]
            with tempfile.TemporaryDirectory(dir=root) as run:
                fixture = Path(run) / "fx"
                copy_fixture(fixture)
                case_env = dict(env, GIT_CEILING_DIRECTORIES=run)
                if command in OFFLINE_COMMANDS:
                    case_env["PATH"] = str(empty_path)
                    print(f"{case['id']}: recording Bash command lookup with an empty PATH")
                proc = subprocess.run(
                    ["/bin/bash", "--noprofile", "--norc", "-c", command],
                    cwd=fixture,
                    env=case_env,
                    umask=0o022,
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT,
                    timeout=10,
                )
                output = proc.stdout.replace(os.fsencode(fixture), VIRTUAL_FIXTURE)
                if case["id"] == "xargs-compact-limit":
                    # head can close the pipe before or after the last echo.
                    output = output.replace(b"xargs: echo: terminated by signal 13\n", b"")
                status = proc.returncode if proc.returncode >= 0 else 128 - proc.returncode
                result[case["id"]] = {"status": status, "output": output.decode("utf-8")}
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="compare a fresh recording with gnu.json")
    args = parser.parse_args()
    cases = json.loads((ROOT / "cases.json").read_text(encoding="utf-8"))
    recorded = record(cases)
    golden = ROOT / "gnu.json"
    if args.check:
        checked_in = json.loads(golden.read_text(encoding="utf-8"))
        changed = sorted(
            key for key in recorded.keys() | checked_in.keys()
            if recorded.get(key) != checked_in.get(key)
        )
        if changed:
            raise SystemExit("GNU recording differs for: " + ", ".join(changed))
        print(f"Verified {len(recorded)} GNU recordings")
    else:
        golden.write_text(json.dumps(recorded, indent=2) + "\n", encoding="utf-8")
        print(f"Recorded {len(recorded)} GNU cases in {golden.name}")


if __name__ == "__main__":
    main()
