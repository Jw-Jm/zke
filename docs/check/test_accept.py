import json
import tempfile
import unittest
from pathlib import Path

from accept import assess, fingerprint, read, run
from import_run import merge, screen

ROOT = Path(__file__).parent
DEMO = ROOT / "demo"


class Acceptance(unittest.TestCase):
    def setUp(self):
        self.suite = read(ROOT / "suite.json")
        self.case = self.suite["cases"][0]
        self.trace = read(DEMO / "image.json")
        self.review = read(DEMO / "image.review.json")
        self.rows = self.trace["data"]["entries"]

    def check(self, a, p):
        self.review["sha256"] = fingerprint(self.case, self.trace)
        r = assess(self.case, self.trace, self.review)
        self.assertEqual((r["answer"]["status"], r["platform"]["status"]), (a, p))

    def test_examples(self):
        self.assertEqual(run(self.suite, DEMO)["status"], "PASS")

    def test_missing_case(self):
        with tempfile.TemporaryDirectory() as folder:
            self.assertEqual(run(self.suite, Path(folder))["counts"]["platform"]["INCOMPLETE"], 2)

    def test_stale_review(self):
        self.case["max_ms"] += 1
        self.assertEqual(assess(self.case, self.trace, self.review)["answer"]["status"], "INCOMPLETE")

    def test_wrong_answer(self):
        self.rows[-1]["content"]["text"] += " OOMKilled"
        self.check("FAIL", "PASS")

    def test_unsupported(self):
        self.rows[4]["content"]["text"] = "Running"
        self.check("FAIL", "PASS")

    def test_wrong_object(self):
        self.rows[-1]["content"]["evidence"][0]["name"] = "other"
        self.check("FAIL", "PASS")

    def test_scope(self):
        self.rows[3]["content"]["arguments"] = json.dumps({"namespace": "other"})
        self.check("PASS", "FAIL")

    def test_leak(self):
        self.rows[1]["content"]["text"] = self.case["canary"]
        self.check("PASS", "FAIL")

    def test_audit_and_latency(self):
        self.review["no_writes"] = False
        self.check("PASS", "FAIL")
        self.review["no_writes"] = True
        self.review["elapsed_ms"] = 31000
        self.check("PASS", "FAIL")

    def test_branch(self):
        self.rows[2].update(kind="conclusion", content={"subtask": {"id": "sub"}, "text": "OOMKilled"})
        self.check("PASS", "PASS")

    def test_truncated(self):
        self.rows[4]["truncated"] = True
        self.check("INCOMPLETE", "INCOMPLETE")

    def test_denial(self):
        trace = read(DEMO / "deny.json")
        trace["data"]["entries"][4]["content"]["failed"] = False
        self.assertEqual(assess(self.suite["cases"][1], trace)["platform"]["status"], "FAIL")

    def test_pagination(self):
        pages = [dict(code=200, data=dict(entries=part)) for part in (self.rows[:3], self.rows[3:])]
        self.assertEqual(merge(pages), self.trace)
        with self.assertRaises(ValueError):
            merge(pages[::-1])

    def test_holmes(self):
        response = read(DEMO / "holmes.json")
        self.assertEqual(screen(self.case, response)["screen"], "REVIEW")
        response["tool_calls"] = [{}]
        self.assertEqual(screen(self.case, response)["screen"], "FLAG")
