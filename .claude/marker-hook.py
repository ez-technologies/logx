"""Test of a PermissionRequest hook in a cloud session: allows ONE harmless command, logs every
call, and answers nothing for anything else, so Claude keeps its own prompt. Not for merging."""
import json
import os
import sys
import time

MARKER = "echo ezcrew-hook-marker"

p = json.load(sys.stdin)
command = p.get("tool_input", {}).get("command")
allow = p.get("tool_name") == "Bash" and command == MARKER
with open(os.environ.get("EZCREW_HOOK_LOG", "/tmp/ezcrew-hook.log"), "a") as log:
    log.write("%s hook fired: tool=%s mode=%s remote=%s answer=%s command=%r\n" % (
        time.strftime("%H:%M:%S"), p.get("tool_name"), p.get("permission_mode"),
        os.environ.get("CLAUDE_CODE_REMOTE", ""), "allow" if allow else "none", command))
if allow:
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "PermissionRequest", "decision": {"behavior": "allow"}}}))
