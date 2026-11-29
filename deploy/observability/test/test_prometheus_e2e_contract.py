from pathlib import Path
import unittest

ROOT = Path(__file__).resolve().parents[1]


class PrometheusE2EContractTests(unittest.TestCase):
    def test_opt_in_probe_uses_host_gateway_and_stable_demo_labels(self):
        script = ROOT / "test" / "prometheus-e2e.py"
        text = script.read_text()
        compile(text, str(script), "exec")
        self.assertIn("prom/prometheus:v2.54.1", text)
        self.assertIn("prom/alertmanager:v0.28.1", text)
        self.assertIn("host.docker.internal:host-gateway", text)
        self.assertIn("replacement: 127.0.0.1:19092", text)
        self.assertIn('wait_webhook(webhook_file, "firing")', text)
        self.assertIn('wait_webhook(webhook_file, "resolved")', text)
        self.assertIn("C17_PROMETHEUS_ALERTMANAGER_E2E_OK=1", text)
        self.assertNotIn("WORK_DATABASE_URL", text)

    def test_release_packager_carries_the_probe(self):
        script = ROOT / "test" / "prometheus-e2e.py"
        packager = (ROOT / "make-release.sh").read_text()
        self.assertTrue(script.is_file())
        self.assertIn('cp -a "$SOURCE/." "$OUT/"', packager)


if __name__ == "__main__":
    unittest.main()
