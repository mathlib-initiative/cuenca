#!/usr/bin/env python3
"""Run a load of simulated users and CI builds against a test service; keep one record per request.

Each user is a principal with the patches permission and its own token file
(docs/users/local-changes.md, "Agent tokens"). A user opens a build session, then repeats:
change one file of its checkout, build a patch of it with a Lake target in the
session, wait a random think time. After builds_per_session builds it closes the
session and opens a new one. A CI stream submits commit builds with a static
token at a fixed interval. Every build goes through the standalone client.

The configuration is a JSON file:

    {
      "url": "https://cuenca.test.example",
      "client": "/path/to/cuenca-client",
      "project": "tauceti",
      "repo": "/path/to/a/clone/of/the/project",
      "base": "FULL_COMMIT",
      "users": [{"name": "u01", "token_file": "/path/u01-token"}],
      "edits": [{"file": "TauCeti/Some/Module.lean", "target": "TauCeti.Some.Other"}],
      "builds_per_session": 4,
      "think_seconds": [20, 60],
      "ci": {"token_file": "/path/ci-token", "interval_seconds": 60,
             "builds": [{"commit": "FULL_COMMIT", "target": "TauCeti.Some.Module"}]}
    }

An edit appends a declaration to its file, so the target compiles the file and
what imports it. The repo gets one sparse Git worktree per user under the evidence
directory. The records go to EVIDENCE/requests.jsonl as each build ends, and a
summary to EVIDENCE/summary.json at the end. The script never retries a build:
an exit other than 0 is a result to count.
"""
import argparse
import json
import math
import random
import subprocess
import sys
import threading
import time
from pathlib import Path

RESULT_FIELDS = ("state", "failure", "reason", "retryable", "start", "start_miss", "workers", "remote_jobs",
                 "queued_seconds", "build_seconds", "session")


class Load:
    def __init__(self, config, evidence, duration, users, seed):
        self.config = config
        # Git resolves a relative worktree path against the repository; keep every path absolute.
        self.evidence = Path(evidence).resolve()
        self.deadline = time.monotonic() + duration
        self.users = config["users"][:users]
        self.seed = seed
        self.lock = threading.Lock()
        self.records = (evidence / "requests.jsonl").open("a")
        # Request and session names must be new on the service across runs.
        self.run = time.strftime("%Y%m%d%H%M%S")

    def client(self, token_file, *args, timeout=None):
        argv = [self.config["client"], "--url", self.config["url"], "--token-file", str(token_file), *args]
        return subprocess.run(argv, capture_output=True, text=True, timeout=timeout)

    def record(self, value):
        with self.lock:
            self.records.write(json.dumps(value, sort_keys=True) + "\n")
            self.records.flush()

    def build(self, kind, user, token_file, request_id, args):
        """Run one build to its end; record its exit code, its result and its placement."""
        result_file = self.evidence / "results" / (request_id + ".json")
        submitted = time.time()
        done = self.client(token_file, *args, "--request-id", request_id, "--follow", "--quiet",
                           "--result-file", str(result_file))
        value = {"kind": kind, "user": user, "request_id": request_id, "exit": done.returncode,
                 "submitted": submitted, "ended": time.time(), "stderr": done.stderr[-600:]}
        try:
            result = json.loads(result_file.read_text())
            value.update({k: result.get(k) for k in RESULT_FIELDS})
        except (OSError, ValueError):
            pass
        status = self.client(token_file, "status", request_id)
        try:
            attempts = json.loads(status.stdout)["controller"]["attempts"]
            value["head"] = attempts[-1].get("machine") if attempts else None
            value["worker_hosts"] = (attempts[-1].get("workers") or []) if attempts else []
            value["attempts"] = len(attempts)
        except (ValueError, KeyError, TypeError):
            pass
        self.record(value)
        return done.returncode

    def worktree(self, user):
        """The user's own checkout. It holds only the files that the edits change (a sparse
        checkout): Git leaves the other files out of the patch, as unchanged files."""
        path = self.evidence / "work" / user
        if not path.exists():
            git = ["git", "-C", self.config["repo"]]
            subprocess.run(git + ["worktree", "add", "-q", "--no-checkout", "--detach", str(path), self.config["base"]], check=True)
            files = sorted({"/" + e["file"] for e in self.config["edits"]})
            subprocess.run(["git", "-C", str(path), "sparse-checkout", "set", "--no-cone", *files], check=True)
            subprocess.run(["git", "-C", str(path), "checkout", "-q", "--detach", self.config["base"]], check=True)
        return path

    def user(self, user, index):
        """One user's loop. An exception ends the user with an error record; its open session closes."""
        name, token = user["name"], user["token_file"]
        try:
            self.user_loop(name, token, random.Random(self.seed * 1000 + index))
        except Exception as error:  # noqa: BLE001 - the record keeps what ended the user
            self.record({"kind": "error", "user": name, "at": time.time(), "error": repr(error)[:600]})

    def user_loop(self, name, token, rng):
        work = self.worktree(name)
        sessions = 0
        while time.monotonic() < self.deadline:
            sessions += 1
            session = f"{name}-{self.run}-{sessions}"
            opened = self.client(token, "session", "open", self.config["project"], session)
            self.record({"kind": "session_open", "user": name, "session": session, "exit": opened.returncode,
                         "at": time.time(), "stderr": opened.stderr[-300:]})
            if opened.returncode != 0:
                time.sleep(30)
                continue
            try:
                for n in range(1, self.config.get("builds_per_session", 4) + 1):
                    if time.monotonic() >= self.deadline:
                        break
                    edit = rng.choice(self.config["edits"])
                    # Each edit starts from the base: the patch holds only this edit.
                    subprocess.run(["git", "-C", str(work), "checkout", "-q", "--detach", "-f", self.config["base"]], check=True)
                    with (work / edit["file"]).open("a") as f:
                        f.write(f"\n-- Cuenca scale load {session} {n}.\nexample : True := trivial\n")
                    self.build("patch", name, token, f"{session}-{n}",
                               ["submit-patch", self.config["project"], "--repo", str(work), "--base", self.config["base"],
                                "--session", session, "--target", edit["target"]])
                    low, high = self.config.get("think_seconds", [20, 60])
                    time.sleep(rng.uniform(low, high))
            finally:
                closed = self.client(token, "session", "close", session)
                self.record({"kind": "session_close", "user": name, "session": session, "exit": closed.returncode,
                             "at": time.time(), "stderr": closed.stderr[-300:]})

    def ci(self):
        ci = self.config.get("ci")
        if not ci:
            return
        threads, n = [], 0
        while time.monotonic() < self.deadline:
            n += 1
            build = ci["builds"][(n - 1) % len(ci["builds"])]
            request = f"ci-{self.run}-{n}"
            args = ["submit", self.config["project"], build["commit"]] + (["--target", build["target"]] if build.get("target") else [])
            t = threading.Thread(target=self.build, args=("ci", "ci", ci["token_file"], request, args), daemon=True)
            t.start()
            threads.append(t)
            time.sleep(ci.get("interval_seconds", 60))
        for t in threads:
            t.join()

    def start(self):
        (self.evidence / "results").mkdir(parents=True, exist_ok=True)
        threads = [threading.Thread(target=self.user, args=(u, i), daemon=True) for i, u in enumerate(self.users)]
        threads.append(threading.Thread(target=self.ci, daemon=True))
        stagger = random.Random(self.seed)
        for t in threads:
            t.start()
            time.sleep(stagger.uniform(0, 2))
        for t in threads:
            t.join()
        self.records.close()


