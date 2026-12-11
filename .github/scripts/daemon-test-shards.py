#!/usr/bin/env python3
"""Run the daemon's full Go suite in separate test processes on one machine."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor, as_completed
from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from time import monotonic

# The longest packages benefit from spreading their top-level tests across
# workers. Every subtest stays with its parent.
SHARDS_PER_PACKAGE = {
    "cmd/clickvibe-daemon": 8,
    "internal/github": 3,
    "internal/runner": 18,
}

# The daemon launches every managed agent with a TMPDIR of about 103 bytes
# below its state directory. A test that builds a Unix socket path from
# t.TempDir() passes under a short TMPDIR and fails under that one, so the
# shards run beneath a directory of at least the same length.
MANAGED_TMPDIR_BYTES = 103


def managed_tmpdir(scratch):
    digits = "1409385137"
    while True:
        path = scratch / "state" / "agent-tmp" / "octo__demo" / "issue-1" / f"issue-1-{digits}" / "task"
        if len(str(path)) >= MANAGED_TMPDIR_BYTES:
            path.mkdir(parents=True)
            return path
        digits += "0"


@dataclass(frozen=True)
class Shard:
    package: str
    directory: Path
    binary: Path
    tests: tuple[str, ...]


def discover_shards(module, binaries, workers):
    packages = subprocess.check_output(
        [
            "go", "list", "-f",
            '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}\t{{.Dir}}{{end}}',
            "./...",
        ],
        cwd=module, text=True,
    )
    package_info = [line.split("\t") for line in packages.splitlines() if line]
    if not package_info:
        raise RuntimeError("go list found no daemon test packages")

    def inspect(info):
        package, directory = info
        directory = Path(directory)
        binary = binaries / (package.rsplit("/", 1)[-1] + ".test")
        listing = subprocess.check_output(
            [binary, "-test.list", "."], cwd=directory, text=True,
        )
        tests = [line for line in listing.splitlines()
                 if re.fullmatch(r"(?:Test|Fuzz|Example)\w*", line)]
        if len(set(tests)) != len(tests):
            raise RuntimeError(f"{package} lists duplicate top-level tests")

        count = SHARDS_PER_PACKAGE.get(directory.relative_to(module).as_posix(), 1)
        groups = [tests[index::count] for index in range(count)]
        return [Shard(package, directory, binary, tuple(group))
                for group in groups if group or not tests]

    with ThreadPoolExecutor(max_workers=workers) as executor:
        # Start the split packages first to keep longer tests off the tail.
        split = []
        whole = []
        for group in executor.map(inspect, package_info):
            (split if len(group) > 1 else whole).append(group)
    return [shard for group in split + whole for shard in group]


def run_shards(shards, test2json, tmpdir, workers):
    def run(shard):
        pattern = "^(" + "|".join(map(re.escape, shard.tests)) + ")$"
        if not shard.tests:
            pattern = "^$"
        command = [
            test2json, "-p", shard.package, shard.binary,
            "-test.v=test2json", "-test.count=1", "-test.timeout=10m",
            "-test.paniconexit0", "-test.run", pattern,
        ]
        result = subprocess.run(
            command, cwd=shard.directory,
            env={**os.environ, "GOMAXPROCS": "2", "TMPDIR": str(tmpdir)},
            text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        )

        try:
            events = [json.loads(line) for line in result.stdout.splitlines()]
        except json.JSONDecodeError as error:
            print(result.stdout, end="")
            raise RuntimeError(f"{shard.package} produced invalid test output") from error
        outcomes = [
            event for event in events
            if event.get("Test") and event["Action"] in {"pass", "skip", "fail"}
        ]
        completed = Counter(event["Test"] for event in outcomes if "/" not in event["Test"])
        expected = Counter(shard.tests)
        failed = any(event["Action"] == "fail" for event in events)
        if result.returncode or failed or completed != expected:
            print(f"Failed shard in {shard.package}")
            print("Missing:", list((expected - completed).elements()))
            print("Unexpected:", list((completed - expected).elements()))
            for event in events:
                if event.get("Output"):
                    print(event["Output"], end="")
            raise RuntimeError(f"{shard.package} did not complete its shard")
        return outcomes

    with ThreadPoolExecutor(max_workers=workers) as executor:
        futures = [executor.submit(run, shard) for shard in shards]
        return [event for future in as_completed(futures) for event in future.result()]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--workers", type=int, default=12)
    parser.add_argument("--results", type=Path)
    parser.add_argument("--fixture", type=Path)
    args = parser.parse_args()
    repository = Path(__file__).resolve().parents[2]
    module = repository / "apps" / "daemon"

    with tempfile.TemporaryDirectory(prefix="daemon-ci-") as temp:
        scratch = Path(temp)
        binaries = scratch / "bin"
        binaries.mkdir()
        test2json = scratch / "test2json"
        compile_started = monotonic()
        with ThreadPoolExecutor(max_workers=2) as preparation:
            tool = preparation.submit(
                subprocess.run, ["go", "build", "-o", test2json, "cmd/test2json"],
                cwd=module, check=True,
            )
            if args.fixture:
                fixture = preparation.submit(
                    subprocess.run, ["go", "build", "-o", args.fixture, "./cmd/clickvibe-daemon"],
                    cwd=module, check=True,
                )
            # The workflow runs the full go vet job alongside this build.
            subprocess.run(["go", "test", "-vet=off", "-c", "-o", f"{binaries}/", "./..."],
                           cwd=module, check=True)
            shards = discover_shards(module, binaries, args.workers)
            tool.result()
            if args.fixture:
                fixture.result()
                os.environ["CLICKVIBE_TEST_DAEMON"] = str(args.fixture.resolve())
        print(f"Built test binaries and fixtures in {monotonic() - compile_started:.2f}s", flush=True)
        tmpdir = managed_tmpdir(scratch)
        test_started = monotonic()
        outcomes = run_shards(shards, test2json, tmpdir, args.workers)
        print(f"Ran test shards in {monotonic() - test_started:.2f}s "
              f"under a {len(str(tmpdir))}-byte TMPDIR", flush=True)

    if args.results:
        args.results.write_text(json.dumps(outcomes) + "\n")
    counts = Counter(event["Action"] for event in outcomes)
    packages = len({shard.package for shard in shards})
    top_level = sum(len(shard.tests) for shard in shards)
    print(f"{packages} packages, {len(shards)} shards, {top_level} top-level tests, "
          f"{counts['pass']} passed, {counts['skip']} skipped including subtests")


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, subprocess.SubprocessError, OSError, ValueError) as error:
        sys.exit(str(error))
