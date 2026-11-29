#!/usr/bin/env python3
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode
from urllib.request import urlopen

ROOT = Path(__file__).resolve().parents[1]
PROMETHEUS_IMAGE = "prom/prometheus:v2.54.1"
ALERTMANAGER_IMAGE = "prom/alertmanager:v0.28.1"
PORTS = (19090, 19092, 19093, 19094)


def run(*args, **kwargs):
    return subprocess.run(args, check=True, capture_output=True, text=True, **kwargs)


def wait_http(url, timeout=60):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with urlopen(url, timeout=1) as response:
                if response.status == 200:
                    return
        except OSError:
            pass
        time.sleep(0.25)
    raise RuntimeError(f"timed out waiting for {url}")


def query(expression):
    url = f"http://127.0.0.1:19090/api/v1/query?{urlencode({'query': expression})}"
    with urlopen(url, timeout=2) as response:
        body = json.load(response)
    if body.get("status") != "success" or not body.get("data", {}).get("result"):
        raise RuntimeError("Prometheus query returned no result")
    return body["data"]["result"][0]["value"][1]


def wait_query(expression, expected, timeout=60):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            if query(expression) == expected:
                return
        except (OSError, RuntimeError, ValueError):
            pass
        time.sleep(0.25)
    raise RuntimeError(f"timed out waiting for Prometheus query {expression}")


def webhook_status(path, status):
    if not path.exists():
        return False
    for line in path.read_text().splitlines():
        record = json.loads(line)
        for alert in record["alerts"]:
            if (
                alert.get("status") == status
                and alert.get("labels", {}).get("alertname")
                == "WorkObservabilityDemoFailure"
            ):
                return True
    return False


def wait_webhook(path, status, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if webhook_status(path, status):
            return
        time.sleep(0.25)
    raise RuntimeError(f"timed out waiting for webhook status {status}")


def main():
    run("docker", "version", "--format", "{{.Server.Version}}")
    for port in PORTS:
        with socket.socket() as sock:
            if sock.connect_ex(("127.0.0.1", port)) == 0:
                raise RuntimeError(f"required loopback port is already in use: {port}")

    suffix = os.urandom(4).hex()
    network = f"work-c17-e2e-{suffix}"
    prometheus = f"work-c17-prom-{suffix}"
    alertmanager = f"work-c17-am-{suffix}"
    processes = []
    containers = []
    with tempfile.TemporaryDirectory(prefix="work-c17-e2e-") as directory:
        temp = Path(directory)
        fail_file = temp / "fail"
        webhook_file = temp / "webhook.jsonl"
        prometheus_config = temp / "prometheus.yml"
        alertmanager_config = temp / "alertmanager.yml"
        prometheus_config.write_text(
            "global:\n"
            "  scrape_interval: 2s\n"
            "  scrape_timeout: 1s\n"
            "  evaluation_interval: 2s\n"
            "rule_files:\n"
            "  - /etc/prometheus/demo-rules.yaml\n"
            "alerting:\n"
            "  alertmanagers:\n"
            "    - static_configs:\n"
            "        - targets:\n"
            f"            - {alertmanager}:19093\n"
            "scrape_configs:\n"
            "  - job_name: work-demo\n"
            "    relabel_configs:\n"
            "      - target_label: instance\n"
            "        replacement: 127.0.0.1:19092\n"
            "    static_configs:\n"
            "      - targets:\n"
            "          - host.docker.internal:19092\n"
        )
        alertmanager_config.write_text(
            "route:\n"
            "  receiver: demo-discard\n"
            "  group_by: [alertname, org_id]\n"
            "  group_wait: 1s\n"
            "  group_interval: 5s\n"
            "  repeat_interval: 1m\n"
            "  routes:\n"
            "    - matchers:\n"
            '        - alertname="WorkObservabilityDemoFailure"\n'
            '        - alert_class="demo"\n'
            '        - org_id="demo"\n'
            "      receiver: demo-webhook\n"
            "      continue: false\n"
            "receivers:\n"
            "  - name: demo-webhook\n"
            "    webhook_configs:\n"
            "      - url: http://host.docker.internal:19094/alerts\n"
            "        send_resolved: true\n"
            "  - name: demo-discard\n"
        )
        try:
            run("docker", "network", "create", network)
            metrics_env = {
                **os.environ,
                "WORK_DEMO_METRICS_ADDR": "127.0.0.1:19092",
                "WORK_DEMO_FAIL_FILE": str(fail_file),
            }
            webhook_env = {
                **os.environ,
                "WORK_DEMO_WEBHOOK_ADDR": "127.0.0.1:19094",
                "WORK_WEBHOOK_DATA_FILE": str(webhook_file),
            }
            processes.append(
                subprocess.Popen(
                    [sys.executable, str(ROOT / "demo-metrics.py")],
                    env=metrics_env,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
            )
            processes.append(
                subprocess.Popen(
                    [sys.executable, str(ROOT / "demo-webhook.py")],
                    env=webhook_env,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
            )
            wait_http("http://127.0.0.1:19092/metrics")
            wait_http("http://127.0.0.1:19094/healthz")

            common = (
                "docker",
                "run",
                "-d",
                "--rm",
                "--network",
                network,
                "--add-host",
                "host.docker.internal:host-gateway",
            )
            run(
                *common,
                "--name",
                alertmanager,
                "-p",
                "127.0.0.1:19093:19093",
                "-v",
                f"{alertmanager_config.as_posix()}:/etc/alertmanager/alertmanager.yml:ro",
                ALERTMANAGER_IMAGE,
                "--config.file=/etc/alertmanager/alertmanager.yml",
                "--web.listen-address=0.0.0.0:19093",
            )
            containers.append(alertmanager)
            run(
                *common,
                "--name",
                prometheus,
                "-p",
                "127.0.0.1:19090:19090",
                "-v",
                f"{prometheus_config.as_posix()}:/etc/prometheus/prometheus.yml:ro",
                "-v",
                f"{(ROOT / 'demo-rules.yaml').as_posix()}:/etc/prometheus/demo-rules.yaml:ro",
                PROMETHEUS_IMAGE,
                "--config.file=/etc/prometheus/prometheus.yml",
                "--storage.tsdb.path=/prometheus",
                "--web.listen-address=0.0.0.0:19090",
            )
            containers.append(prometheus)
            wait_http("http://127.0.0.1:19090/-/ready")
            wait_query('up{job="work-demo"}', "1")

            fail_file.touch()
            wait_webhook(webhook_file, "firing")
            fail_file.unlink()
            wait_webhook(webhook_file, "resolved")
            print("C17_PROMETHEUS_ALERTMANAGER_E2E_OK=1")
        finally:
            for container in reversed(containers):
                subprocess.run(
                    ["docker", "rm", "-f", container],
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
            subprocess.run(
                ["docker", "network", "rm", network],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            for process in processes:
                process.terminate()
            for process in processes:
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=5)


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, subprocess.CalledProcessError) as error:
        print(f"C17 E2E failed: {error}", file=sys.stderr)
        raise SystemExit(1)
