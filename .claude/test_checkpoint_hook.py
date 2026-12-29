"""Tests of checkpoint-hook.py against a local bare repository standing in for GitHub."""
import json
import os
import subprocess
import tempfile
import time
import unittest

HOOK = os.path.join(os.path.dirname(os.path.abspath(__file__)), "checkpoint-hook.py")
TMP = "claude/tmp-abcd1234"


FAKE_GH = """#!/usr/bin/env python3
import json, os, sys
db = os.environ["FAKE_GH_DB"]
data = json.load(open(db)) if os.path.exists(db) else {"comments": [], "labels": []}
method, path = sys.argv[3], sys.argv[4]
body = json.loads(sys.stdin.read()) if "--input" in sys.argv else None
if os.path.exists(db + ".down"):
    sys.exit(1)
if path.endswith("/labels"):
    out = [{"name": n} for n in data["labels"]]
elif method == "POST":
    out = {"id": len(data["comments"]) + 1, "body": body["body"]}
    data["comments"].append(out)
elif method == "PATCH":
    out = data["comments"][int(path.rsplit("/", 1)[1]) - 1]
    out["body"] = body["body"]
else:
    out = data["comments"]
json.dump(data, open(db, "w"))
print(json.dumps(out))
"""


def git(cwd, *args):
    return subprocess.run(["git", *args], cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()


class CheckpointHook(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        t = self.tmp.name
        self.origin, self.work, self.state = f"{t}/origin.git", f"{t}/work", f"{t}/state"
        git(t, "init", "-q", "--bare", "-b", "main", self.origin)
        git(t, "clone", "-q", self.origin, self.work)
        git(self.work, "config", "user.email", "t@example.com")
        git(self.work, "config", "user.name", "t")
        self.write("a.txt", "a\n")
        git(self.work, "add", "-A")
        git(self.work, "commit", "-qm", "base")
        git(self.work, "push", "-q", "origin", "HEAD:main")
        git(self.work, "checkout", "-qb", "claude/task")
        os.mkdir(f"{t}/bin")
        with open(f"{t}/bin/gh", "w") as f:
            f.write(FAKE_GH)
        os.chmod(f"{t}/bin/gh", 0o755)
        self.db = f"{t}/gh.json"

    def tearDown(self):
        self.tmp.cleanup()

    def write(self, name, text):
        with open(f"{self.work}/{name}", "w") as f:
            f.write(text)

    def call(self, every=3, most=100, remote=True, event="PreToolUse", tool="Bash", transcript="", beats=0):
        env = dict(os.environ, EZC_EVERY=str(every), EZC_MAX=str(most), EZC_STATE_DIR=self.state,
                   EZC_BEAT="0.2", EZC_BEATS=str(beats), EZC_ISSUE="9", EZC_REPO="o/r",
                   PATH=f"{self.tmp.name}/bin:" + os.environ["PATH"], FAKE_GH_DB=self.db,
                   CLAUDE_PROJECT_DIR=self.work, CLAUDE_CODE_REMOTE="true" if remote else "")
        p = subprocess.run(["python3", "-I", HOOK], env=env, capture_output=True, text=True, check=True, timeout=20,
                           input=json.dumps({"session_id": "abcd1234-5678", "hook_event_name": event,
                                             "tool_name": tool, "transcript_path": transcript}))
        return json.loads(p.stdout) if p.stdout.strip() else None

    def transcript(self):
        """Two replies of the model, the first written twice (one line per content block), and a subagent's."""
        def line(mid, n, text):
            return json.dumps({"type": "assistant", "message": {"id": mid, "content": [{"type": "text", "text": text}],
                               "usage": {"input_tokens": n, "output_tokens": 2 * n, "cache_read_input_tokens": 3 * n,
                                         "cache_creation_input_tokens": 4 * n}}}) + "\n"
        path = f"{self.tmp.name}/t.jsonl"
        with open(path, "w") as f:
            f.write(line("m1", 1, "SECRET words") + line("m1", 1, "SECRET words") + "not json\n" + line("m2", 10, "x"))
        os.makedirs(f"{self.tmp.name}/t/subagents", exist_ok=True)
        with open(f"{self.tmp.name}/t/subagents/agent-1.jsonl", "w") as f:
            f.write(line("m3", 100, "y"))
        return path

    def stopped(self, out):
        return bool(out) and out["continue"] is False and out["hookSpecificOutput"]["permissionDecision"] == "deny"

    def remote_file(self, branch, path):
        return git(self.origin, "show", f"{branch}:{path}")

    def status(self):
        return git(self.origin, "log", "-1", "--format=%s", TMP)

    def pushed(self):
        return sorted(git(self.origin, "for-each-ref", "--format=%(refname:short)", "refs/heads").split())

    def issue(self):
        if not os.path.exists(self.db):
            return {"comments": [], "labels": []}
        with open(self.db) as f:
            return json.load(f)

    def signal(self, word):
        data = self.issue()
        data["labels"] = ["ezc-stop"] if word == "stop" else []
        with open(self.db, "w") as f:
            json.dump(data, f)

    def test_outside_the_cloud_it_does_nothing(self):
        self.write("new.txt", "x\n")
        for _ in range(4):
            self.assertIsNone(self.call(remote=False))
        self.assertEqual(git(self.work, "status", "--porcelain"), "?? new.txt")

    def test_every_n_calls_one_temporary_commit_holds_the_work_and_the_status(self):
        head = git(self.work, "rev-parse", "HEAD")
        self.write("new.txt", "x\n")
        self.assertIsNone(self.call())
        self.assertIsNone(self.call())
        self.assertEqual(self.pushed(), ["main"])
        self.assertIsNone(self.call())
        self.assertEqual(self.remote_file(TMP, "new.txt"), "x")
        self.assertIn("calls=3 ", self.status())
        self.assertIn("state=running", self.status())
        self.write("new.txt", "y\n")
        for _ in range(3):
            self.call()
        self.assertEqual(self.remote_file(TMP, "new.txt"), "y")
        self.assertEqual(git(self.origin, "rev-parse", TMP + "^"), head, "replaced, not stacked")
        self.assertEqual(self.pushed(), [TMP, "main"])
        self.assertEqual(git(self.work, "rev-parse", "HEAD"), head, "the work branch gets no commit")
        self.assertEqual(git(self.work, "status", "--porcelain"), "?? new.txt", "the index is left alone")

    def test_stop_signal_saves_the_work_then_stops_and_continue_resumes(self):
        self.signal("stop")
        self.write("new.txt", "x\n")
        self.call()
        self.call()
        self.assertTrue(self.stopped(self.call()))
        self.assertEqual(self.remote_file(TMP, "new.txt"), "x")
        self.assertIn("state=stopped reason=signal", self.status())
        self.assertTrue(self.stopped(self.call()), "a follow-up is stopped while the signal stands")
        self.signal("continue")
        self.assertIsNone(self.call())

    def test_the_ceiling_holds_whatever_the_signal_says(self):
        self.signal("continue")
        for _ in range(3):
            self.assertIsNone(self.call(every=100, most=3))
        self.write("late.txt", "x\n")
        self.assertTrue(self.stopped(self.call(every=100, most=3)))
        self.assertTrue(self.stopped(self.call(every=100, most=3)))
        self.assertEqual(self.remote_file(TMP, "late.txt"), "x")
        self.assertIn("reason=ceiling", self.status())

    def test_the_count_survives_a_new_machine(self):
        for _ in range(3):
            self.call(most=3)
        self.state = f"{self.tmp.name}/fresh"
        self.assertTrue(self.stopped(self.call(most=3)))

    def test_it_pushes_only_the_temporary_ref(self):
        git(self.work, "checkout", "-q", "main")
        before = git(self.origin, "rev-parse", "main")
        self.write("new.txt", "x\n")
        for _ in range(3):
            self.call()
        self.assertEqual(git(self.origin, "rev-parse", "main"), before)
        self.assertEqual(self.pushed(), [TMP, "main"])

    def test_secrets_are_not_pushed_to_the_public_repository(self):
        self.write(".env", "A=1\n")
        self.write("key.txt", "-----BEGIN " + "PRIVATE KEY-----\n")
        self.write("ok.txt", "x\n")
        for _ in range(3):
            self.call()
        names = git(self.origin, "ls-tree", "--name-only", TMP).split()
        self.assertEqual(sorted(names), ["a.txt", "ok.txt"])
        self.assertIn("skipped=2", self.status())

    def test_the_status_counts_tokens_and_names_only_the_tool(self):
        path = self.transcript()
        for _ in range(3):
            self.call(tool="mcp__private-server__lookup", transcript=path)
        line = self.status()
        for want in ("tokens_in=111 ", "tokens_out=222 ", "cache_read=333 ", "cache_write=444 ", "last=mcp "):
            self.assertIn(want, line + " ")
        self.assertNotIn("SECRET", line)
        self.assertNotIn("private", line)

    def test_a_silent_session_still_beats_and_says_nothing_to_the_model(self):
        self.assertIsNone(self.call(event="SessionStart", transcript=self.transcript(), beats=2))
        for _ in range(100):
            if git(self.origin, "branch", "--list", "claude/tmp-*"):
                break
            time.sleep(0.1)
        time.sleep(1)
        self.assertIn("calls=0 ", self.status())
        self.assertIn("state=running", self.status())
        self.assertIn("tokens_out=222", self.status())
        self.assertEqual(git(self.origin, "rev-list", "--count", "main.." + TMP), "1")

    def test_a_hook_added_mid_session_starts_the_timer_at_the_first_call(self):
        self.assertIsNone(self.call(every=100, beats=1))
        for _ in range(100):
            if git(self.origin, "branch", "--list", "claude/tmp-*"):
                break
            time.sleep(0.1)
        self.assertIn("calls=1 ", self.status())

    def test_the_status_is_one_comment_on_the_task_issue_edited_in_place(self):
        for _ in range(9):
            self.call()
        comments = self.issue()["comments"]
        self.assertEqual(len(comments), 1)
        self.assertIn("<!-- ezc:abcd1234 -->", comments[0]["body"])
        self.assertIn("calls=9 ", comments[0]["body"])

    def test_without_the_api_the_work_is_still_saved_and_the_ceiling_holds(self):
        open(self.db + ".down", "w").close()
        self.write("new.txt", "x\n")
        for _ in range(3):
            self.assertIsNone(self.call(most=3))
        self.assertTrue(self.stopped(self.call(most=3)))
        self.assertEqual(self.remote_file(TMP, "new.txt"), "x")


if __name__ == "__main__":
    unittest.main()