def percentile(values, p):
    values = sorted(v for v in values if v is not None)
    if not values:
        return None
    # The nearest rank: the smallest value with at least p % of the values at or below it.
    return values[max(0, math.ceil(p * len(values) / 100) - 1)]


def summarize(path):
    """Counts and percentiles of the records in requests.jsonl."""
    records = [json.loads(line) for line in path.read_text().splitlines() if line.strip()] if path.exists() else []
    builds = [r for r in records if r["kind"] in ("patch", "ci")]
    summary = {"builds": len(builds), "errors": sum(r["kind"] == "error" for r in records), "sessions_opened": sum(r["kind"] == "session_open" and r["exit"] == 0 for r in records),
               "session_open_failures": sum(r["kind"] == "session_open" and r["exit"] != 0 for r in records),
               "exit_codes": {}, "starts": {}, "heads": {}, "failures": {}}
    for r in builds:
        for key, value in (("exit_codes", r["exit"]), ("starts", r.get("start")), ("heads", r.get("head")),
                           ("failures", r.get("failure"))):
            if value is not None:
                summary[key][str(value)] = summary[key].get(str(value), 0) + 1
    for kind in ("patch", "ci"):
        some = [r for r in builds if r["kind"] == kind]
        summary[kind] = {"count": len(some)}
        for field in ("queued_seconds", "build_seconds"):
            summary[kind][field] = {p: percentile([r.get(field) for r in some], p) for p in (50, 90, 99)}
        summary[kind]["wall_seconds"] = {p: percentile([r["ended"] - r["submitted"] for r in some], p) for p in (50, 90, 99)}
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("config", type=Path)
    parser.add_argument("--evidence", type=Path, required=True, help="a new or existing evidence directory")
    parser.add_argument("--users", type=int, required=True, help="the number of users of the configuration to run")
    parser.add_argument("--duration", type=int, required=True, help="seconds; no build starts after it")
    parser.add_argument("--seed", type=int, default=1)
    parser.add_argument("--summarize", action="store_true", help="only summarize the evidence directory")
    args = parser.parse_args()
    args.evidence.mkdir(parents=True, exist_ok=True)
    if not args.summarize:
        config = json.loads(args.config.read_text())
        if args.users > len(config["users"]):
            sys.exit(f"the configuration has {len(config['users'])} users")
        Load(config, args.evidence, args.duration, args.users, args.seed).start()
    summary = summarize(args.evidence / "requests.jsonl")
    (args.evidence / "summary.json").write_text(json.dumps(summary, indent=2, sort_keys=True) + "\n")
    print(json.dumps(summary, indent=2, sort_keys=True))


if __name__ == "__main__":
    main()
