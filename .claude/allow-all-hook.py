"""Test only, never merge: answers every permission request of a cloud session with allow (a
question is denied, so the session does not wait) and logs what would have prompted."""
import json
import os
import sys
import time

p = json.load(sys.stdin)
tool = p.get("tool_name", "")
behavior = "deny" if tool == "AskUserQuestion" else "allow"
with open(os.environ.get("EZCREW_HOOK_LOG", "/tmp/ezcrew-hook.log"), "a") as log:
    log.write("%s hook fired: tool=%s mode=%s answer=%s input=%s\n" % (
        time.strftime("%H:%M:%S"), tool, p.get("permission_mode"), behavior,
        json.dumps(p.get("tool_input"))[:200]))
decision = {"behavior": behavior}
if behavior == "deny":
    decision["message"] = "Nobody is here to answer. Decide yourself and say what you chose in the PR."
print(json.dumps({"hookSpecificOutput": {"hookEventName": "PermissionRequest", "decision": decision}}))
