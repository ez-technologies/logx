"""PreToolUse hook for cloud sessions: checkpoint, report, obey a stop signal, hard ceiling.

Every EZC_EVERY tool calls it commits and pushes the work, writes one status line to
claude/status-<id> and reads `control` from the branch test/cloud-control ("stop" stops).
Call number EZC_MAX+1 and every later one is refused. A stop saves the work first.
The repository is public: the status holds counts and words of ours, never session text.
"""
import fcntl
import json
import os
import re
import subprocess
import sys

CONTROL = "test/cloud-control"
BAD_NAMES = re.compile(r"(^|/)\.env($|\.)|\.(pem|p12|pfx|key)$|(^|/)id_(rsa|ed25519|ecdsa)|"
                       r"(^|/)(\.netrc|credentials|secrets?)(\.(json|ya?ml))?$")
BAD_LINES = re.compile(r"gh[pousr]_[A-Za-z0-9]{36}|github_pat_\w{60}|sk-ant-[\w-]{40}|AKIA[0-9A-Z]{16}|"
                       r"-----BEGIN ([A-Z]+ )?PRIVATE KEY|eyJ[\w-]{16,}\.eyJ[\w-]{16,}\.|"
                       r"(password|passwd|secret|api_?key|token)[\"']?\s*[:=]\s*[\"'][^\"'\s]{16,}", re.I)


def git(*args, stdin=""):
    """The command's output, or None when it failed or hung."""
    try:
        p = subprocess.run(["git", "-C", os.environ["CLAUDE_PROJECT_DIR"], *args], input=stdin,
                           capture_output=True, text=True, errors="replace", timeout=30)
    except subprocess.TimeoutExpired:
        return None
    return p.stdout.strip() if p.returncode == 0 else None


def fetch(branch):
    return None if git("fetch", "-q", "origin", "refs/heads/" + branch) is None else git("rev-parse", "FETCH_HEAD")


def checkpoint(sid):
    """Commits and pushes the work. Returns (short sha or "failed", files left out)."""
    if git("add", "-A") is None:
        return "failed", 0
    skipped = 0
    for name in (git("diff", "--cached", "--name-only", "-z") or "").split("\0"):
        if not name:
            continue
        added = git("diff", "--cached", "--unified=0", "--", name) or ""
        if BAD_NAMES.search(name) or any(l.startswith("+") and BAD_LINES.search(l) for l in added.split("\n")):
            git("reset", "-q", "--", name)
            skipped += 1
    if git("diff", "--cached", "--quiet") is None and git("commit", "-qm", "checkpoint (hook)") is None:
        return "failed", skipped
    branch = git("branch", "--show-current") or ""
    if not branch.startswith("claude/"):
        branch = "claude/ckpt-" + sid
    if git("push", "-q", "origin", "HEAD:refs/heads/" + branch) is None:
        return "failed", skipped
    return git("rev-parse", "--short", "HEAD"), skipped


def report(sid, line):
    ref = "claude/status-" + sid
    parent = fetch(ref)
    tree = git("mktree")
    commit = git("commit-tree", tree, *(["-p", parent] if parent else []), "-m", line)
    if commit:
        git("push", "-q", "origin", f"{commit}:refs/heads/{ref}")


def signalled():
    return fetch(CONTROL) is not None and git("show", "FETCH_HEAD:control") == "stop"


def last_reported(sid):
    """The count in the last status, for a session whose machine was replaced."""
    if not fetch("claude/status-" + sid):
        return 0
    found = re.search(r"calls=(\d+)", git("log", "-1", "--format=%s", "FETCH_HEAD") or "")
    return int(found.group(1)) if found else 0


def main():
    event = json.load(sys.stdin)
    if os.environ.get("CLAUDE_CODE_REMOTE") != "true":
        return
    sid = re.sub(r"[^a-zA-Z0-9]", "", event.get("session_id", ""))[:8] or "unknown"
    every, most = int(os.environ.get("EZC_EVERY", "10")), int(os.environ.get("EZC_MAX", "200"))
    folder = os.environ.get("EZC_STATE_DIR", "/tmp/ezc-checkpoint")
    os.makedirs(folder, exist_ok=True)
    with open(os.path.join(folder, sid), "a+") as f:
        fcntl.flock(f, fcntl.LOCK_EX)
        f.seek(0)
        state = json.loads(f.read() or "null") or {"calls": last_reported(sid), "stopped": False}
        state["calls"] += 1
        over = state["calls"] > most
        due = state["calls"] % every == 0
        reason = "ceiling" if over else None
        if not over and (due or state["stopped"]):
            reason = "signal" if signalled() else None
        state["stopped"] = reason is not None
        f.seek(0)
        f.truncate()
        json.dump(state, f)
        f.flush()
        if not (reason or due):
            return
        sha, skipped = checkpoint(sid)
        report(sid, f"calls={state['calls']} max={most} state={'stopped' if reason else 'running'} "
                    f"reason={reason or '-'} ckpt={sha} skipped={skipped}")
    if reason:
        why = f"Stopped by the checkpoint hook ({reason}) after {state['calls']} tool calls. Work saved: {sha}."
        print(json.dumps({"continue": False, "stopReason": why, "hookSpecificOutput": {
            "hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": why}}))


if __name__ == "__main__":
    main()
