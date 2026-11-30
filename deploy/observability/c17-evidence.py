#!/usr/bin/env python3
import argparse
from datetime import datetime, timezone
import json
import math
import os
from pathlib import Path
import sys
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import urlopen


SIBLING_CONTRACT = Path(__file__).resolve().with_name("c17-telemetry-contract.json")
REPOSITORY_CONTRACT = (
    Path(__file__).resolve().parents[2]
    / "docs/plan/assets/work-r0a-ops-2026-10-25/telemetry-contract.json"
)
DEFAULT_CONTRACT = (
    SIBLING_CONTRACT if SIBLING_CONTRACT.is_file() else REPOSITORY_CONTRACT
)


def parse_time(value):
    parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if parsed.tzinfo is None:
        raise ValueError("timestamps must include a timezone")
    return parsed.astimezone(timezone.utc)


def format_time(value):
    return value.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")


def parse_duration(value):
    units = {"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800, "y": 31536000}
    total = 0
    number = ""
    for char in value:
        if char.isdigit():
            number += char
            continue
        if char not in units or not number:
            raise ValueError(f"invalid Prometheus duration: {value}")
        total += int(number) * units[char]
        number = ""
    if number or total <= 0:
        raise ValueError(f"invalid Prometheus duration: {value}")
    return total


def ratio_query(numerator, denominator, window):
    total = f"sum by (org_id) (increase({denominator}[{window}]))"
    positive = f"sum by (org_id) (increase({numerator}[{window}]))"
    return f"(({positive}) or (0 * {total})) / {total}"


def load_specs(contract_path, source_jobs=None):
    contract = json.loads(Path(contract_path).read_text(encoding="utf-8"))
    definitions = {
        "control_api_availability": (
            ratio_query(
                'work_api_requests_total{route!="/healthz",status_class!="5xx"}',
                'work_api_requests_total{route!="/healthz"}',
                "30d",
            ),
            "work-api",
            100,
            ">=",
        ),
        "submit_accept_p95_ms": (
            "histogram_quantile(0.95, sum by (org_id, le) (rate(work_api_request_duration_seconds_bucket"
            '{route="/work/v1/tasks",method="POST"}[7d]))) * 1000',
            "work-api",
            1,
            "<=",
        ),
        "status_visible_p95_ms": (
            "histogram_quantile(0.95, sum by (org_id, le) (rate(work_status_visible_seconds_bucket[7d]))) * 1000",
            None,
            1,
            "<=",
        ),
        "first_screen_p95_ms": (
            "histogram_quantile(0.95, sum by (org_id, le) (rate(work_first_screen_seconds_bucket"
            '{device_class="pilot_ref",network_class="pilot_ref"}[7d]))) * 1000',
            None,
            1,
            "<=",
        ),
        "ttft_p95_ms": (
            "histogram_quantile(0.95, sum by (org_id, le) (rate(work_model_ttft_seconds_bucket[7d]))) * 1000",
            "work-egress",
            1,
            "<=",
        ),
        "outbox_lag_p95_s": (
            "histogram_quantile(0.95, sum by (org_id, le) (rate(work_outbox_lag_seconds_bucket[7d])))",
            "work-relay",
            1,
            "<=",
        ),
        "unknown_age_p95_min": (
            "(histogram_quantile(0.95, sum by (org_id, le) (rate(work_unknown_operation_age_minutes_bucket[7d]))) >= 0) "
            'or (0 * sum by (org_id) (increase(work_unknown_operation_age_minutes_bucket{le="+Inf"}[7d])))',
            "work-api",
            1,
            "<=",
        ),
        "quota_reconciliation_diff_tokens": (
            "max_over_time((max by (org_id) (abs(work_quota_reconciliation_diff_tokens)))[1d:5m])",
            None,
            1,
            "<=",
        ),
        "technical_success_rate": (
            ratio_query(
                'work_runs_total{stage="terminal",outcome="succeeded"}',
                'work_runs_total{stage="terminal",outcome=~"succeeded|failed"}',
                "7d",
            ),
            None,
            100,
            ">=",
        ),
        "acceptance_rate": (
            ratio_query(
                'work_task_events_total{event="accepted"}',
                'work_task_events_total{event="created"}',
                "7d",
            ),
            None,
            100,
            None,
        ),
        "sse_resync_rate": (
            ratio_query(
                'work_sse_events_total{kind="resync_required"}',
                'work_sse_events_total{kind=~"delivered|resync_required"}',
                "7d",
            ),
            "work-api",
            100,
            None,
        ),
        "provider_error_rate": (
            ratio_query(
                'work_provider_requests_total{status_class=~"4xx|5xx"}',
                "work_provider_requests_total",
                "7d",
            ),
            "work-egress",
            100,
            None,
        ),
    }
    specs = []
    seen = set()
    for metric in contract["slos"]:
        metric_id = metric["id"]
        if metric_id in seen:
            raise ValueError(f"duplicate SLO id: {metric_id}")
        seen.add(metric_id)
        if metric_id not in definitions:
            raise ValueError(f"no evidence query defined for SLO: {metric_id}")
        query, source_job, multiplier, comparison = definitions[metric_id]
        duration = parse_duration(metric["window"])
        if duration > 30 * 86400:
            raise ValueError(f"SLO window exceeds C17 retention: {metric_id}")
        specs.append(
            {
                "id": metric_id,
                "title": metric["title"],
                "window": metric["window"],
                "window_seconds": duration,
                "target": metric["target"],
                "unit": metric["unit"],
                "track_only": metric["track_only"],
                "query": query,
                "source_job": source_job,
                "multiplier": multiplier,
                "comparison": comparison,
            }
        )
    if len(specs) != 12:
        raise ValueError(f"expected 12 SLOs, found {len(specs)}")
    if source_jobs is not None:
        if not isinstance(source_jobs, dict) or set(source_jobs) != seen:
            raise ValueError(
                "source job map must name exactly the 12 contracted SLO ids"
            )
        for spec in specs:
            job = source_jobs[spec["id"]]
            if not isinstance(job, str) or not job.strip():
                raise ValueError(
                    f"source job for {spec['id']} must be a non-empty string"
                )
            spec["source_job"] = job.strip()
    return specs


class Prometheus:
    def __init__(self, base_url, timeout):
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout

    def get(self, path, params=None):
        url = self.base_url + path
        if params:
            url += "?" + urlencode(params)
        try:
            with urlopen(url, timeout=self.timeout) as response:
                return response.read().decode("utf-8")
        except HTTPError as error:
            detail = error.read().decode("utf-8", errors="replace")[:1000]
            raise RuntimeError(
                f"Prometheus {path} returned HTTP {error.code}: {detail}"
            ) from error
        except URLError as error:
            raise RuntimeError(
                f"Prometheus {path} is unreachable: {error.reason}"
            ) from error

    def query(self, expression, at):
        payload = json.loads(
            self.get("/api/v1/query", {"query": expression, "time": format_time(at)})
        )
        if payload.get("status") != "success":
            raise RuntimeError(
                f"Prometheus query failed: {payload.get('error', 'unknown error')}"
            )
        result = payload.get("data", {}).get("result")
        if not isinstance(result, list):
            raise RuntimeError("Prometheus query did not return a vector")
        samples = []
        for item in result:
            value = item.get("value")
            if not isinstance(value, list) or len(value) != 2:
                raise RuntimeError("Prometheus returned a malformed sample")
            try:
                number = float(value[1])
            except (TypeError, ValueError) as error:
                raise RuntimeError(
                    "Prometheus returned a non-numeric sample"
                ) from error
            if not math.isfinite(number):
                raise RuntimeError("Prometheus returned a non-finite sample")
            samples.append({"labels": item.get("metric", {}), "value": number})
        samples.sort(key=lambda sample: json.dumps(sample["labels"], sort_keys=True))
        return samples

    def ready(self):
        return "Prometheus Server is Ready" in self.get("/-/ready")

    def retention_seconds(self):
        payload = json.loads(self.get("/api/v1/status/flags"))
        if payload.get("status") != "success":
            raise RuntimeError("Prometheus flags query failed")
        value = payload.get("data", {}).get("storage.tsdb.retention.time")
        if not isinstance(value, str):
            raise RuntimeError("Prometheus did not report storage.tsdb.retention.time")
        return parse_duration(value), value


def coverage_for(prometheus, spec, end, scrape_interval, minimum):
    if spec["source_job"] is None:
        return None
    duration = spec["window_seconds"]
    resolution = f"{scrape_interval:g}s"
    expression = (
        f'min by (job) (count_over_time((up{{job="{spec["source_job"]}"}} == 1)'
        f"[{spec['window']}:{resolution}]))"
    )
    samples = prometheus.query(expression, end)
    if not samples:
        return {
            "job": spec["source_job"],
            "samples": 0,
            "expected": 0,
            "ratio": 0,
            "sufficient": False,
        }
    count = max(0, int(samples[0]["value"]))
    expected = max(1, int(duration / scrape_interval))
    ratio = count / expected
    return {
        "job": spec["source_job"],
        "samples": count,
        "expected": expected,
        "ratio": ratio,
        "sufficient": ratio >= minimum,
    }


def evaluate_metric(
    prometheus, spec, end, expected_orgs, scrape_interval, minimum_coverage
):
    result = {
        "id": spec["id"],
        "title": spec["title"],
        "window": spec["window"],
        "target": spec["target"],
        "unit": spec["unit"],
        "track_only": spec["track_only"],
        "query": spec["query"],
        "source_job": spec["source_job"],
        "coverage": None,
        "expected_orgs": sorted(expected_orgs),
        "actual_orgs": [],
        "samples": [],
        "status": "not_measured",
    }
    if spec["source_job"] is None:
        result["reason"] = "source_job_unmapped"
        return result
    coverage = coverage_for(prometheus, spec, end, scrape_interval, minimum_coverage)
    result["coverage"] = coverage
    if not coverage["sufficient"]:
        result["reason"] = "insufficient_scrape_coverage"
        return result
    samples = prometheus.query(spec["query"], end)
    result["samples"] = samples
    actual_orgs = {sample["labels"].get("org_id") for sample in samples}
    result["actual_orgs"] = sorted(
        actual_orgs, key=lambda value: "" if value is None else value
    )
    if not samples:
        result["reason"] = "no_samples_or_zero_denominator"
        return result
    if actual_orgs != expected_orgs:
        result["reason"] = "org_roster_mismatch"
        return result
    if spec["track_only"] or spec["target"] is None or spec["comparison"] is None:
        result["status"] = "met"
        result["reason"] = "track_only_observed"
        return result
    values = [sample["value"] * spec["multiplier"] for sample in samples]
    passed = (
        all(value >= spec["target"] for value in values)
        if spec["comparison"] == ">="
        else all(value <= spec["target"] for value in values)
    )
    result["status"] = "met" if passed else "missed"
    result["reason"] = "target_met" if passed else "target_missed"
    return result


def parse_expected_orgs(value):
    orgs = [item.strip() for item in value.split(",") if item.strip()]
    if not orgs or len(set(orgs)) != len(orgs):
        raise ValueError(
            "expected org roster must be non-empty and contain no duplicates"
        )
    return set(orgs)


def collect(args):
    start = parse_time(args.window_start)
    end = parse_time(args.window_end)
    if end <= start:
        raise ValueError("window end must be after window start")
    if end > datetime.now(timezone.utc):
        raise ValueError("C17 evidence requires a completed observation window")
    if (end - start).total_seconds() != 30 * 86400:
        raise ValueError("C17 evidence requires exactly a 30-day observation window")
    if args.scrape_interval <= 0 or not 0 < args.min_scrape_coverage <= 1:
        raise ValueError("invalid scrape interval or coverage threshold")
    expected_orgs = parse_expected_orgs(args.expected_orgs)
    source_jobs = getattr(args, "source_jobs", None)
    if isinstance(source_jobs, str):
        source_jobs = json.loads(Path(source_jobs).read_text(encoding="utf-8"))
    specs = load_specs(args.contract, source_jobs)
    prometheus = Prometheus(args.prometheus_url, args.timeout)
    if not prometheus.ready():
        raise RuntimeError("Prometheus is not ready")
    retention_seconds, retention = prometheus.retention_seconds()
    if retention_seconds < 30 * 86400:
        raise RuntimeError(
            f"Prometheus retention {retention} is shorter than the C17 window"
        )
    metrics = [
        evaluate_metric(
            prometheus,
            spec,
            end,
            expected_orgs,
            args.scrape_interval,
            args.min_scrape_coverage,
        )
        for spec in specs
    ]
    measured = sum(metric["status"] != "not_measured" for metric in metrics)
    missed = sum(metric["status"] == "missed" for metric in metrics)
    verdict = (
        "incomplete" if measured != len(metrics) else ("fail" if missed else "pass")
    )
    return {
        "schema_version": 1,
        "generated_at": format_time(datetime.now(timezone.utc)),
        "observation_window": {"start": format_time(start), "end": format_time(end)},
        "expected_orgs": sorted(expected_orgs),
        "prometheus": {
            "url": args.prometheus_url,
            "retention": retention,
            "scrape_interval_seconds": args.scrape_interval,
            "minimum_scrape_coverage": args.min_scrape_coverage,
        },
        "metric_count": len(metrics),
        "measured_count": measured,
        "not_measured_count": len(metrics) - measured,
        "missed_count": missed,
        "verdict": verdict,
        "metrics": metrics,
    }


def write_output(path, report):
    text = json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
    if path == "-":
        sys.stdout.write(text)
        return
    destination = Path(path)
    destination.parent.mkdir(parents=True, exist_ok=True)
    temporary = destination.with_name(destination.name + ".tmp")
    temporary.write_text(text, encoding="utf-8")
    os.replace(temporary, destination)


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Collect read-only C17 SLO evidence from Prometheus"
    )
    parser.add_argument("--prometheus-url", default="http://127.0.0.1:19090")
    parser.add_argument("--contract", default=str(DEFAULT_CONTRACT))
    parser.add_argument(
        "--expected-orgs",
        required=True,
        help="comma-separated exact C17 organization roster",
    )
    parser.add_argument(
        "--source-jobs",
        help="JSON file mapping every SLO id to its Prometheus scrape job",
    )
    parser.add_argument("--window-start", required=True)
    parser.add_argument("--window-end", required=True)
    parser.add_argument("--scrape-interval", type=float, default=15)
    parser.add_argument("--min-scrape-coverage", type=float, default=0.99)
    parser.add_argument("--timeout", type=float, default=15)
    parser.add_argument("--output", default="-")
    args = parser.parse_args(argv)
    try:
        report = collect(args)
    except (OSError, ValueError, RuntimeError, json.JSONDecodeError) as error:
        report = {
            "schema_version": 1,
            "generated_at": format_time(datetime.now(timezone.utc)),
            "verdict": "error",
            "error": str(error),
        }
        write_output(args.output, report)
        print(f"c17-evidence: {error}", file=sys.stderr)
        return 2
    write_output(args.output, report)
    print(
        f"C17_EVIDENCE_VERDICT={report['verdict']} "
        f"measured={report['measured_count']}/{report['metric_count']} "
        f"missed={report['missed_count']}",
        file=sys.stderr,
    )
    return 0 if report["verdict"] == "pass" else 1


if __name__ == "__main__":
    raise SystemExit(main())
