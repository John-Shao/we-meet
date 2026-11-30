import pathlib
import re
import unittest


ROOT = pathlib.Path(__file__).resolve().parents[2]
WORKFLOW = ROOT / ".github" / "workflows" / "docker-hub.yml"


class DockerTrivyGateTests(unittest.TestCase):
    def test_summary_and_agents_scans_block_publication(self):
        text = WORKFLOW.read_text(encoding="utf-8")
        blocks = re.findall(
            r"name: Run trivy scan\n(.*?)(?=\n      -\n        name:|\Z)",
            text,
            re.DOTALL,
        )
        for dockerfile in ("src/summary/Dockerfile", "src/agents/Dockerfile"):
            matches = [block for block in blocks if dockerfile in block]
            self.assertEqual(len(matches), 1, dockerfile)
            self.assertNotIn("continue-on-error", matches[0], dockerfile)


if __name__ == "__main__":
    unittest.main()
