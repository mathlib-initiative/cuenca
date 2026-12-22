import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from test_deployment import load

scale = load("scale_load", "tests/scale_load.py")

# A client that answers like cuenca-client: sessions open and close, a build
# writes its result file, and status names the head of its attempt.
FAKE_CLIENT = r'''#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
args = args[args.index("--token-file") + 2:]
if args[0] == "session":
    sys.exit(0)
if args[0] == "status":
    print(json.dumps({"controller": {"attempts": [{"machine": "head-2", "workers": ["w1"]}]}}))
    sys.exit(0)
result = args[args.index("--result-file") + 1]
state = "failed" if args[0] == "submit" else "succeeded"
json.dump({"state": state, "failure": "build" if state == "failed" else None, "start": "live",
           "queued_seconds": 3, "build_seconds": 40, "workers": 1}, open(result, "w"))
sys.exit(1 if state == "failed" else 0)
'''


class ScaleLoadTests(unittest.TestCase):
    def repo(self, root):
        repo = root / "repo"
        subprocess.run(["git", "init", "-q", str(repo)], check=True)
        (repo / "A.lean").write_text("def a := 1\n")
        subprocess.run(["git", "-C", str(repo), "add", "."], check=True)
        subprocess.run(["git", "-C", str(repo), "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "a"], check=True)
        client = root / "client"
        client.write_text(FAKE_CLIENT)
        client.chmod(0o755)
        return repo, subprocess.check_output(["git", "-C", str(repo), "rev-parse", "HEAD"], text=True).strip(), client

    def test_a_failing_user_leaves_an_error_record_and_closes_its_session(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo, base, client = self.repo(root)
            config = {"url": "http://127.0.0.1:1", "client": str(client), "project": "p", "repo": str(repo), "base": base,
                      "users": [{"name": "u1", "token_file": "t1"}], "edits": [{"file": "missing/B.lean", "target": "B"}],
                      "think_seconds": [0, 0]}
            evidence = root / "evidence"
            evidence.mkdir()
            scale.Load(config, evidence, 2, 1, 1).start()
            kinds = [json.loads(line)["kind"] for line in (evidence / "requests.jsonl").read_text().splitlines()]
            self.assertEqual(kinds, ["session_open", "session_close", "error"])
            self.assertEqual(scale.summarize(evidence / "requests.jsonl")["errors"], 1)

    def test_percentiles_use_the_nearest_rank(self):
        self.assertEqual(scale.percentile([2, 1], 50), 1)
        self.assertEqual(scale.percentile([1, 2, 3, 4], 90), 4)
        self.assertIsNone(scale.percentile([None], 50))

    def test_users_and_ci_builds_leave_one_record_each_and_a_summary(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            subprocess.run(["git", "init", "-q", str(repo)], check=True)
            (repo / "A.lean").write_text("def a := 1\n")
            subprocess.run(["git", "-C", str(repo), "add", "."], check=True)
            subprocess.run(["git", "-C", str(repo), "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "a"], check=True)
            base = subprocess.check_output(["git", "-C", str(repo), "rev-parse", "HEAD"], text=True).strip()
            client = root / "client"
            client.write_text(FAKE_CLIENT)
            client.chmod(0o755)
            config = {"url": "http://127.0.0.1:1", "client": str(client), "project": "p", "repo": str(repo), "base": base,
                      "users": [{"name": "u1", "token_file": "t1"}, {"name": "u2", "token_file": "t2"}],
                      "edits": [{"file": "A.lean", "target": "A"}], "builds_per_session": 2, "think_seconds": [0, 0],
                      "ci": {"token_file": "ci", "interval_seconds": 1, "builds": [{"commit": base, "target": "A"}]}}
            evidence = root / "evidence"
            evidence.mkdir()
            scale.Load(config, evidence, 2, 2, 1).start()
            records = [json.loads(line) for line in (evidence / "requests.jsonl").read_text().splitlines()]
            patches = [r for r in records if r["kind"] == "patch"]
            self.assertTrue(patches and all(r["exit"] == 0 and r["head"] == "head-2" and r["start"] == "live" for r in patches))
            self.assertTrue(any(r["kind"] == "ci" and r["exit"] == 1 and r["failure"] == "build" for r in records))
            self.assertEqual({r["user"] for r in patches}, {"u1", "u2"})
            # The edit went into the user's own worktree, not into the repository.
            self.assertIn("Cuenca scale load", (evidence / "work" / "u1" / "A.lean").read_text())
            self.assertEqual((repo / "A.lean").read_text(), "def a := 1\n")
            summary = scale.summarize(evidence / "requests.jsonl")
            self.assertEqual(summary["heads"], {"head-2": summary["builds"]})
            self.assertEqual(summary["patch"]["build_seconds"][50], 40)
            self.assertGreaterEqual(summary["exit_codes"]["1"], 1)


if __name__ == "__main__":
    unittest.main()
