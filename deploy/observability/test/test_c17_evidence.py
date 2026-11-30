import importlib.util
import json
from pathlib import Path
import re
import shutil
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace
from urllib.parse import parse_qs, urlparse


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "c17-evidence.py"
CONTRACT = (
    ROOT.parents[1] / "docs/plan/assets/work-r0a-ops-2026-10-25/telemetry-contract.json"
)
SPEC = importlib.util.spec_from_file_location("c17_evidence", SCRIPT)
EVIDENCE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(EVIDENCE)


class FakePrometheusHandler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def send_json(self, payload, status=200):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        parsed = urlparse(self.path)
        if parsed.path == "/-/ready":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"Prometheus Server is Ready.\n")
            return
        if parsed.path == "/api/v1/status/flags":
            self.send_json(
                {
                    "status": "success",
                    "data": {"storage.tsdb.retention.time": self.server.retention},
                }
            )
            return
        if parsed.path != "/api/v1/query":
            self.send_json({"status": "error", "error": "unexpected path"}, 404)
            return
        expression = parse_qs(parsed.query)["query"][0]
        if self.server.query_error:
            self.send_json({"status": "error", "error": "injected query failure"})
            return
        if "count_over_time(" in expression and "up" in expression:
            match = re.search(r'job="([^"]+)"', expression)
            duration_match = re.search(r"\[(\d+)d(?::[^\]]+)?\]", expression)
            job = match.group(1)
            duration = int(duration_match.group(1)) * 86400
            expected = max(1, int(duration / 15))
            ratio = self.server.coverage_ratio
            if isinstance(ratio, dict):
                ratio = ratio.get(job, 0)
            count = int(expected * ratio)
            self.send_json(
                {
                    "status": "success",
                    "data": {
                        "resultType": "vector",
                        "result": [
                            {
                                "metric": {"job": job},
                                "value": [0, str(count)],
                            }
                        ],
                    },
                }
            )
            return
        for metric in self.server.specs:
            if expression != metric["query"]:
                continue
            if metric["id"] in self.server.missing:
                result = []
            else:
                result = [
                    {
                        "metric": {"org_id": "org_test"},
                        "value": [0, str(self.server.values[metric["id"]])],
                    }
                ]
            self.send_json(
                {
                    "status": "success",
                    "data": {"resultType": "vector", "result": result},
                }
            )
            return
        self.send_json({"status": "error", "error": f"unexpected query: {expression}"})


