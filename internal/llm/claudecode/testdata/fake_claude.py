#!/usr/bin/env python3
"""Offline Claude Code protocol fixture. Never authenticates or calls a model."""
import json
import os
import subprocess
import sys
import time
import urllib.request

args = sys.argv[1:]
def option(name, default=""):
    return args[args.index(name) + 1] if name in args else default

def emit(value):
    print(json.dumps(value), flush=True)

prompt = sys.stdin.read()
sid = option("--resume", option("--session-id", "worker-session"))
if os.environ.get("FAKE_CLAUDE_LOG"):
    with open(os.environ["FAKE_CLAUDE_LOG"], "a") as f:
        f.write(json.dumps({"args": args, "prompt": prompt, "cwd": os.getcwd(),
                           "api_key": os.environ.get("ANTHROPIC_API_KEY")}) + "\n")
mode = option("--model", "normal")
emit({"type": "system", "subtype": "init", "session_id": sid})
if mode == "block":
    child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(300)"])
    if os.environ.get("FAKE_CLAUDE_PID"):
        with open(os.environ["FAKE_CLAUDE_PID"], "w") as f:
            f.write(str(child.pid))
    time.sleep(300)
if mode == "bad-stream":
    print("not JSON", flush=True)
    sys.exit(0)
if mode == "missing-result":
    sys.exit(0)
if mode == "fail":
    emit({"type": "result", "subtype": "error_during_execution", "is_error": True,
          "errors": ["subscription usage limit reached"], "session_id": sid})
    sys.exit(1)
if mode == "mcp":
    config = json.loads(option("--mcp-config"))["mcpServers"]["amplio"]
    def rpc(method, params):
        req = urllib.request.Request(config["url"], data=json.dumps(
            {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode(),
            headers={**config["headers"], "Content-Type": "application/json"})
        with urllib.request.urlopen(req) as response:
            return json.load(response)
    assert rpc("initialize", {"protocolVersion": "2025-03-26"})["result"]["capabilities"]["tools"] == {}
    names = {t["name"] for t in rpc("tools/list", {})["result"]["tools"]}
    assert "spawn_agent" in names and "bash" not in names and "conclude" not in names
    assert not rpc("tools/call", {"name": "session_list", "arguments": {}})["result"]["isError"]
emit({"type": "stream_event", "session_id": sid, "event": {"type": "content_block_delta", "delta": {"type": "text_delta", "text": "Hello"}}})
emit({"type": "assistant", "session_id": sid, "message": {"content": [{"type": "text", "text": "Inspecting"}, {"type": "tool_use", "id": "read-1", "name": "Read", "input": {"file_path": "README.md"}}]}})
emit({"type": "user", "session_id": sid, "message": {"content": [{"type": "tool_result", "tool_use_id": "read-1", "content": "file contents"}]}})
result = {"type": "result", "subtype": "success", "result": "Done", "session_id": sid,
          "usage": {"input_tokens": 10, "output_tokens": 4}}
if "--json-schema" in args:
    request = json.loads(prompt)
    calls = []
    if request["tools"]:
        calls = [{"name": request["tools"][0]["Name"], "arguments": {"value": "test"}}]
    result["structured_output"] = {"content": "worker answer", "tool_calls": calls}
if mode == "denied":
    result["permission_denials"] = [{"tool_name": "Bash"}]
emit(result)
