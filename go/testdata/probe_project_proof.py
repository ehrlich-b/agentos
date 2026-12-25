import hashlib
import json
import os
import pathlib
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


REPO = pathlib.Path(__file__).resolve().parents[2]
SKELETON = "theorem fixture : True := by\n  sorry\n"
PROOF = SKELETON.replace("sorry", "trivial")
SECRET = "test-only-node-secret-0123456789abcdef"


def tool(index, name, arguments):
    return {"index": index, "id": f"call-{index}", "type": "function",
            "function": {"name": name, "arguments": json.dumps(arguments)}}


class FixtureServer(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send(self, data, content_type):
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/check":
            assert self.headers.get("X-AgentOS-Secret") == SECRET
            assert request["decl"] == "fixture"
            accepted = request["text"] == PROOF
            self.server.lean_results.append(accepted)
            digest = hashlib.sha256((request["text"] + "\0fixture").encode()).hexdigest()
            answer = {"accepted": accepted, "decl": "fixture", "sha": digest,
                      "outcome": "accepted" if accepted else "error"}
            self.send(json.dumps(answer).encode(), "application/json")
            return
        if self.path != "/v1/chat/completions":
            self.send_error(404)
            return
        messages = request["messages"]
        is_review = any("Candidate file:\n" in (m.get("content") or "") for m in messages)
        if is_review and messages[-1]["role"] == "tool":
            readback = messages[-1]["content"]
            self.server.review_readback.append(readback)
            verdict = "likely-ok" if readback == PROOF else "likely-error"
            delta, finish = {"content": "VERDICT: " + verdict}, "stop"
        elif is_review:
            delta = {"tool_calls": [tool(0, "cat", {"path": "Proof.lean"})]}
            finish = "tool_calls"
        else:
            calls = [tool(0, "edit_file", {"path": "Proof.lean", "old_string": "sorry", "new_string": "trivial"}),
                     tool(1, "lean_check", {})]
            if self.server.explicit_finish:
                calls.append(tool(2, "finish", {"status": "proved"}))
            delta, finish = {"tool_calls": calls}, "tool_calls"
        chunks = [{"choices": [{"index": 0, "delta": delta, "finish_reason": None}]},
                  {"choices": [{"index": 0, "delta": {}, "finish_reason": finish}]}]
        data = "".join("data: " + json.dumps(chunk) + "\n\n" for chunk in chunks)
        self.send((data + "data: [DONE]\n\n").encode(), "text/event-stream")


def run_case(binary, parent, server, root, explicit_finish):
    name = f"{root}-{'finish' if explicit_finish else 'turn-limit'}"
    fixture = parent / name
    fixture.mkdir()
    world = fixture / "world"
    world.mkdir()
    (world / "Proof.lean").write_text(SKELETON)
    image = fixture / "image.tar.gz"
    subprocess.run([binary, "image", "--out", image, "--add", f"{root}={world}"], check=True)

    endpoint = f"http://127.0.0.1:{server.server_port}"
    (fixture / "tasks.jsonl").write_text(json.dumps(
        {"id": "fixture", "path": "Proof.lean", "decl": "fixture", "file": SKELETON}) + "\n")
    (fixture / "node-secret").write_text(SECRET)
    spec = {
        "version": 1, "name": name,
        "world": {"image": "image.tar.gz", "access": "overlay", "cwd": f"/work/{root}"},
        "project": {"root": f"/work/{root}"},
        "tasks": {"file": "tasks.jsonl", "profile": "lean_proof", "attempts": 1, "max_turns": 1},
        "backends": [{"name": "mock", "provider": "openai-compat", "base_url": endpoint + "/v1",
                      "model": "mock", "auth": {"type": "none"}, "billing": "flat",
                      "max_sessions": 1, "max_inflight": 1}],
        "verifiers": [
            {"name": "lean", "type": "lean", "url": endpoint, "secret_file": "node-secret",
             "when": "inline", "on_reject": "fail"},
            {"name": "review", "type": "review", "backend": "mock",
             "when": "inline", "on_reject": "fail"}],
        "pool": {"affinity": "attempt"},
    }
    spec_path = fixture / "run.json"
    spec_path.write_text(json.dumps(spec))
    server.lean_results = []
    server.review_readback = []
    server.explicit_finish = explicit_finish
    out = fixture / "out"
    run = subprocess.run([binary, "run", spec_path, "--out", out, "--no-sandbox"],
                         capture_output=True, text=True, timeout=20)
    journal_path = out / "journal.jsonl"
    journal = [json.loads(row) for row in journal_path.read_text().splitlines()] if journal_path.exists() else []
    outcomes = [event["outcome"] for event in journal if event["event"] == "attempt_end"]
    packet_path = out / "packets" / "fixture" / "file.lean"
    packet = packet_path.read_text() if packet_path.exists() else None
    print(f"{name}: CLI exit={run.returncode}, Lean accepted={server.lean_results}, "
          f"reviewer read={server.review_readback!r}, outcome={outcomes}, packet={packet!r}")
    if not outcomes:
        print(run.stdout + run.stderr)
    return (run.returncode, server.lean_results, server.review_readback, outcomes, packet)


def main():
    with tempfile.TemporaryDirectory(prefix="proof-probe-", dir=REPO.parent) as tempdir:
        temp = pathlib.Path(tempdir)
        binary = temp / "agentos"
        env = dict(os.environ, GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off",
                   GOWORK="off", TMPDIR=tempdir, NO_PROXY="127.0.0.1")
        subprocess.run(["go", "build", "-p", "2", "-mod=vendor", "-o", binary, "."],
                       cwd=REPO / "go", env=env, check=True)
        with ThreadingHTTPServer(("127.0.0.1", 0), FixtureServer) as server:
            worker = threading.Thread(target=server.serve_forever, daemon=True)
            worker.start()
            try:
                default = run_case(binary, temp, server, "tauceti", False)
                control = run_case(binary, temp, server, "northstar", True)
                recovered = run_case(binary, temp, server, "northstar", False)
            finally:
                server.shutdown()
                worker.join()
    expected = (0, [True], [PROOF], ["accepted"], PROOF)
    assert default == expected and control == expected, "probe controls failed"
    assert recovered == expected, "nondefault project failed to publish its checked proof after turn limit"


if __name__ == "__main__":
    main()
