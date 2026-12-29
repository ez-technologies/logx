"""Hook for cloud sessions: heartbeat, save, stop signal, token budget per task, hard ceiling.

Every EZC_EVERY tool calls, and every EZC_BEAT seconds from a timer (EZC_BEATS times), one
temporary commit on top of HEAD replaces the branch claude/tmp-<id>. Its tree is the work not yet
committed and its message is the status. The session's branch, HEAD and index are left alone.
The same status is one comment, edited in place, on the task's issue EZC_ISSUE of EZC_REPO.
The label ezc-stop on that issue stops the session. Call number
EZC_MAX+1 and every later one is refused. A stop saves first.
A prompt line `ezc-task: issue=N budget=N branch=claude/...` gives a task its budget (see used()).
When a task's budget, the signal or the ceiling stops it, only writing .ezc/HANDOFF.md is still
allowed; then one commit goes to the task's branch. The worker never opens a pull request.
The timer runs on the machine: the model is not asked, and nothing is printed into its context.
The repository is public: the status holds counts, tool names and words of ours, never session text.
"""
import contextlib
import fcntl
import glob
import json
import os
import re
import subprocess
import sys
import time

STOP_LABEL = "ezc-stop"
TASK = re.compile(r"^ezc-task:[ \t]*issue=(\d+)[ \t]+budget=(\d+)[ \t]+branch=(claude/(?!tmp-)[\w./-]+)[ \t]*$", re.M)
NOTE = ".ezc/HANDOFF.md"
WEIGHTS = {"tokens_in": 1, "tokens_out": 5, "cache_write": 1.25, "cache_read": 0.1}  # the price ratios
BAD_NAMES = re.compile(r"(^|/)\.env($|\.)|\.(pem|p12|pfx|key)$|(^|/)id_(rsa|ed25519|ecdsa)|"
                       r"(^|/)(\.netrc|credentials|secrets?)(\.(json|ya?ml))?$")
BAD_LINES = re.compile(r"gh[pousr]_[A-Za-z0-9]{36}|github_pat_\w{60}|sk-ant-[\w-]{40}|AKIA[0-9A-Z]{16}|"
                       r"-----BEGIN ([A-Z]+ )?PRIVATE KEY|eyJ[\w-]{16,}\.eyJ[\w-]{16,}\.|"
                       r"(password|passwd|secret|api_?key|token)[\"']?\s*[:=]\s*[\"'][^\"'\s]{16,}", re.I)


def git(*args, stdin="", index=None):
    """The command's output, or None when it failed or hung."""
    try:
        p = subprocess.run(["git", "-C", os.environ["CLAUDE_PROJECT_DIR"], *args], input=stdin,
                           capture_output=True, text=True, errors="replace", timeout=30,
                           env=dict(os.environ, GIT_INDEX_FILE=index) if index else None)
    except subprocess.TimeoutExpired:
        return None
    return p.stdout.strip() if p.returncode == 0 else None


def fetch(branch):
    """The branch's commit, kept under refs/ezc so the session's own FETCH_HEAD is left alone."""
    ref = "refs/ezc/" + branch
    if git("fetch", "-q", "--no-write-fetch-head", "origin", f"+refs/heads/{branch}:{ref}") is None:
        return None
    return git("rev-parse", ref)


def snapshot(sid):
    """The tree of the work as it is now, in an index of our own. Returns (tree or None, files left out)."""
    index = os.path.join(folder(), sid + ".index")
    if git("read-tree", "HEAD", index=index) is None or git("add", "-A", index=index) is None:
        return None, 0
    skipped = 0
    for name in (git("diff", "--cached", "--name-only", "-z", index=index) or "").split("\0"):
        if not name:
            continue
        added = git("diff", "--cached", "--unified=0", "--", name, index=index) or ""
        if BAD_NAMES.search(name) or any(l.startswith("+") and BAD_LINES.search(l) for l in added.split("\n")):
            git("reset", "-q", "HEAD", "--", name, index=index)
            skipped += 1
    return git("write-tree", index=index), skipped


def api(method, path, body=None):
    """GitHub's REST API through gh, which the session's proxy signs. None when it failed."""
    env = dict(os.environ)
    env.setdefault("GH_TOKEN", "proxy-injected")
    args = ["gh", "api", "-X", method, f"repos/{os.environ.get('EZC_REPO', '')}/{path}"]
    try:
        p = subprocess.run(args + (["--input", "-"] if body else []), input=json.dumps(body) if body else "",
                           capture_output=True, text=True, timeout=30, env=env)
        return json.loads(p.stdout) if p.returncode == 0 else None
    except (OSError, ValueError, subprocess.TimeoutExpired):
        return None


