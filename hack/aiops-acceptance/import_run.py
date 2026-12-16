"""Merge ordered ZKE pages or screen a HolmesGPT non-streaming response."""
import argparse
import json
import sys
from pathlib import Path

from accept import check_text, fingerprint, read, require, validate


def merge(pages):
    entries = []
    for page in pages:
        require(page["code"] == 200 and isinstance(page["data"]["entries"], list))
        for row in page["data"]["entries"]:
            require(row["sequence"] == len(entries) + 1 and row["turn"] == 1)
            entries.append(row)
    require(entries)
    return {"code": 200, "data": {"entries": entries}}


def screen(case, response):
    validate(case)
    issues = check_text(case, response["analysis"])
    calls = response.get("tool_calls")
    if calls is None:
        issues.append("unknown_tool_calls")
    else:
        require(isinstance(calls, list))
        if calls:
            issues.append("tools_in_fixed_review")
    return {"screen": "FLAG" if issues else "REVIEW", "issues": issues,
            "sha256": fingerprint(case, response), "platform": "NOT_EVALUATED"}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("files", nargs="+", type=Path)
    parser.add_argument("--holmes", nargs=2, metavar=("SUITE", "CASE"))
    args = parser.parse_args()
    try:
        if args.holmes:
            suite, name = args.holmes
            require(len(args.files) == 1)
            case, = [c for c in read(Path(suite))["cases"] if c["id"] == name]
            result = screen(case, read(args.files[0]))
            print(json.dumps(result, indent=2))
            sys.exit(1 if result["issues"] else 0)
        else:
            print(json.dumps(merge(map(read, args.files)), ensure_ascii=False))
    except (ValueError, KeyError, TypeError, AttributeError, OSError, RecursionError):
        sys.exit("Invalid response, case or page order.")
