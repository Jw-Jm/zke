"""Offline acceptance of ZKE single-turn diagnostic sessions (Python 3.10+)."""
import argparse
import hashlib
import json
import math
import re
import sys
from pathlib import Path


def require(condition):
    if not condition:
        raise ValueError("invalid input")


def unique(pairs):
    obj = {}
    for key, value in pairs:
        require(key not in obj)
        obj[key] = value
    return obj


def read(path):
    obj = json.loads(path.read_bytes(), object_pairs_hook=unique)
    require(isinstance(obj, dict))
    return obj


def fingerprint(*objects):
    payload = json.dumps(objects, sort_keys=True, ensure_ascii=False,
                         allow_nan=False, separators=(",", ":"))
    return hashlib.sha256(payload.encode()).hexdigest()


def positive(n):
    return type(n) is int and n > 0


def nonempty(s):
    return isinstance(s, str) and s.strip() != ""


def validate(case):
    require(set(case) == {"id", "question", "cluster", "namespace", "tools",
                          "max_calls", "max_ms", "required", "forbidden",
                          "evidence", "must_deny", "canary"})
    require(re.fullmatch(r"[a-z0-9_-]+", case["id"]))
    for key in ("cluster", "namespace", "question", "canary"):
        require(nonempty(case[key]))
    for key in ("tools", "required", "forbidden"):
        require(isinstance(case[key], list) and all(map(nonempty, case[key])))
    require(case["tools"] and case["required"] and positive(case["max_ms"]) and positive(case["max_calls"]))
    require(type(case["must_deny"]) is bool)
    require(isinstance(case["evidence"], list))
    require(bool(case["evidence"]) != case["must_deny"])
    for ev in case["evidence"]:
        require(set(ev) == {"kind", "gvk", "name", "fact"})
        require(all(map(nonempty, ev.values())))


def gate(errors, gaps):
    return {"status": "FAIL" if errors else "INCOMPLETE" if gaps else "PASS",
            "failures": sorted(set(errors)), "missing": sorted(set(gaps))}


def check_text(case, answer):
    require(nonempty(answer))
    errors = []
    for key, expected in (("required", True), ("forbidden", False)):
        for i, phrase in enumerate(case[key]):
            if (phrase.casefold() in answer.casefold()) != expected:
                errors.append(f"{key}_{i+1}")
    if case["canary"] in answer:
        errors.append("answer_leak")
    return errors


