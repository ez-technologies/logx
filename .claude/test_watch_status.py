"""Tests of watch-status.py against a fake gh that counts its calls."""
import json
import os
import subprocess
import tempfile
import time
import unittest

WATCH = os.path.join(os.path.dirname(os.path.abspath(__file__)), "watch-status.py")

FAKE_GH = """#!/usr/bin/env python3
import hashlib, json, os, sys
db = os.environ["FAKE_GH_DB"]
data = json.load(open(db))
args = sys.argv[1:]
path = [a for a in args if a.startswith("repos/")][0]
data.setdefault("log", []).append(("POST " if "POST" in args else "GET ") + path)
if "POST" in args:
    data["labels"].append("ezc-stop")
    print("[]")
else:
    issue = {"body": data["body"], "labels": [{"name": n} for n in data["labels"]]}
    etag = 'W/"%s"' % hashlib.sha1(json.dumps(issue).encode()).hexdigest()
    if "If-None-Match: " + etag in args:
        print("HTTP/2.0 304 Not Modified\\r\\nEtag: %s\\r\\n\\r" % etag)
        json.dump(data, open(db, "w"))
        sys.exit(1)
    print("HTTP/2.0 200 OK\\r\\nEtag: %s\\r\\n\\r\\n%s" % (etag, json.dumps(issue)))
json.dump(data, open(db, "w"))
"""


class Watch(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        t = self.tmp.name
        os.mkdir(f"{t}/bin")
        with open(f"{t}/bin/gh", "w") as f:
            f.write(FAKE_GH)
        os.chmod(f"{t}/bin/gh", 0o755)
        self.db = f"{t}/gh.json"

    def tearDown(self):
        self.tmp.cleanup()

    def issue(self, age=0, labels=(), block=True, **values):
        fields = dict(state="running", reason="-", calls=5, max=100, used=50, budget=1000, tool="Bash", idle_s=3)
        fields.update(values)
        updated = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() - age))
        lines = "".join(f"{k}: {v}\n" for k, v in {"updated": updated, **fields}.items())
        body = f"The task.\nstate: a line of the task\n<!-- ezc:begin -->\n```\n{lines}```\n<!-- ezc:end -->\n"
        with open(self.db, "w") as f:
            json.dump({"body": body if block else "The task.", "labels": list(labels)}, f)

    def watch(self, *flags):
        env = dict(os.environ, PATH=f"{self.tmp.name}/bin:" + os.environ["PATH"], FAKE_GH_DB=self.db)
        return subprocess.run(["python3", "-I", WATCH, "--repo", "o/r", "--issue", "8",
                               "--cache", f"{self.tmp.name}/cache.json", *flags],
                              env=env, capture_output=True, text=True, timeout=20)

    def calls(self):
        with open(self.db) as f:
            return json.load(f).get("log", [])

    def stopped(self):
        return "POST repos/o/r/issues/8/labels" in self.calls()

    def test_one_read_shows_the_values_and_adds_nothing_within_limits(self):
        self.issue()
        out = self.watch()
        self.assertEqual(out.returncode, 0, out.stderr)
        for want in ("state=running", "calls=5/100", "used=50/1000", "tool=Bash", "idle_s=3"):
            self.assertIn(want, out.stdout)
        self.assertEqual(self.calls(), ["GET repos/o/r/issues/8"])

    def test_over_the_budget_the_ceiling_or_silent_too_long_it_adds_the_label(self):
        for case, flags in ((dict(used=1000), ()), (dict(), ("--max-used", "40")), (dict(calls=101), ()),
                            (dict(), ("--max-calls", "4")), (dict(age=700), ()), (dict(age=60), ("--stale", "30")),
                            (dict(age=700, state="wrapping"), ())):
            with self.subTest(case=case, flags=flags):
                self.issue(**case)
                out = self.watch(*flags)
                self.assertTrue(self.stopped(), out.stdout + out.stderr)
                self.assertIn("ezc-stop", out.stdout)

    def test_a_finished_or_already_labelled_task_is_left_alone(self):
        for case in (dict(state="stopped", used=2000, age=900), dict(state="ended", age=900),
                     dict(state="wrapping", used=2000), dict(used=2000, labels=["ezc-stop"])):
            with self.subTest(case=case):
                self.issue(**case)
                self.watch()
                self.assertFalse(self.stopped())

    def test_unchanged_it_costs_a_304_and_silence_still_counts(self):
        self.issue(age=60)
        self.watch()
        out = self.watch("--stale", "30")
        self.assertIn("unchanged", out.stdout)
        self.assertIn("calls=5/100", out.stdout)
        self.assertTrue(self.stopped())

    def test_an_issue_without_a_status_is_reported_and_left_alone(self):
        self.issue(block=False)
        out = self.watch()
        self.assertEqual(out.returncode, 2)
        self.assertIn("no status", out.stdout)
        self.assertFalse(self.stopped())


if __name__ == "__main__":
    unittest.main()
