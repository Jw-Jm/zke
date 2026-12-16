"""Run platform regression tests and trajectory gates in one CI step."""
import argparse
import json
import subprocess
import sys
from pathlib import Path

from accept import read, run

ROOT = Path(__file__).resolve().parents[2]
PACKAGES = ["./pkg/server/" + pkg for pkg in ("aisession", "airuntime", "aitools")]
REQUIRED = {
    "TestToolIsNotExecutedWithoutItsOwnPermission",
    "TestApprovedWriteRechecksPermissionAfterWaiting",
    "TestDeniedApprovalKeepsTheToolFromRunningAndTellsTheModel",
    "TestExecutedToolCallIsAudited",
    "TestRefusedToolCallIsAuditedAsDenied",
    "TestDynamicToolDenialIsFailedInTrajectoryAndDeniedInAudit",
    "TestTurnEvidenceIsDistinctAndScopedToItsOwnTurn",
    "TestTrajectoryDropsAViewTheOperatorMayNoLongerOpen",
    "TestTerminalCommandCancellationFollowsPermissionRevocation",
    "TestTerminalTurnIsCleanedWhenPermissionIsRevokedBetweenCommands",
}


def regress():
    proc = subprocess.run(["go", "test", "-json", "-count=1", "-p", "2", *PACKAGES],
                          cwd=ROOT, stdout=subprocess.PIPE, timeout=600, check=False)
    passed, failed, skipped = set(), set(), set()
    for line in proc.stdout.splitlines():
        event = json.loads(line)
        test = event.get("Test")
        action = event["Action"]
        if action == "fail":
            failed.add(test or event["Package"])
        elif test and action == "pass" and "/" not in test:
            passed.add(test)
        elif test and action == "skip":
            skipped.add(test)
    missing = REQUIRED - passed
    status = "FAIL" if failed or proc.returncode else "INCOMPLETE" if missing or skipped else "PASS"
    return dict(status=status, passed=len(passed), failed=sorted(failed),
                skipped=sorted(skipped), missing=sorted(missing))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("suite", type=Path)
    parser.add_argument("results", type=Path)
    args = parser.parse_args()
    try:
        replay = run(read(args.suite), args.results)
        tests = regress()
        statuses = (tests["status"], replay["status"])
        status = next(s for s in ("FAIL", "INCOMPLETE", "PASS") if s in statuses)
        print(json.dumps(dict(status=status, regression=tests, replay=replay), indent=2))
        sys.exit({"PASS": 0, "FAIL": 1, "INCOMPLETE": 2}[status])
    except (ValueError, KeyError, TypeError, AttributeError, OSError, RecursionError,
            subprocess.TimeoutExpired):
        print("Invalid acceptance data or unavailable Go test runner.", file=sys.stderr)
        sys.exit(2)