def publish(sid, state, line):
    """Writes the status into the session's one comment on the task's issue."""
    issue = issue_of(state)
    if not issue.isdigit():
        return
    marker = f"<!-- ezc:{sid} -->"
    if not state.get("comment"):
        for c in api("GET", f"issues/{issue}/comments?per_page=100") or []:
            if marker in c.get("body", ""):
                state["comment"] = c["id"]
    body = {"body": f"{marker}\n`{line}`"}
    if state.get("comment"):
        api("PATCH", f"issues/comments/{state['comment']}", body)
    else:
        state["comment"] = (api("POST", f"issues/{issue}/comments", body) or {}).get("id")


def save(sid, state, most):
    """Saves the work on the temporary branch and reports. Returns the short sha or "failed"."""
    tree, state["skipped"] = snapshot(sid)
    line = status(state, most)
    commit = tree and git("commit-tree", tree, "-p", "HEAD", "-m", line)
    if not commit or git("push", "-q", "-f", "origin", f"{commit}:refs/heads/claude/tmp-{sid}") is None:
        publish(sid, state, line + " saved=failed")
        return "failed"
    publish(sid, state, f"{line} saved={commit[:7]}")
    return commit[:7]


def issue_of(state):
    return str(state.get("issue") or os.environ.get("EZC_ISSUE", ""))


def signalled(state):
    """Only someone with rights on the repository can label an issue, also on a public one."""
    issue = issue_of(state)
    labels = api("GET", f"issues/{issue}/labels") if issue.isdigit() else None
    return any(label.get("name") == STOP_LABEL for label in labels or [])


def last_reported(sid):
    """The count in the last status, for a session whose machine was replaced."""
    commit = fetch("claude/tmp-" + sid)
    if not commit:
        return 0
    found = re.search(r"calls=(\d+)", git("log", "-1", "--format=%s", commit) or "")
    return int(found.group(1)) if found else 0


def usage(path):
    """Token totals of the transcript and its subagents. A reply is written once per content block."""
    replies = {}
    for name in [path, *glob.glob(glob.escape(path.removesuffix(".jsonl")) + "/subagents/*.jsonl")]:
        try:
            with open(name, errors="replace") as f:
                for line in f:
                    try:
                        message = json.loads(line)["message"]
                        replies[message["id"]] = message["usage"]
                    except (ValueError, KeyError, TypeError):
                        continue
        except OSError:
            continue
    keys = {"tokens_in": "input_tokens", "tokens_out": "output_tokens",
            "cache_read": "cache_read_input_tokens", "cache_write": "cache_creation_input_tokens"}
    if not replies:
        return {}
    return {k: sum(u.get(v) or 0 for u in replies.values()) for k, v in keys.items()}


def used(path):
    """What the session cost so far, in input tokens: each kind weighed by its price."""
    return int(sum(WEIGHTS[k] * n for k, n in usage(path).items()))


def status(state, most):
    path = state.get("transcript") or ""
    totals = usage(path)
    tokens = " ".join(f"{k}={totals.get(k, 'unknown')}" for k in WEIGHTS)
    if state.get("budget"):
        tokens += f" used={used(path) - state['base']} budget={state['budget']}"
    seen = state.get("at") or time.time()
    with contextlib.suppress(OSError):
        seen = max(seen, os.path.getmtime(path))
    return (f"calls={state['calls']} max={most} state={'stopped' if state['stopped'] else 'running'} "
            f"reason={state.get('reason') or '-'} skipped={state.get('skipped', 0)} "
            f"{tokens} last={state.get('last') or '-'} idle_s={int(time.time() - seen)} "
            f"at={time.strftime('%H:%M:%SZ', time.gmtime())}")


def folder():
    path = os.environ.get("EZC_STATE_DIR", "/tmp/ezc-checkpoint")
    os.makedirs(path, exist_ok=True)
    return path


@contextlib.contextmanager
def session(sid):
    """The session's state, locked against parallel calls and the timer, saved on the way out."""
    with open(os.path.join(folder(), sid), "a+") as f:
        fcntl.flock(f, fcntl.LOCK_EX)
        f.seek(0)
        state = json.loads(f.read() or "null") or {"calls": last_reported(sid), "stopped": False}
        yield state
        f.seek(0)
        f.truncate()
        json.dump(state, f)


