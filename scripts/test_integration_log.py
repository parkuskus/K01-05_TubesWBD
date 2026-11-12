from pathlib import Path
import subprocess
import tempfile
import unittest


GUARD = Path(__file__).with_name("check-integration-log.sh")


class IntegrationLogGuardTests(unittest.TestCase):
    def check_log(self, content):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "integration.log"
            log.write_text(content)
            return subprocess.run(["bash", str(GUARD), str(log)], capture_output=True)

    def test_accepts_successful_suite(self):
        result = self.check_log("=== RUN   TestParent\n    --- PASS: TestParent/child (0.01s)\n--- PASS: TestParent (0.02s)\nPASS\nok\texample/package\t0.03s\n")
        self.assertEqual(result.returncode, 0)

    def test_rejects_skip_at_every_depth(self):
        for indent in ["", "    ", "        ", "\t"]:
            with self.subTest(indent=repr(indent)):
                result = self.check_log(f"{indent}--- SKIP: TestParent/child (0.00s)\nPASS\nok\texample/package\t0.01s\n")
                self.assertNotEqual(result.returncode, 0)

    def test_rejects_failures_and_panics(self):
        for line in ["--- FAIL: TestParent", "    --- FAIL: TestParent/child", "FAIL\texample/package", "panic: fixture error"]:
            with self.subTest(line=line):
                self.assertNotEqual(self.check_log(line + "\n").returncode, 0)

    def test_rejects_missing_fixture_configuration(self):
        for line in ["set TARGET_TEST_DATABASE_URL", "TARGET_TEST_DATABASE_URL not set"]:
            with self.subTest(line=line):
                self.assertNotEqual(self.check_log(line + "\nPASS\n").returncode, 0)

    def test_rejects_missing_or_empty_log(self):
        self.assertNotEqual(self.check_log("").returncode, 0)
        with tempfile.TemporaryDirectory() as directory:
            result = subprocess.run(["bash", str(GUARD), str(Path(directory) / "missing.log")], capture_output=True)
        self.assertNotEqual(result.returncode, 0)


if __name__ == "__main__":
    unittest.main()
