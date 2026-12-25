"""Run the offline AgentOS scoreboard and record measured outcomes."""

import argparse
import json
import math
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile

GO_DIR = Path(__file__).resolve().parent
NAMESPACE_TEST = "TestLeanJailNamespaces"
MATRIX = {
    "deepseek_vllm_run_resume": ("TestScoreboardDeepSeekVLLMRunResume",),
    "sail_flex": ("TestFlexLifecycleToolRoundTrip",),
    "openai_plan_ws_fallback": ("TestPlanWebSocketContinuationAndFallback",),
    "review_check_candidates_report": ("TestReviewAndCheckCandidates",),
    "generate_report": ("TestScoreboardGenerateReport",),
    "node_overload_bwrap": ("TestNodeAuthenticationAndBusy", NAMESPACE_TEST),
}
ISOLATION = (
    "TestRedTeamHostCanaries",
    "TestOverlayBounds",
    "TestSearchFileBudget",
    "TestSearchConcurrentPipelines",
    "TestRunRequiresExplicitSandboxOptOut",
    "TestNodeRejectsUnauthenticatedRequests",
    "TestNodeAuthenticationAndBusy",
    "TestLeanJailPolicy",
    "TestLeanJailOutputCap",
    "TestLeanJailDeadlineReported",
    NAMESPACE_TEST,
)


def offline_environment(work):
    home = work / "home"
    home.mkdir()
    return {
        "PATH": os.environ.get("PATH", os.defpath),
        "HOME": str(home),
        "TMPDIR": str(work),
        "GOCACHE": os.environ.get("GOCACHE") or str(work / "build"),
        "GOENV": "off",
        "GOFLAGS": "-mod=vendor -p=2",
        "GOTOOLCHAIN": "local",
        "GOWORK": "off",
        "GOPROXY": "off",
        "GOSUMDB": "off",
        "GOVCS": "*:off",
    }


def run_go(flags, env):
    command = ["go", "test", "-p", "2", "-json", "-v", "-count=1", "-timeout=75s", *flags]
    print("+", " ".join(command), flush=True)
    proc = subprocess.run(command, cwd=GO_DIR, env=env, stdout=subprocess.PIPE, encoding="utf-8", errors="replace")
    tests, output = {}, []
    for line in proc.stdout.splitlines():
        event = json.loads(line)
        if "Output" in event:
            sys.stdout.write(event["Output"])
            output.extend(event["Output"].splitlines())
        if "Test" in event and event["Action"] in {"pass", "fail", "skip"}:
            tests[event["Package"], event["Test"]] = event["Action"]
    sys.stdout.flush()
    return proc.returncode, tests, output


def search_measurement(exit_code, output):
    if exit_code:
        return None
    records = [line.partition("scoreboard search ")[2] for line in output if "scoreboard search " in line]
    if len(records) != 1:
        raise ValueError("expected exactly one full-image benchmark record")
    result = json.loads(records[0])
    if (result["bytes"], result["files"], result["lanes"], result["samples"]) != (510 << 20, 10_000, 16, 16):
        raise ValueError("full-image benchmark fixture does not match its specification")
    counts = result["failures"]
    if (not counts.keys() <= {"cap", "busy", "unexpected"}
            or any(type(n) is not int or n < 1 for n in counts.values())
            or sum(counts.values()) > result["samples"]
            or not math.isfinite(result["p95_ms"]) or result["p95_ms"] < 0):
        raise ValueError("invalid full-image benchmark outcomes")
    return result


def collect(env):
    # The forge host excludes the test that creates live Linux namespaces.
    forge = socket.gethostname() == "forge"
    flags = ["-skip", f"^{NAMESPACE_TEST}$"] if forge else []
    unit_exit, unit_tests, _ = run_go([*flags, "./..."], env)
    search_exit, _, search_output = run_go([
        "-run", "^$", "-bench", "^BenchmarkScoreboardFullImageRG$", "-benchtime=1x", ".",
    ], env)
    search = search_measurement(search_exit, search_output)
    targets = [test for tests in MATRIX.values() for test in tests if test.startswith("TestScoreboard")]
    matrix_exit, matrix_tests, _ = run_go([
        "-tags=scoreboard", "-run", "^(" + "|".join(targets) + ")$", ".",
    ], env)

    tests = unit_tests | matrix_tests

    def status(test):
        if forge and test == NAMESPACE_TEST:
            return "blocked on forge"
        return tests.get(("agentos", test), "missing")

    matrix = {}
    for scenario, required in MATRIX.items():
        checks = {test: status(test) for test in required}
        matrix[scenario] = {"passed": all(value == "pass" for value in checks.values()), "checks": checks}
    isolation = {test: status(test) for test in ISOLATION}
    revision = subprocess.run(["git", "rev-parse", "HEAD"], cwd=GO_DIR, env=env, capture_output=True, text=True)
    return {
        "commit": revision.stdout.strip() if revision.returncode == 0 else None,
        "go_test_passed": list(unit_tests.values()).count("pass"),
        "go_test_failed": list(unit_tests.values()).count("fail"),
        "go_test_skipped": list(unit_tests.values()).count("skip"),
        "go_test_exit_code": unit_exit,
        "full_image_rg_p95_ms": search["p95_ms"] if search else None,
        "full_image_rg_error_rate": sum(search["failures"].values()) / search["samples"] if search else None,
        "full_image_rg": search,
        "full_image_rg_exit_code": search_exit,
        "offline_e2e_matrix_passed": sum(row["passed"] for row in matrix.values()),
        "offline_e2e_matrix_total": len(matrix),
        "offline_e2e_matrix": matrix,
        "offline_e2e_go_test_exit_code": matrix_exit,
        "security_isolation_checks_passing": list(isolation.values()).count("pass"),
        "security_isolation_checks": isolation,
    }


