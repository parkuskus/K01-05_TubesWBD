import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


PWSH = shutil.which("pwsh")
SCRIPTS = Path(__file__).resolve().parent
DSNS = [
    "postgres://fixture:synthetic-secret@localhost/target_test?sslmode=disable",
    "host=localhost dbname=target_test password='synthetic secret'",
    "host=localhost dbname=target_test password = 'synthetic secret'",
    r"host=localhost dbname=target_test password=synthetic\ secret",
    "postgres://fixture:bad%zz@localhost/target_test?password=synthetic-secret",
]


class WrapperCases:
    runtime = "bash"

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name)
        self.calls = self.directory / "calls.jsonl"
        # Mock Go never connects to a database and never writes credential values.
        fake_go = self.directory / "go"
        fake_go.write_text("""#!/usr/bin/env python3
import json, os, sys
is_seed = len(sys.argv) > 2 and sys.argv[1:3] == ['run', './cmd/seedbench']
kind = 'seed' if is_seed else 'benchmark'
entry = {'kind': kind, 'args': sys.argv[1:],
         'target_matches': os.getenv('BENCHMARK_TARGET_DATABASE_URL') == os.getenv('EXPECTED_FIXTURE_TARGET'),
         'perf': os.getenv('RUN_PERF_BENCHMARK')}
with open(os.environ['WRAPPER_CALL_LOG'], 'a') as log:
    log.write(json.dumps(entry) + '\\n')
print('Mock Go: ' + kind)
sys.exit(int(os.getenv('SEED_EXIT' if is_seed else 'BENCHMARK_EXIT', '0')))
""")
        fake_go.chmod(0o755)
        self.env = {
            "PATH": str(self.directory) + os.pathsep + os.environ.get("PATH", ""),
            "WRAPPER_CALL_LOG": str(self.calls),
        }

    def run_wrapper(self, dsn=None, **extra):
        env = dict(self.env, **extra)
        if dsn is not None:
            env.update(BENCHMARK_TARGET_DATABASE_URL=dsn, EXPECTED_FIXTURE_TARGET=dsn)
        if self.runtime == "bash":
            args = ["bash", str(SCRIPTS / "run-benchmark.sh"), "2000"]
        else:
            args = [PWSH, "-NoProfile", "-File", str(SCRIPTS / "run-benchmark.ps1"), "-Rows", "2000"]
        result = subprocess.run(args, env=env, cwd=self.directory, text=True, capture_output=True)
        calls = [json.loads(line) for line in self.calls.read_text().splitlines()] if self.calls.exists() else []
        return result, calls

    def test_requires_explicit_target(self):
        result, calls = self.run_wrapper()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(calls, [])

    def test_never_prints_or_passes_dsn_in_argv(self):
        for dsn in DSNS:
            with self.subTest(dsn_format=DSNS.index(dsn)):
                self.calls.unlink(missing_ok=True)
                result, calls = self.run_wrapper(dsn)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual([call["kind"] for call in calls], ["seed", "benchmark"])
                self.assertTrue(all(call["target_matches"] for call in calls))
                self.assertEqual(calls[1]["perf"], "1")
                output = result.stdout + result.stderr + self.calls.read_text()
                for sensitive in [dsn, "synthetic", "secret", "bad%zz"]:
                    self.assertNotIn(sensitive, output)

    def test_stops_after_seed_failure(self):
        result, calls = self.run_wrapper(DSNS[0], SEED_EXIT="23")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual([call["kind"] for call in calls], ["seed"])

    def test_reports_benchmark_failure(self):
        result, calls = self.run_wrapper(DSNS[0], BENCHMARK_EXIT="47")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual([call["kind"] for call in calls], ["seed", "benchmark"])

    def test_supports_target_test_alias(self):
        result, calls = self.run_wrapper(TARGET_TEST_DATABASE_URL=DSNS[0], EXPECTED_FIXTURE_TARGET=DSNS[0])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(all(call["target_matches"] for call in calls))


class BashBenchmarkWrapperTests(WrapperCases, unittest.TestCase):
    pass


@unittest.skipUnless(PWSH, "PowerShell runtime is not installed")
class PowerShellBenchmarkWrapperTests(WrapperCases, unittest.TestCase):
    runtime = "pwsh"


if __name__ == "__main__":
    unittest.main()
