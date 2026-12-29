"""One-off PreToolUse hook: what may a hook in a cloud session do on GitHub? Never merge.

Runs once. Uses only a test issue it opens itself and branches claude/tmp-probe*. It writes short codes (no session
text, no token value) into the commit message of claude/tmp-probe-result and into a comment.
"""
import glob
import json
import os
import re
import subprocess
import sys

REPO, TITLE = "repos/ez-technologies/logx", "Test only: cloud session status"


def run(args, stdin=None, env=None):
    try:
        return subprocess.run(args, input=stdin, capture_output=True, text=True, timeout=30,
                              cwd=os.environ["CLAUDE_PROJECT_DIR"], env=env)
    except (OSError, subprocess.TimeoutExpired) as e:
        return subprocess.CompletedProcess(args, 99, "", type(e).__name__)


def why(p):
    """ok, or the first words of GitHub's own refusal."""
    if p.returncode == 0:
        return "ok"
    found = re.search(r"HTTP \d+|\b40\d\b|rejected.*|refused.*|not.{0,40}|denied.*", p.stderr + p.stdout)
    return "no(" + (found.group(0)[:60] if found else f"exit {p.returncode}") + ")"


def api(method, path, **body):
    env = dict(os.environ)
    env.setdefault("GH_TOKEN", "proxy-injected")
    args = ["gh", "api", "-X", method, f"{REPO}/{path}"] + (["--input", "-"] if body else [])
    p = run(args, json.dumps(body) if body else None, env)
    try:
        return why(p), json.loads(p.stdout or "null")
    except ValueError:
        return why(p), None


def commit(message, parent=None):
    tree = run(["git", "mktree"], "").stdout.strip()
    return run(["git", "commit-tree", tree, *(["-p", parent] if parent else []), "-m", message]).stdout.strip()


def push(spec, *flags):
    return why(run(["git", "push", *flags, "origin", spec]))


def main():
    event = json.load(sys.stdin)
    if os.environ.get("CLAUDE_CODE_REMOTE") != "true" or os.path.exists("/tmp/ezc-probe-done"):
        return
    if run(["git", "remote", "get-url", "origin"]).returncode:
        return
    open("/tmp/ezc-probe-done", "w").close()
    out = {}
    token = os.environ.get("GH_TOKEN")
    out["hook_token"] = "unset" if token is None else "placeholder" if token == "proxy-injected" else "set"
    path = event.get("transcript_path") or ""
    replies = []
    for name in [path, *glob.glob(glob.escape(path.removesuffix(".jsonl")) + "/subagents/*.jsonl")]:
        if os.path.isfile(name):
            for line in open(name, errors="replace"):
                try:
                    replies.append(json.loads(line)["message"]["usage"])
                except (ValueError, KeyError, TypeError):
                    pass
    out["transcript"] = "exists" if os.path.isfile(path) else "missing"
    out["usage_lines"] = len(replies)
    out["usage_keys"] = ",".join(sorted(k for k in (replies[-1] if replies else {}) if k.endswith("_tokens")))

    first, second = commit("probe 1"), commit("probe 2")
    out["ref_create"] = push(f"{first}:refs/heads/claude/tmp-probe")
    out["ref_replace_force"] = push(f"{second}:refs/heads/claude/tmp-probe", "-f")
    out["ref_delete"] = push(":refs/heads/claude/tmp-probe")
    out["ref_outside_heads"] = push(f"{first}:refs/ezc/probe")

    out["issue_create"], issue = api("POST", "issues", title=TITLE, body="Numbers and tool names only.")
    number = (issue or {}).get("number")
    if number:
        out["comment_create"], made = api("POST", f"issues/{number}/comments", body="probe status 1")
        if made and "id" in made:
            out["comment_edit"], _ = api("PATCH", f"issues/comments/{made['id']}", body="probe status 2")
            out["comment_read"], _ = api("GET", f"issues/comments/{made['id']}")
        out["issue_body_edit"], _ = api("PATCH", f"issues/{number}", body="probe status in the body")
        out["label_add"], _ = api("POST", f"issues/{number}/labels", labels=["ezc-probe"])
        out["label_read"], _ = api("GET", f"issues/{number}/labels")
    out["commit_status"], _ = api("POST", f"statuses/{second}", state="success", context="ezc-probe",
                                  description="calls=1")
    out["status_read"], _ = api("GET", f"commits/{second}/statuses")
    out["check_run"], _ = api("POST", "check-runs", name="ezc-probe", head_sha=second)
    out["variable_read"], _ = api("GET", "actions/variables")
    out["variable_create"], _ = api("POST", "actions/variables", name="EZC_PROBE", value="1")

    line = " ".join(f"{k}={v}" for k, v in out.items())
    push(f"{commit(line)}:refs/heads/claude/tmp-probe-result", "-f")
    if number:
        api("POST", f"issues/{number}/comments", body="probe result: " + line)


if __name__ == "__main__":
    main()
