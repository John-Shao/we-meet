import base64
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest


ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "deploy" / "aliyun" / "install-meet.sh"


class InstallMeetRegistryCredentialTests(unittest.TestCase):
    def test_registry_password_is_not_a_kubectl_argument(self):
        text = SCRIPT.read_text(encoding="utf-8")
        self.assertNotIn("--docker-password", text)
        self.assertIn("--from-file=.dockerconfigjson=\"$DOCKER_CONFIG_FILE\"", text)
        self.assertIn("--type=kubernetes.io/dockerconfigjson", text)
        self.assertIn("trap 'rm -f \"$DOCKER_CONFIG_FILE\"' EXIT", text)
        self.assertIn("rm -f \"$DOCKER_CONFIG_FILE\"", text)

    def test_docker_config_is_generated_from_environment_without_argv_secrets(self):
        text = SCRIPT.read_text(encoding="utf-8")
        program = text.split("<<'PY'\n", 1)[1].split("\nPY", 1)[0]
        env = {
            **os.environ,
            "CR_REG": "registry.example.test",
            "CR_USER": "fixture-user",
            "CR_PASS": "fixture-password:with/special+characters",
        }
        with tempfile.TemporaryDirectory() as directory:
            output = pathlib.Path(directory) / "dockerconfig.json"
            result = subprocess.run(
                [sys.executable, "-", str(output)],
                input=program,
                text=True,
                env=env,
                capture_output=True,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout, "")
            document = json.loads(output.read_text(encoding="utf-8"))
            auth = document["auths"]["registry.example.test"]
            self.assertEqual(auth["username"], env["CR_USER"])
            self.assertEqual(auth["password"], env["CR_PASS"])
            expected = base64.b64encode(
                f"{env['CR_USER']}:{env['CR_PASS']}".encode("utf-8")
            ).decode("ascii")
            self.assertEqual(auth["auth"], expected)


if __name__ == "__main__":
    unittest.main()
