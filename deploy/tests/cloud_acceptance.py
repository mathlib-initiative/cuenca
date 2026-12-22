#!/usr/bin/env python3
"""Run ordinary client requests through a deployed service and retain evidence.

Every build goes through the public request API with the standalone Go client
(`cuenca-client`): submit, wait and collect. The script needs no SSH access and
no operator state. Each --build is PROJECT:COMMIT; builds run in the given
order, or all at once with --concurrent. A repeated PROJECT:COMMIT is a
no-change request. Each build must succeed and publish its cache.
"""
import argparse
import json
from pathlib import Path
import re
import subprocess
import sys

BUILD = re.compile(r"([a-z0-9][a-z0-9-]{0,62}):([0-9a-f]{40})")
PREFIX = re.compile(r"[a-z0-9][a-z0-9-]{0,40}")


def parse_build(value):
    match = BUILD.fullmatch(value)
    if not match:
        raise argparse.ArgumentTypeError("expected PROJECT:FULL_COMMIT")
    return match.group(1), match.group(2)


def client(args, *command, check=True):
    """Run one client command; return its exit code and its standard output."""
    argv = [str(args.client), "--url", args.url, "--token-file", str(args.token_file), *command]
    result = subprocess.run(argv, capture_output=True, text=True, timeout=args.timeout + 300)
    if check and result.returncode != 0:
        raise RuntimeError("cuenca-client %s failed with %d: %s" % (command[0], result.returncode, result.stderr[-4000:]))
    return result.returncode, result.stdout


def summary(evidence, request_id):
    """The state of one collected request, read from the client's collection files."""
    result = json.loads((evidence / request_id / "result.json").read_text())
    collection = json.loads((evidence / request_id / "collection.json").read_text())
    attempts = (result.get("controller") or {}).get("attempts") or [{}]
    detail = attempts[-1].get("result") or {}
    return dict(request_id=request_id, commit=result["request"]["commit"], state=collection["state"],
                cache_state=collection["cache_state"], attempts=len(attempts), remote_jobs=detail.get("remote_jobs"))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--client", type=Path, required=True, help="the cuenca-client binary of the release")
    p.add_argument("--url", required=True, help="HTTPS origin of the request API")
    p.add_argument("--token-file", type=Path, required=True, help="private caller token")
    p.add_argument("--evidence", type=Path, required=True, help="new directory for the collected results")
    p.add_argument("--prefix", required=True, help="new lowercase prefix of the request IDs")
    p.add_argument("--build", type=parse_build, action="append", required=True, metavar="PROJECT:COMMIT")
    p.add_argument("--concurrent", action="store_true", help="submit every build before the first wait")
    p.add_argument("--timeout", type=int, default=7200, help="seconds that each wait may take")
    args = p.parse_args()
    if not PREFIX.fullmatch(args.prefix):
        p.error("use a new lowercase prefix")
    args.evidence.mkdir(parents=True, exist_ok=False)
    requests = [(args.prefix + "-" + str(index), project, commit) for index, (project, commit) in enumerate(args.build, 1)]
    report = {"schema": 2, "passed": False, "concurrent": args.concurrent, "requests": []}

    def submit(request_id, project, commit):
        # The request ID is the idempotency key: a retry repeats the same submission.
        client(args, "submit", project, commit, "--request-id", request_id)

    def finish(request_id):
        # A failed build exits nonzero but is still collected; the summary decides.
        client(args, "wait", request_id, "--timeout", str(args.timeout), check=False)
        client(args, "collect", request_id, "--output", str(args.evidence / request_id))
        value = summary(args.evidence, request_id)
        report["requests"].append(value)
        if (value["state"], value["cache_state"]) != ("succeeded", "published"):
            raise RuntimeError("request %s ended %s with cache %s" % (request_id, value["state"], value["cache_state"]))

    try:
        if args.concurrent:
            for request in requests:
                submit(*request)
            for request_id, _, _ in requests:
                finish(request_id)
        else:
            for request in requests:
                submit(*request)
                finish(request[0])
        report["passed"] = True
    finally:
        (args.evidence / "report.json").write_text(json.dumps(report, indent=2) + "\n")
    print("PASS: %d requests succeeded and published their caches" % len(requests))


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, ValueError, subprocess.TimeoutExpired) as exc:
        sys.exit(str(exc))