class C17EvidenceTests(unittest.TestCase):
    def setUp(self):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), FakePrometheusHandler)
        self.server.specs = EVIDENCE.load_specs(CONTRACT)
        self.server.values = {
            "control_api_availability": 0.9995,
            "submit_accept_p95_ms": 250,
            "status_visible_p95_ms": 1000,
            "first_screen_p95_ms": 1000,
            "ttft_p95_ms": 5000,
            "outbox_lag_p95_s": 10,
            "unknown_age_p95_min": 5,
            "quota_reconciliation_diff_tokens": 0,
            "technical_success_rate": 0.99,
            "acceptance_rate": 0.9,
            "sse_resync_rate": 0.01,
            "provider_error_rate": 0.01,
        }
        self.server.missing = set()
        self.server.coverage_ratio = 1
        self.server.retention = "30d"
        self.server.query_error = False
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.args = SimpleNamespace(
            prometheus_url=f"http://127.0.0.1:{self.server.server_port}",
            contract=str(CONTRACT),
            expected_orgs="org_test",
            source_jobs={
                metric["id"]: metric["source_job"] or "work-api"
                for metric in self.server.specs
            },
            window_start="2026-01-01T00:00:00Z",
            window_end="2026-01-31T00:00:00Z",
            scrape_interval=15,
            min_scrape_coverage=0.99,
            timeout=5,
        )

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()

    def test_complete_window_measures_all_twelve_slos(self):
        report = EVIDENCE.collect(self.args)
        self.assertEqual(report["verdict"], "pass")
        self.assertEqual(report["measured_count"], 12)
        self.assertEqual(report["not_measured_count"], 0)
        self.assertEqual(report["missed_count"], 0)
        self.assertEqual(len(report["metrics"]), 12)

    def test_missing_series_and_zero_denominator_are_not_measured(self):
        self.server.missing.update({"provider_error_rate", "acceptance_rate"})
        report = EVIDENCE.collect(self.args)
        self.assertEqual(report["verdict"], "incomplete")
        self.assertEqual(report["measured_count"], 10)
        by_id = {metric["id"]: metric for metric in report["metrics"]}
        for metric_id in ("provider_error_rate", "acceptance_rate"):
            self.assertEqual(by_id[metric_id]["status"], "not_measured")
            self.assertEqual(
                by_id[metric_id]["reason"], "no_samples_or_zero_denominator"
            )

    def test_target_miss_is_a_failed_but_measured_window(self):
        self.server.values["control_api_availability"] = 0.998
        report = EVIDENCE.collect(self.args)
        self.assertEqual(report["verdict"], "fail")
        self.assertEqual(report["measured_count"], 12)
        self.assertEqual(report["missed_count"], 1)
        metric = next(
            item
            for item in report["metrics"]
            if item["id"] == "control_api_availability"
        )
        self.assertEqual(metric["status"], "missed")

    def test_scrape_coverage_gap_invalidates_affected_metrics(self):
        self.server.coverage_ratio = {
            "work-api": 1,
            "work-egress": 0.5,
            "work-relay": 1,
        }
        report = EVIDENCE.collect(self.args)
        self.assertEqual(report["verdict"], "incomplete")
        by_id = {metric["id"]: metric for metric in report["metrics"]}
        for metric_id in ("ttft_p95_ms", "provider_error_rate"):
            self.assertEqual(by_id[metric_id]["status"], "not_measured")
            self.assertEqual(by_id[metric_id]["reason"], "insufficient_scrape_coverage")
        self.assertEqual(by_id["outbox_lag_p95_s"]["status"], "met")
        self.assertEqual(by_id["submit_accept_p95_ms"]["status"], "met")

    def test_active_window_and_short_retention_fail_closed(self):
        self.args.window_end = "2999-01-31T00:00:00Z"
        with self.assertRaisesRegex(ValueError, "completed observation window"):
            EVIDENCE.collect(self.args)
        self.args.window_end = "2026-01-31T00:00:00Z"
        self.server.retention = "7d"
        with self.assertRaisesRegex(RuntimeError, "shorter than the C17 window"):
            EVIDENCE.collect(self.args)

    def test_ratio_queries_do_not_mask_zero_denominators(self):
        for metric in self.server.specs:
            if metric["id"] in {
                "control_api_availability",
                "technical_success_rate",
                "acceptance_rate",
                "sse_resync_rate",
                "provider_error_rate",
            }:
                self.assertNotIn("clamp_min", metric["query"])
                self.assertIn("or (0 *", metric["query"])

    def test_non_finite_sample_aborts_the_evidence_collection(self):
        self.server.values["control_api_availability"] = float("nan")
        with self.assertRaisesRegex(RuntimeError, "non-finite"):
            EVIDENCE.collect(self.args)

    def test_missing_expected_org_cannot_hide_behind_passing_orgs(self):
        self.args.expected_orgs = "org_test,org_missing"
        report = EVIDENCE.collect(self.args)
        self.assertEqual(report["verdict"], "incomplete")
        self.assertEqual(report["measured_count"], 0)
        for metric in report["metrics"]:
            self.assertEqual(metric["status"], "not_measured")
            self.assertEqual(metric["reason"], "org_roster_mismatch")
            self.assertEqual(metric["actual_orgs"], ["org_test"])

    def test_unmapped_sources_stay_unmeasured_and_partial_maps_are_refused(self):
        self.args.source_jobs = None
        report = EVIDENCE.collect(self.args)
        self.assertEqual(report["measured_count"], 7)
        by_id = {metric["id"]: metric for metric in report["metrics"]}
        self.assertEqual(
            by_id["status_visible_p95_ms"]["reason"], "source_job_unmapped"
        )
        self.args.source_jobs = {
            metric["id"]: metric["source_job"] or "work-api"
            for metric in self.server.specs
        }
        self.args.source_jobs.pop("status_visible_p95_ms")
        with self.assertRaisesRegex(ValueError, "exactly the 12"):
            EVIDENCE.collect(self.args)

    def test_window_must_be_exactly_thirty_days(self):
        self.args.window_end = "2026-01-30T00:00:00Z"
        with self.assertRaisesRegex(ValueError, "exactly a 30-day"):
            EVIDENCE.collect(self.args)

    def test_prometheus_query_error_is_not_evidence(self):
        self.server.query_error = True
        with self.assertRaisesRegex(RuntimeError, "injected query failure"):
            EVIDENCE.collect(self.args)

    def test_unknown_age_query_defines_zero_observation_as_zero(self):
        metric = next(
            item for item in self.server.specs if item["id"] == "unknown_age_p95_min"
        )
        self.assertIn(
            'work_unknown_operation_age_minutes_bucket{le="+Inf"}', metric["query"]
        )
        self.assertIn(">= 0", metric["query"])
        self.assertIn("or (0 *", metric["query"])

    def test_packaged_script_uses_its_sibling_contract(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            shutil.copyfile(SCRIPT, root / SCRIPT.name)
            shutil.copyfile(CONTRACT, root / "c17-telemetry-contract.json")
            spec = importlib.util.spec_from_file_location(
                "packaged_c17_evidence", root / SCRIPT.name
            )
            module = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(module)
            self.assertEqual(
                module.DEFAULT_CONTRACT, root / "c17-telemetry-contract.json"
            )
            self.assertEqual(len(module.load_specs(module.DEFAULT_CONTRACT)), 12)

    def test_cli_writes_evidence_before_returning_nonzero(self):
        self.server.missing.add("provider_error_rate")
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / "evidence.json"
            argv = [
                "--prometheus-url",
                self.args.prometheus_url,
                "--contract",
                self.args.contract,
                "--expected-orgs",
                self.args.expected_orgs,
                "--window-start",
                self.args.window_start,
                "--window-end",
                self.args.window_end,
                "--output",
                str(output),
            ]
            self.assertEqual(EVIDENCE.main(argv), 1)
            report = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(report["verdict"], "incomplete")
            self.assertFalse(output.with_name(output.name + ".tmp").exists())


if __name__ == "__main__":
    unittest.main()
