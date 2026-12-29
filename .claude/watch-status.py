"""Runs on our side, no model: reads a task issue once, shows the session's status, may stop it.

    python3 watch-status.py --repo owner/name --issue N [--max-used N] [--max-calls N] [--stale SECONDS]

Adds the label ezc-stop when a running session spent --max-used (default: its budget), made more
than --max-calls calls (default: its ceiling), or did not update for --stale seconds (default 600).
The read is conditional (ETag): an unchanged issue costs no rate limit.
Exit 0: read. 1: the read failed. 2: the issue holds no status.
"""
import argparse
import calendar
import json
import os
import re
import subprocess
import sys
import time

BLOCK = re.compile(r"<!-- ezc:begin -->(.*?)<!-- ezc:end -->", re.S)
STOP_LABEL = "ezc-stop"


def read(path, cache):
    """The issue and whether it changed since the last read."""
    try:
        with open(cache) as f:
            old = json.load(f)
    except (OSError, ValueError):
        old = {}
    args = ["gh", "api", "-i", path] + (["-H", "If-None-Match: " + old["etag"]] if old.get("etag") else [])
    p = subprocess.run(args, capture_output=True, text=True, timeout=30)
    head, _, body = p.stdout.replace("\r\n", "\n").partition("\n\n")
    code = head.split()[1] if len(head.split()) > 1 else ""
    if code == "304" and "issue" in old:
        return old["issue"], False
    if code != "200":
        sys.exit(f"read failed: {code or p.stderr.strip()[:200]}")
    etag = re.search(r"^etag: *(.+)$", head, re.I | re.M)
    issue = json.loads(body)
    issue = {"body": issue.get("body") or "", "labels": [label["name"] for label in issue.get("labels", [])]}
    os.makedirs(os.path.dirname(cache) or ".", exist_ok=True)
    with open(cache, "w") as f:
        json.dump({"etag": etag[1] if etag else None, "issue": issue}, f)
    return issue, True


def number(text):
    return int(text) if str(text).isdigit() else None


def reasons(status, age, args):
    """Why this session should be stopped. A finished or stopping one is not stopped again."""
    found = []
    if status.get("state") == "running":
        used, limit = number(status.get("used")), args.max_used or number(status.get("budget"))
        calls, most = number(status.get("calls")), args.max_calls or number(status.get("max"))
        if used is not None and limit is not None and used >= limit:
            found.append(f"used {used} of {limit}")
        if calls is not None and most is not None and calls > most:
            found.append(f"{calls} calls of {most}")
    if status.get("state") in ("running", "wrapping") and age > args.stale:
        found.append(f"no update for {age}s")
    return found


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--repo", required=True)
    ap.add_argument("--issue", required=True, type=int)
    ap.add_argument("--max-used", type=int)
    ap.add_argument("--max-calls", type=int)
    ap.add_argument("--stale", type=int, default=600)
    ap.add_argument("--cache")
    args = ap.parse_args()
    cache = args.cache or os.path.expanduser(f"~/.cache/ezc-watch/{args.repo.replace('/', '-')}-{args.issue}.json")
    path = f"repos/{args.repo}/issues/{args.issue}"
    issue, changed = read(path, cache)
    block = BLOCK.search(issue["body"])
    if not block:
        print("no status in the issue")
        sys.exit(2)
    status = dict(line.split(": ", 1) for line in block[1].splitlines() if ": " in line)
    try:
        age = int(time.time() - calendar.timegm(time.strptime(status["updated"], "%Y-%m-%dT%H:%M:%SZ")))
    except (KeyError, ValueError):
        age = args.stale + 1
    print(f"state={status.get('state')} reason={status.get('reason')} calls={status.get('calls')}/{status.get('max')} "
          f"used={status.get('used')}/{status.get('budget')} tool={status.get('tool')} idle_s={status.get('idle_s')} "
          f"updated={age}s ago session={status.get('session')}" + ("" if changed else " (unchanged)"))
    why = reasons(status, age, args)
    if STOP_LABEL in issue["labels"]:
        print(f"{STOP_LABEL} is already on the issue")
    elif why:
        subprocess.run(["gh", "api", "-X", "POST", path + "/labels", "-f", f"labels[]={STOP_LABEL}"],
                       check=True, capture_output=True, text=True, timeout=30)
        print(f"added {STOP_LABEL}: " + ", ".join(why))


if __name__ == "__main__":
    main()
