#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.15"
# dependencies = []
# ///
"""Time Gradle and Smie on two clean checkouts of the same application. Edits source files and restores them."""
import argparse
import json
from pathlib import Path
import re
import statistics
import subprocess
import time

BLOCK_FUNCTION = re.compile(r"^    (?:override )?fun \w+\([^()]*\)(?:: [\w<>?, ]+)? \{\n", re.M)


def timed(command, directory):
    started = time.perf_counter()
    result = subprocess.run(command, cwd=directory, capture_output=True, text=True)
    if result.returncode:
        raise SystemExit(f"{' '.join(command)} failed in {directory}\n{(result.stdout + result.stderr)[-3000:]}")
    return time.perf_counter() - started


def body_edit(text, number):
    match = BLOCK_FUNCTION.search(text)
    return text[:match.end()] + f"        check(System.nanoTime() != {number}L)\n" + text[match.end():]


def api_edit(text, number):
    return text + f"\nfun smieBenchmark{number}(): Int = {number % 1000000}\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tool", choices=("gradle", "smie"))
    parser.add_argument("checkout", type=Path)
    parser.add_argument("--smie", default="smie")
    parser.add_argument("--gradlew", default="./gradlew")
    parser.add_argument("--body", type=Path, nargs="*", default=[], help="files to edit inside a function")
    parser.add_argument("--api", type=Path, nargs="*", default=[], help="files to add a public function to")
    parser.add_argument("--check", action="store_true")
    parser.add_argument("--full", action="store_true", help="also rebuild everything without a cache")
    parser.add_argument("--rounds", type=int, default=3)
    args = parser.parse_args()
    gradle = [args.gradlew, "--offline", "-q", "--console=plain"]
    package = [*gradle, ":web-app:bootJar"] if args.tool == "gradle" else [args.smie, "dist"]
    check = [*gradle, "check"] if args.tool == "gradle" else [args.smie, "check"]
    dev = [*gradle, ":web-app:writeDevLaunch"] if args.tool == "gradle" else [args.smie, "dev-launch"]
    results = {}

    def measure(name, command, before=lambda _: None):
        times = []
        for number in range(args.rounds):
            before(number)
            times.append(timed(command, args.checkout))
        results[name] = round(statistics.median(times), 2)

    timed(package, args.checkout)
    timed(dev, args.checkout)
    measure("no change", dev)
    for kind, files, edit in (("body", args.body, body_edit), ("api", args.api, api_edit)):
        for file in files:
            path = args.checkout / file
            original = path.read_text()
            try:
                stamp = time.time_ns()
                path.write_text(edit(original, stamp - 1))
                timed(dev, args.checkout)  # the first edit only prepares incremental compilation
                measure(f"{kind} edit {file.name}", dev, lambda n: path.write_text(edit(original, stamp + n)))
                if file == args.body[0] and kind == "body":
                    results[f"body edit {file.name}, packaged"] = round(timed(package, args.checkout), 2)
            finally:
                path.write_text(original)
    if args.check:
        timed(check, args.checkout)
        measure("check, no change", check)
    if args.full:
        full = [*package, "--rerun-tasks", "--no-build-cache"] if args.tool == "gradle" else [*package, "--no-cache"]
        results["everything, no cache"] = round(timed(full, args.checkout), 2)
    print(json.dumps(results, indent=2))


if __name__ == "__main__":
    main()
