import pathlib
import unittest


ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "src" / "work" / "deploy" / "ecs" / "work-content-backup.py"


class ContentBackupSnapshotTests(unittest.TestCase):
    def test_tar_runs_under_an_exclusive_directory_lock(self):
        text = SCRIPT.read_text(encoding="utf-8")
        self.assertIn("import fcntl", text)
        self.assertIn("fcntl.flock(directory_fd, fcntl.LOCK_EX)", text)
        lock_at = text.index("fcntl.flock(directory_fd, fcntl.LOCK_EX)")
        tar_at = text.index('run(["tar"')
        unlock_at = text.index("fcntl.flock(directory_fd, fcntl.LOCK_UN)")
        self.assertLess(lock_at, tar_at)
        self.assertLess(tar_at, unlock_at)


if __name__ == "__main__":
    unittest.main()
