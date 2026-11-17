import importlib.util
from pathlib import Path
from types import SimpleNamespace
import unittest
import json
import tempfile
from unittest.mock import Mock, patch

spec = importlib.util.spec_from_file_location("runtime_benchmark", Path(__file__).with_name("benchmark-runtime.py"))
benchmark = importlib.util.module_from_spec(spec)
spec.loader.exec_module(benchmark)


class RuntimeBenchmarkGuards(unittest.TestCase):
    def args(self, **overrides):
        values = dict(origin="http://127.0.0.1:3000", target_database="perf_test", target_port=5432,
                      confirm_disposable=True, rows=1_000_000, batch_size=10_000)
        values.update(overrides)
        return SimpleNamespace(**values)

    def test_guards_precede_connections_and_mutations(self):
        for overrides in [dict(confirm_disposable=False), dict(rows=999999), dict(batch_size=10001),
                          dict(batch_size=0), dict(target_port=0), dict(target_database="production"),
                          dict(origin="http://example.com")]:
            with self.subTest(overrides=overrides), patch.object(benchmark.fixture, "Session") as session:
                with self.assertRaises(ValueError):
                    benchmark.RuntimeBenchmark(self.args(**overrides)).run()
                session.assert_not_called()

    def test_existing_platform_is_rejected_before_mutations(self):
        admin = Mock()
        admin.call.return_value = {"users": [{"id": "1"}, {"id": "2"}]}
        with patch.object(benchmark.fixture, "Session", return_value=admin), \
                patch.object(benchmark.fixture, "required", return_value="synthetic"):
            with self.assertRaises(ValueError):
                benchmark.RuntimeBenchmark(self.args()).run()
        admin.call.assert_called_once_with("GET", "/users")

    def test_generator_reuses_dataset_without_drop_or_public_table(self):
        sql = benchmark.seed_sql("perf_runtime_fixture", 2_000_000)
        self.assertNotIn("DROP TABLE", sql)
        self.assertNotIn("public.bench_orders", sql)
        self.assertNotIn("VACUUM", sql)
        self.assertIn("CREATE SCHEMA perf_runtime_fixture;", sql)
        self.assertIn("generate_series(1, 2000000)", sql)
        self.assertIn("((gs * 37) % 500000) + 1000", sql)

    def test_rss_is_sampled_from_only_the_explicit_pid(self):
        with patch.object(benchmark.subprocess, "run") as run:
            self.assertIsNone(benchmark.sampled_rss(None))
            run.assert_not_called()
            run.return_value = SimpleNamespace(returncode=0, stdout=" 1234\n")
            self.assertEqual(benchmark.sampled_rss(42), 1234 * 1024)
            self.assertEqual(run.call_args.args[0], ["ps", "-o", "rss=", "-p", "42"])

    def test_statement_timing_requires_all_rows_and_more_than_one_second(self):
        results = {"rows": 1_000_000, "runs": [{"title": f"Full-row baseline {i}", "job_id": str(i)} for i in range(3)]}
        events = [{"event": "sql.result", "job_id": str(i), "status": "SUCCESS", "affected_rows": 1_000_000, "duration_ms": 1200} for i in range(3)]
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "worker.jsonl"
            path.write_text("\n".join(json.dumps(event) for event in events))
            self.assertTrue(benchmark.statement_evidence(results, path))
            for field, invalid in [("affected_rows", 999999), ("duration_ms", 1000), ("status", "FAILED")]:
                changed = [dict(event) for event in events]
                changed[0][field] = invalid
                path.write_text("\n".join(json.dumps(event) for event in changed))
                with self.subTest(field=field), self.assertRaises(RuntimeError):
                    benchmark.statement_evidence(results, path)
        self.assertFalse(benchmark.statement_evidence(results, None))


if __name__ == "__main__":
    unittest.main()