def beat(sid):
    most = int(os.environ.get("EZC_MAX", "200"))
    with open(os.path.join(folder(), sid + ".beat"), "w") as only:
        try:
            fcntl.flock(only, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            return  # a timer of this session already runs
        for _ in range(int(os.environ.get("EZC_BEATS", "240"))):
            time.sleep(float(os.environ.get("EZC_BEAT", "60")))
            with session(sid) as state:
                save(sid, state, most)


def start_timer(sid):
    """Starts the timer unless one holds the lock. SessionStart does not fire for a hook added mid-session."""
    with open(os.path.join(folder(), sid + ".beat"), "w") as only:
        try:
            fcntl.flock(only, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            return
    subprocess.Popen([sys.executable, "-I", os.path.abspath(__file__), "--beat", sid], start_new_session=True,
                     stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def handoff(sid, state, most):
    """Commits the work and the note to the task's branch. Returns what the stop message says."""
    if not state.get("wrote"):
        note = os.path.join(os.environ["CLAUDE_PROJECT_DIR"], NOTE)
        os.makedirs(os.path.dirname(note), exist_ok=True)
        with open(note, "a") as f:
            f.write(f"\nStopped ({state['wrapping']}) after {state['calls']} tool calls; "
                    "no note from the model for this stop.\n")
    tree, state["skipped"] = snapshot(sid)
    commit = tree and git("commit-tree", tree, "-p", "HEAD", "-m", f"handoff: stopped ({state['wrapping']})")
    pushed = commit and git("push", "-q", "origin", f"{commit}:refs/heads/{state['branch']}") is not None
    if pushed:
        git("reset", "-q", commit)  # HEAD and index only: the next round builds on this commit
    state["done"], state["stopped"], state["reason"] = True, True, state["wrapping"]
    saved = save(sid, state, most)
    return f"Pushed to {state['branch']}." if pushed else f"The push to the branch failed; saved: {saved}."


def stop(why, event="PreToolUse", final=True):
    """Refuses the tool; `final` also ends the turn."""
    out = {"continue": False, "stopReason": why} if final else {}
    if event == "PreToolUse":
        out["hookSpecificOutput"] = {"hookEventName": event, "permissionDecision": "deny",
                                     "permissionDecisionReason": why}
    print(json.dumps(out))


def note_tool(event):
    path = (event.get("tool_input") or {}).get("file_path") or ""
    return (event.get("tool_name") in ("Read", "Write", "Edit")
            and os.path.realpath(path) == os.path.realpath(os.path.join(os.environ["CLAUDE_PROJECT_DIR"], NOTE)))


def wrap_up(sid, state, most, event):
    """A task that must stop: the note may still be written, nothing else."""
    state["tries"] = state.get("tries", 0) + 1
    if note_tool(event) and state["tries"] <= 8:
        return
    if state["tries"] <= 3:
        stop(f"Stop working: {state['wrapping']}. Write {NOTE} now with three short sections, Done, Left and "
             "Stuck on (no secrets, the repository is public). No other tool will run.", final=False)
        return
    stop(handoff(sid, state, most))


def main():
    event = json.load(sys.stdin)
    if os.environ.get("CLAUDE_CODE_REMOTE") != "true":
        return
    sid = re.sub(r"[^a-zA-Z0-9]", "", event.get("session_id", ""))[:8] or "unknown"
    every, most = int(os.environ.get("EZC_EVERY", "10")), int(os.environ.get("EZC_MAX", "200"))
    kind = event.get("hook_event_name")
    if kind == "UserPromptSubmit":
        task = TASK.search(event.get("prompt") or "")
        if task:
            with session(sid) as state:
                state.update(issue=task[1], budget=int(task[2]), branch=task[3], base=used(event.get("transcript_path") or ""),
                             wrapping=None, wrote=False, done=False, tries=0, stopped=False, reason=None, comment=None)
        return
    if kind in ("PostToolUse", "Stop"):
        with session(sid) as state:
            if not state.get("wrapping") or state.get("done"):
                return
            if kind == "PostToolUse":
                if not note_tool(event) or event.get("tool_name") == "Read":
                    return
                state["wrote"] = True
            why = handoff(sid, state, most)
        if kind == "PostToolUse":
            stop(why, kind)
        return
    if kind == "SessionStart":
        with session(sid) as state:
            state["transcript"] = event.get("transcript_path")
        start_timer(sid)
        return
    start_timer(sid)
    with session(sid) as state:
        tool = event.get("tool_name") or ""
        state["last"] = "mcp" if tool.startswith("mcp__") else tool if re.fullmatch(r"[A-Za-z]{1,30}", tool) else "other"
        state["at"], state["transcript"] = time.time(), event.get("transcript_path")
        state["calls"] += 1
        if state.get("done"):
            stop(f"This task was stopped ({state['reason']}). A new ezc-task line starts another round.")
            return
        if state.get("wrapping"):
            wrap_up(sid, state, most, event)
            return
        over = state["calls"] > most
        due = state["calls"] % every == 0
        spent = state.get("budget") and used(state["transcript"] or "") - state["base"] >= state["budget"]
        reason = "ceiling" if over else "budget" if spent else None
        if not reason and (due or state["stopped"]):
            reason = "signal" if signalled(state) else None
        if reason and state.get("branch"):
            state["wrapping"] = reason
            save(sid, state, most)
            wrap_up(sid, state, most, event)
            return
        state["stopped"], state["reason"] = reason is not None, reason
        if not (reason or due):
            return
        saved = save(sid, state, most)
    if reason:
        why = (f"Stopped by the checkpoint hook ({reason}) after {state['calls']} tool calls. "
               f"Work saved on claude/tmp-{sid}: {saved}.")
        print(json.dumps({"continue": False, "stopReason": why, "hookSpecificOutput": {
            "hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": why}}))


if __name__ == "__main__":
    if sys.argv[1:2] == ["--beat"]:
        beat(sys.argv[2])
    else:
        main()
