import pathlib
import unittest


ROOT = pathlib.Path(__file__).resolve().parents[2]
TEMPORAL = ROOT / "deploy" / "aliyun" / "temporal"


class TemporalTlsMaterialTests(unittest.TestCase):
    def test_generated_private_material_is_not_in_the_repository_tree(self):
        certs = TEMPORAL / "certs"
        self.assertFalse((TEMPORAL / "temporal-tls-certs.yaml").exists())
        for pattern in ("*-key.pem", "*-cert.pem", "*.csr", "*.srl"):
            self.assertEqual(list(certs.glob(pattern)), [], pattern)
        self.assertEqual(
            {path.name for path in certs.iterdir()},
            {"client-ext.cnf", "server-ext.cnf"},
        )

    def test_gitignore_keeps_generated_tls_material_out(self):
        rules = (ROOT / ".gitignore").read_text(encoding="utf-8").splitlines()
        self.assertIn("deploy/aliyun/temporal/certs/*", rules)
        self.assertIn("!deploy/aliyun/temporal/certs/*.cnf", rules)
        self.assertIn("deploy/aliyun/temporal/temporal-tls-certs.yaml", rules)

    def test_tls_deployments_expect_an_out_of_band_secret(self):
        for name in ("temporal-deployment-with-tls.yaml", "worker-deployment-with-tls.yaml"):
            text = (TEMPORAL / name).read_text(encoding="utf-8")
            self.assertIn("secretName: temporal-tls-certs", text)
            self.assertIn("Provisioned out-of-band", text)


if __name__ == "__main__":
    unittest.main()