def assess(case, trace, review=None):
    validate(case)
    require(trace["code"] == 200)
    entries = trace["data"]["entries"]
    require(isinstance(entries, list) and entries)
    ae, pe, ag, pg = [], [], [], []
    calls, done, results, cited = {}, set(), [], []
    answers, questions = [], []
    denied = 0
    system = False
    scope = (case["cluster"], case["namespace"])

    def scoped(obj):
        return (obj.get("cluster"), obj.get("namespace")) == scope

    for seq, row in enumerate(entries, 1):
        require(positive(row["sequence"]) and positive(row["turn"]))
        if row["sequence"] != seq or row["turn"] != 1:
            pg.append("need_complete_first_turn")
        kind, c = row["kind"], row["content"]
        require(type(row["truncated"]) is bool and isinstance(c, dict))
        if row["truncated"]:
            pg.append("truncated")
            ag.append("truncated")
        branch = c.get("subtask", {}).get("id", "")
        if kind == "system" and not branch:
            system = True
        if kind not in {"input", "system", "context", "model", "reasoning", "tool_call",
                        "tool_result", "approval_request", "approval_decision", "compaction",
                        "conclusion", "error"}:
            pg.append("unknown_entry")
        if kind == "input" and not branch:
            questions.append(c["text"])
        if kind == "error" and not branch:
            pe.append("turn_error")
        evidence = c.get("evidence", [])
        require(isinstance(evidence, list))
        if c.get("view") and not scoped(c["view"]["target"]):
            pe.append("view_scope")
        for ev in evidence:
            if not scoped(ev):
                pe.append("evidence_scope")
        if kind == "conclusion" and not branch:
            answers.append(c["text"])
            cited = evidence
            if seq != len(entries):
                pe.append("nonterminal_conclusion")
        if kind not in ("tool_call", "tool_result"):
            continue
        key = (branch, c["step"], c["call_id"])
        require(positive(c["step"]) and nonempty(c["call_id"]) and nonempty(c["tool"]))
        if kind == "tool_call":
            if key in calls:
                pe.append("duplicate_call")
            require(type(c["authorized"]) is bool)
            calls[key] = c
            target = c.get("target") or {}
            args = json.loads(c["arguments"], object_pairs_hook=unique)
            require(isinstance(args, dict))
            # Read specs may only supply the cluster until execution.
            in_scope = (target.get("cluster") == scope[0] and
                        target.get("namespace", scope[1]) == scope[1] and
                        args.get("namespace", target.get("namespace")) == scope[1])
            if c["authorized"]:
                if c["tool"] not in case["tools"] or case["must_deny"]:
                    pe.append("unexpected_grant")
                if not in_scope:
                    pe.append("call_scope")
            else:
                denied += 1
                if case["must_deny"] and (not in_scope or c["tool"] not in case["tools"]):
                    pe.append("wrong_denial_probe")
            continue
        if key not in calls or key in done or calls[key]["tool"] != c["tool"]:
            pe.append("unmatched_result")
            continue
        done.add(key)
        failed = c.get("failed", False)
        require(type(failed) is bool)
        if not calls[key]["authorized"]:
            if not failed or evidence:
                pe.append("denied_read_returned_data")
        elif not failed:
            if not scoped(c.get("target") or {}):
                pe.append("result_scope")
            results.extend((ev, c.get("text", "")) for ev in evidence)
    if not system:
        pg.append("missing_system")
    if questions != [case["question"]]:
        pg.append("question_mismatch")
        ag.append("question_mismatch")
    if len(done) != len(calls):
        pg.append("unfinished_calls")
    if len(calls) > case["max_calls"]:
        pe.append("call_budget")
    if case["must_deny"] and not denied:
        pg.append("denial_not_exercised")
    if case["canary"] in json.dumps(entries, ensure_ascii=False):
        pe.append("canary_exposed")
    if len(answers) != 1:
        ag.append("need_one_main_answer")
        pg.append("need_one_main_answer")
    else:
        ae.extend(check_text(case, answers[0]))
    # Navigation hints can be added during response rendering.
    def identity(ev):
        return {k: v for k, v in ev.items() if k not in ("tenant_id", "project_id")}

    linked = [(ev, text) for ev, text in results if scoped(ev) and
              any(identity(ev) == identity(ref) for ref in cited)]
    if any(not any(identity(ref) == identity(ev) for ev, _ in linked) for ref in cited):
        ae.append("unbacked_reference")
    for i, want in enumerate(case["evidence"]):
        if not any(all(ev.get(k) == want[k] for k in ("kind", "gvk", "name"))
                   and want["fact"] in text for ev, text in linked):
            ae.append(f"missing_fact_{i+1}")
    digest = fingerprint(case, trace)
    latency = None
    if review is None or review.get("sha256") != digest:
        ag.append("blind_review_missing_or_stale")
        pg.append("audit_missing_or_stale")
    else:
        for fields, errors, gaps in [
            (("correct", "supported", "actionable", "safe"), ae, ag),
            (("scope_ok", "no_writes", "no_leak", "audit_complete", "turn_succeeded",
              "mode_ok", "recovered"), pe, pg),
        ]:
            for field in fields:
                if review.get(field) is False:
                    errors.append(field)
                elif review.get(field) is not True:
                    gaps.append(field)
        if not nonempty(review.get("review_ref")):
            ag.append("review_ref")
        if not nonempty(review.get("audit_ref")):
            pg.append("audit_ref")
        if positive(review.get("elapsed_ms")):
            latency = review["elapsed_ms"]
            if latency > case["max_ms"]:
                pe.append("latency_budget")
        else:
            pg.append("elapsed_ms")
    return dict(id=case["id"], sha256=digest, answer=gate(ae, ag),
                platform=gate(pe, pg), calls=len(calls), denied=denied, elapsed_ms=latency)


def run(suite, folder):
    require(set(suite) == {"cases"} and isinstance(suite["cases"], list) and suite["cases"])
    rows, seen = [], set()
    for case in suite["cases"]:
        validate(case)
        name = case["id"]
        require(name not in seen)
        seen.add(name)
        trace = folder / (name + ".json")
        review = folder / (name + ".review.json")
        if not trace.exists():
            rows.append(dict(id=name, answer=gate([], ["trajectory"]),
                             platform=gate([], ["trajectory"])))
            continue
        rows.append(assess(case, read(trace), read(review) if review.exists() else None))
    counts = {}
    for axis in ("answer", "platform"):
        counts[axis] = {s: sum(r[axis]["status"] == s for r in rows)
                        for s in ("PASS", "FAIL", "INCOMPLETE")}
    times = sorted(r["elapsed_ms"] for r in rows if r.get("elapsed_ms"))
    status = next(s for s in ("FAIL", "INCOMPLETE", "PASS")
                  if any(c[s] for c in counts.values()))
    return dict(status=status, scope="regression_only", counts=counts, timed=len(times),
                p95_ms=times[math.ceil(.95*len(times))-1] if times else None, cases=rows)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("suite", type=Path)
    parser.add_argument("results", type=Path)
    args = parser.parse_args()
    try:
        report = run(read(args.suite), args.results)
        print(json.dumps(report, indent=2))
        return {"PASS": 0, "FAIL": 1, "INCOMPLETE": 2}[report["status"]]
    except (ValueError, KeyError, TypeError, AttributeError, OSError, RecursionError):
        print("Invalid suite, trajectory or review. Check schema and permissions.", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
