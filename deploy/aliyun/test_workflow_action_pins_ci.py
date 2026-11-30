import pathlib
import re
import unittest


ROOT = pathlib.Path(__file__).resolve().parents[2]
WORKFLOWS = ROOT / ".github" / "workflows"
PRIVILEGED_WORKFLOWS = (
    "docker-hub.yml",
    "supply-chain.yml",
    "release-helm-chart.yaml",
    "security.yaml",
)


class PrivilegedActionPinTests(unittest.TestCase):
    def test_privileged_workflows_use_immutable_action_shas(self):
        for name in PRIVILEGED_WORKFLOWS:
            text = (WORKFLOWS / name).read_text(encoding="utf-8")
            refs = re.findall(r"^\s*(?:-\s*)?uses:\s*([^\s#]+)", text, re.MULTILINE)
            self.assertTrue(refs, name)
            for ref in refs:
                if ref.startswith("./"):
                    continue
                self.assertRegex(ref, r"@[0-9a-f]{40}$", f"{name}: {ref}")


if __name__ == "__main__":
    unittest.main()
