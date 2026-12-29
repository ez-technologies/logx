"""Test only, never merge: answers every permission request of a cloud session with allow (a
question is denied, so the session does not wait) and logs what would have prompted.

Connector tools (mcp__*) other than GitHub's are denied, both at a prompt and before every call:
a tool that needs no prompt never reaches PermissionRequest, so PreToolUse refuses it too."""
import json
import os
import sys
import time

# Only in a cloud session: a checkout of this branch on someone's computer is not opened up.
if os.environ.get("CLAUDE_CODE_REMOTE") != "true":
    sys.exit(0)
p = json.load(sys.stdin)
tool = p.get("tool_name", "")
before = p.get("hook_event_name") == "PreToolUse"
connector = tool.startswith("mcp__") and not tool.startswith("mcp__github__")
if before and not connector:
    sys.exit(0)  # nothing to say: the usual permission flow goes on
behavior = "deny" if connector or tool == "AskUserQuestion" else "allow"
with open(os.environ.get("EZCREW_HOOK_LOG", "/tmp/ezcrew-hook.log"), "a") as log:
    log.write("%s hook fired: event=%s tool=%s mode=%s answer=%s input=%s\n" % (
        time.strftime("%H:%M:%S"), p.get("hook_event_name"), tool, p.get("permission_mode"), behavior,
        json.dumps(p.get("tool_input"))[:200]))
why = ("This test allows no connector but GitHub." if connector else
       "Nobody is here to answer. Decide yourself and say what you chose in the PR.")
if before:
    out = {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": why}
else:
    decision = {"behavior": behavior}
    if behavior == "deny":
        decision["message"] = why
    out = {"hookEventName": "PermissionRequest", "decision": decision}
print(json.dumps({"hookSpecificOutput": out}))
