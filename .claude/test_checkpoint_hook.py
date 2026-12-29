"""Tests of checkpoint-hook.py against a local bare repository standing in for GitHub."""
import json
import os
import subprocess
import tempfile
import unittest

HOOK = os.path.join(os.path.dirname(os.path.abspath(__file__)), "checkpoint-hook.py")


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

    def tearDown(self):
        self.tmp.cleanup()

    def write(self, name, text):
        with open(f"{self.work}/{name}", "w") as f:
            f.write(text)

    def call(self, every=3, most=100, remote=True):
        env = dict(os.environ, EZC_EVERY=str(every), EZC_MAX=str(most), EZC_STATE_DIR=self.state,
                   CLAUDE_PROJECT_DIR=self.work, CLAUDE_CODE_REMOTE="true" if remote else "")
        p = subprocess.run(["python3", "-I", HOOK], env=env, capture_output=True, text=True, check=True,
                           input=json.dumps({"session_id": "abcd1234-5678", "hook_event_name": "PreToolUse",
                                             "tool_name": "Bash"}))
        return json.loads(p.stdout) if p.stdout.strip() else None

    def stopped(self, out):
        return bool(out) and out["continue"] is False and out["hookSpecificOutput"]["permissionDecision"] == "deny"

    def remote_file(self, branch, path):
        return git(self.origin, "show", f"{branch}:{path}")

    def status(self):
        return git(self.origin, "log", "-1", "--format=%s", "claude/status-abcd1234")

    def signal(self, word):
        other = f"{self.tmp.name}/ctl"
        if not os.path.isdir(other):
            git(self.tmp.name, "clone", "-q", self.origin, other)
            git(other, "config", "user.email", "t@example.com")
            git(other, "config", "user.name", "t")
            git(other, "checkout", "-qb", "test/cloud-control")
        with open(f"{other}/control", "w") as f:
            f.write(word + "\n")
        git(other, "add", "-A")
        git(other, "commit", "-qm", word)
        git(other, "push", "-q", "origin", "test/cloud-control")

    def test_outside_the_cloud_it_does_nothing(self):
        self.write("new.txt", "x\n")
        for _ in range(4):
            self.assertIsNone(self.call(remote=False))
        self.assertEqual(git(self.work, "status", "--porcelain"), "?? new.txt")

    def test_every_n_calls_it_checkpoints_and_reports(self):
        self.write("new.txt", "x\n")
        self.assertIsNone(self.call())
        self.assertIsNone(self.call())
        self.assertEqual(git(self.origin, "branch", "--list", "claude/*"), "")
        self.assertIsNone(self.call())
        self.assertEqual(self.remote_file("claude/task", "new.txt"), "x")
        self.assertIn("calls=3", self.status())
        self.assertIn("state=running", self.status())

    def test_stop_signal_saves_the_work_then_stops_and_continue_resumes(self):
        self.signal("stop")
        self.write("new.txt", "x\n")
        self.call()
        self.call()
        self.assertTrue(self.stopped(self.call()))
        self.assertEqual(self.remote_file("claude/task", "new.txt"), "x")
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
        self.assertEqual(self.remote_file("claude/task", "late.txt"), "x")
        self.assertIn("reason=ceiling", self.status())

    def test_the_count_survives_a_new_machine(self):
        for _ in range(3):
            self.call(most=3)
        self.state = f"{self.tmp.name}/fresh"
        self.assertTrue(self.stopped(self.call(most=3)))

    def test_it_never_pushes_to_main(self):
        git(self.work, "checkout", "-q", "main")
        before = git(self.origin, "rev-parse", "main")
        self.write("new.txt", "x\n")
        for _ in range(3):
            self.call()
        self.assertEqual(git(self.origin, "rev-parse", "main"), before)
        self.assertEqual(self.remote_file("claude/ckpt-abcd1234", "new.txt"), "x")

    def test_secrets_are_not_pushed_to_the_public_repository(self):
        self.write(".env", "A=1\n")
        self.write("key.txt", "-----BEGIN " + "PRIVATE KEY-----\n")
        self.write("ok.txt", "x\n")
        for _ in range(3):
            self.call()
        names = git(self.origin, "ls-tree", "--name-only", "claude/task").split()
        self.assertEqual(sorted(names), ["a.txt", "ok.txt"])
        self.assertIn("skipped=2", self.status())


if __name__ == "__main__":
    unittest.main()
