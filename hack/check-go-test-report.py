#!/usr/bin/env python3
"""Check a `go test -json` report against the metrics catalogue gate contract.

`go test` exits non-zero when a test fails, but it also exits zero when the
selection matched nothing, when a test was skipped, or when a package had no
tests. Item 11 requires pass/fail/skip/not-run to be distinguished, so the gate
reads the event stream instead of the process status.

The report is checked against an explicit manifest of directory and Namespace
subtests generated from the catalogue itself. A hard-coded count would pass a
run that silently dropped one entry; the manifest names the missing entry.
Exit status is 0 only when every expected top-level test and every expected
subtest ran and passed, no test or subtest was skipped or failed, and at least
one test event was observed.
"""

import argparse
import json
import sys


def load_manifest(path):
    try:
        with open(path, encoding="utf-8") as handle:
            manifest = json.load(handle)
    except (OSError, json.JSONDecodeError) as error:
        return None, f"cannot read subtest manifest {path}: {error}"
    if not isinstance(manifest, dict) or not manifest:
        return None, "subtest manifest must be a non-empty object"
    expected = {}
    for test, subtests in manifest.items():
        if not isinstance(test, str) or not test:
            return None, "subtest manifest has an invalid test name"
        if not isinstance(subtests, list) or not subtests:
            return None, f"subtest manifest for {test} lists no subtests"
        names = []
        for subtest in subtests:
            if not isinstance(subtest, str) or not subtest:
                return None, f"subtest manifest for {test} has an invalid subtest name"
            names.append(f"{test}/{subtest}")
        expected[test] = names
    return expected, None


def summarize(names, limit=20):
    names = sorted(names)
    if len(names) <= limit:
        return ", ".join(names)
    return ", ".join(names[:limit]) + f", ... (+{len(names) - limit} more)"


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("report")
    parser.add_argument("expected", nargs="+")
    parser.add_argument("--manifest", required=True, help="JSON manifest of expected subtests")
    arguments = parser.parse_args()

    manifest, manifest_error = load_manifest(arguments.manifest)
    if manifest_error is not None:
        print(f"metrics catalogue gate\n  FAIL: {manifest_error}")
        return 1

    started = {}
    passed = {}
    failed = {}
    skipped = {}
    output = {}
    failed_subtests = set()
    skipped_subtests = set()
    started_subtests = set()
    passed_subtests = set()
    subtests = {"passed": 0, "failed": 0, "skipped": 0}
    events = 0

    try:
        with open(arguments.report, encoding="utf-8") as handle:
            for line in handle:
                line = line.strip()
                if not line:
                    continue
                try:
                    event = json.loads(line)
                except json.JSONDecodeError:
                    continue
                events += 1
                action = event.get("Action")
                test = event.get("Test", "")
                if test and "/" in test:
                    if action == "run":
                        started_subtests.add(test)
                    elif action == "pass":
                        subtests["passed"] += 1
                        passed_subtests.add(test)
                    elif action == "fail":
                        subtests["failed"] += 1
                        failed_subtests.add(test)
                    elif action == "skip":
                        subtests["skipped"] += 1
                        skipped_subtests.add(test)
                elif test:
                    if action == "run":
                        started[test] = True
                    elif action == "pass":
                        passed[test] = True
                    elif action == "fail":
                        failed[test] = True
                    elif action == "skip":
                        skipped[test] = True
                if action == "output":
                    output[test] = output.get(test, "") + event.get("Output", "")
    except OSError as error:
        print(f"cannot read go test report: {error}", file=sys.stderr)
        return 1

    problems = []
    if events == 0:
        problems.append("the report contains no go test events")
    expected_tests = set(arguments.expected)
    for name in arguments.expected:
        if name in failed:
            problems.append(f"{name}: failed")
        elif name in skipped:
            problems.append(f"{name}: skipped")
        elif name not in passed:
            if name in started:
                problems.append(f"{name}: started but reported no result")
            else:
                problems.append(f"{name}: not run (test missing or selection matched nothing)")
    for name in sorted(skipped):
        if name not in expected_tests:
            problems.append(f"{name}: skipped")
    if skipped_subtests:
        problems.append(
            f"{len(skipped_subtests)} subtest(s) skipped: {summarize(skipped_subtests)}")
    if failed_subtests:
        problems.append(
            f"{len(failed_subtests)} subtest(s) failed: {summarize(failed_subtests)}")
    if subtests["passed"] + subtests["failed"] + subtests["skipped"] == 0:
        problems.append("no subtest ran; the catalogue was not traversed")
    for name in sorted(failed):
        if name not in expected_tests:
            problems.append(f"{name}: failed")
    for name in sorted(started_subtests):
        if name not in passed_subtests and name not in failed_subtests and name not in skipped_subtests:
            problems.append(f"{name}: started but reported no result")

    expected_subtests = []
    missing_subtests = []
    for test in sorted(manifest):
        if test not in expected_tests:
            problems.append(f"manifest names unexpected top-level test {test}")
        for full_name in manifest[test]:
            expected_subtests.append(full_name)
            if full_name in failed_subtests:
                continue
            if full_name in skipped_subtests:
                continue
            if full_name not in passed_subtests:
                missing_subtests.append(full_name)
    if missing_subtests:
        problems.append(
            f"{len(missing_subtests)} expected subtest(s) missing: {summarize(missing_subtests)}")

    print("metrics catalogue gate")
    print(f"  expected top-level tests: {len(arguments.expected)}")
    print(f"  passed: {len(passed)}")
    print(f"  failed: {len(failed)}")
    print(f"  skipped: {len(skipped)}")
    not_run = [name for name in arguments.expected if name not in passed]
    print(f"  not run: {len(not_run)}" + (f" {not_run}" if not_run else ""))
    print(f"  expected subtests: {len(expected_subtests)}")
    print(
        "  subtests: "
        f"{subtests['passed']} passed, {subtests['failed']} failed, "
        f"{subtests['skipped']} skipped, {len(missing_subtests)} missing"
    )
    if missing_subtests:
        print(f"  missing subtests: {summarize(missing_subtests, limit=50)}")
    if failed or failed_subtests:
        print("  failure output:")
        for name in sorted(set(failed) | failed_subtests):
            print(f"  --- {name} ---")
            text = output.get(name, "")
            lines = [line for line in text.splitlines() if line.strip()]
            for line in lines[-15:]:
                print(f"  {line}")
    for problem in problems:
        print(f"  FAIL: {problem}")
    if problems:
        return 1
    print("  OK: every expected test and subtest ran and passed, nothing was skipped")
    return 0


if __name__ == "__main__":
    sys.exit(main())
