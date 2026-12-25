"""Extract unique read-only Bash tool calls from the November 22 transcripts."""

import gzip
import hashlib
import json
from pathlib import Path
import re
import sys


def eligible(command):
    """Keep literal file reads and an optional change to the project directory."""
    if not isinstance(command, str) or len(command) > 500:
        return False
    query = command.removeprefix("cd /work/tauceti && ")
    if len(query.splitlines()) != 1 or any(c in query for c in chr(96) + "$;<>&|") or "--pre" in query:
        return False
    if re.search(r'(?:^|\s)(?:/work/?|/home/?|/)(?:\s|$)', query):
        return False
    if query.startswith("sed "):
        return bool(re.match(r"sed -n '[0-9]+(?:,[0-9]+)?p' ", query))
    return bool(re.match(r"(?:cat|grep|head|ls|rg|tail|wc) ", query))


def commands(root):
    seen = set()
    for transcript in sorted(root.glob("chunk-1122-*-forge2/transcripts/*/*.jsonl.gz")):
        digest = hashlib.sha256(transcript.read_bytes()).hexdigest()
        with gzip.open(transcript, "rt") as stream:
            for line_no, line in enumerate(stream, 1):
                message = json.loads(line).get("message", {})
                for call_no, call in enumerate(message.get("tool_calls") or [], 1):
                    function = call["function"]
                    if function.get("name") != "bash":
                        continue
                    try:
                        command = json.loads(function["arguments"])["command"]
                    except (ValueError, KeyError, TypeError):
                        continue
                    if not eligible(command) or command in seen:
                        continue
                    seen.add(command)
                    yield {
                        "command": command,
                        "source": transcript.relative_to(root).as_posix(),
                        "sha256": digest,
                        "line": line_no,
                        "call": call_no,
                    }


if __name__ == "__main__":
    from itertools import islice

    sample = list(islice(commands(Path(sys.argv[1])), 320))
    if len(sample) != 320:
        sys.exit(f"expected 320 eligible commands, got {len(sample)}")
    for entry in sample:
        print(json.dumps(entry, ensure_ascii=False, separators=(",", ":")))