def finish(report, output, report_only):
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=output.parent, delete=False) as stream:
        staged = Path(stream.name)
        try:
            json.dump(report, stream, indent=2, allow_nan=False)
            stream.write("\n")
            stream.close()
            staged.replace(output)
        finally:
            staged.unlink(missing_ok=True)
    print(f"Scoreboard written to {output}")

    failures = []
    if report["go_test_exit_code"] or report["go_test_failed"] or not report["go_test_passed"]:
        failures.append("Go unit tests failed")
    if report["offline_e2e_go_test_exit_code"] or report["offline_e2e_matrix_passed"] != report["offline_e2e_matrix_total"]:
        failures.append("offline E2E matrix failed")
    p95 = report["full_image_rg_p95_ms"]
    if p95 is None:
        failures.append("full-image rg measurement unavailable")
    elif p95 > 300:
        failures.append("full-image rg p95 exceeds 300 ms")
    if report["full_image_rg_error_rate"]:
        failures.append("full-image rg returned errors")
    if "fail" in report["security_isolation_checks"].values():
        failures.append("security isolation checks failed")
    for failure in failures:
        print(f"FAIL: {failure}", file=sys.stderr)
    return int(bool(failures) and not report_only)


def selftest():
    passing = {
        "go_test_exit_code": 0, "go_test_passed": 1, "go_test_failed": 0,
        "offline_e2e_go_test_exit_code": 0, "offline_e2e_matrix_passed": 6, "offline_e2e_matrix_total": 6,
        "full_image_rg_p95_ms": 300, "full_image_rg_error_rate": 0,
        "security_isolation_checks": {},
    }
    cases = (
        ("passing at the threshold", {}, False, 0),
        ("failed unit test", {"go_test_failed": 1}, False, 1),
        ("failed test package", {"go_test_exit_code": 1}, False, 1),
        ("failed E2E scenario", {"offline_e2e_matrix_passed": 5}, False, 1),
        ("p95 above the threshold", {"full_image_rg_p95_ms": 301}, False, 1),
        ("full-image search errors", {"full_image_rg_error_rate": 1}, False, 1),
        ("report-only with failures", {"go_test_failed": 1, "offline_e2e_matrix_passed": 5,
                                       "full_image_rg_p95_ms": 301, "full_image_rg_error_rate": 1}, True, 0),
    )
    with tempfile.TemporaryDirectory(prefix="agentos-scoreboard-selftest-") as work:
        output = Path(work) / "scoreboard.json"
        for label, overrides, report_only, expected in cases:
            output.unlink(missing_ok=True)
            fixture = passing | overrides
            proc = subprocess.run([
                sys.executable, "-B", "-c",
                "import json, sys; from pathlib import Path; from scoreboard import finish; "
                "sys.exit(finish(json.load(sys.stdin), Path(sys.argv[1]), sys.argv[2] == 'True'))",
                str(output), str(report_only),
            ], cwd=GO_DIR, input=json.dumps(fixture), capture_output=True, text=True)
            if proc.returncode != expected or not output.is_file() or json.loads(output.read_text()) != fixture:
                raise ValueError(f"selftest failed for {label}: exit {proc.returncode}\n{proc.stdout}{proc.stderr}")
            print(f"PASS: {label} exited {proc.returncode}")
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--report-only", action="store_true", help="write measured outcomes and exit successfully")
    mode.add_argument("--selftest", action="store_true", help="verify strict and report-only exit behavior")
    parser.add_argument("--output", type=Path, default=Path("scoreboard.json"))
    args = parser.parse_args()
    if os.geteuid() == 0:
        parser.error("run the scoreboard as an unprivileged user")
    if args.selftest:
        return selftest()
    with tempfile.TemporaryDirectory(prefix="agentos-scoreboard-") as work:
        report = collect(offline_environment(Path(work)))
    return finish(report, args.output.resolve(), args.report_only)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError) as error:
        sys.exit(f"scoreboard: {error}")
