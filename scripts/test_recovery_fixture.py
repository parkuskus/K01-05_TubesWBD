import argparse
import importlib.util
from pathlib import Path
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("recovery_fixture", Path(__file__).with_name("seed-recovery-fixture.py"))
recovery = importlib.util.module_from_spec(spec)
spec.loader.exec_module(recovery)


class RecoveryFixtureGuards(unittest.TestCase):
    def test_invalid_configuration_cannot_connect_or_mutate(self):
        base = dict(origin="http://127.0.0.1:3000", target_port=5432, confirm_disposable=True,
                    resume_database="f10_resume_test", compensate_database="f10_compensate_test",
                    corrective_database="f10_corrective_test", output="unused.json")
        for change in [dict(origin="https://example.com"), dict(origin="http://127.0.0.1:3000/path"),
                       dict(confirm_disposable=False), dict(target_port=0), dict(target_port=65536),
                       dict(resume_database="production"), dict(resume_database="platform_test"),
                       dict(compensate_database="f10_resume_test")]:
            with self.subTest(change=change), patch.object(recovery.fixture, "Session") as session, patch.object(recovery, "target_sql") as sql:
                with self.assertRaises(ValueError):
                    recovery.seed(argparse.Namespace(**{**base, **change}))
                session.assert_not_called()
                sql.assert_not_called()

    def test_nonfresh_target_prevents_all_mutations(self):
        args = argparse.Namespace(origin="http://127.0.0.1:3000", target_port=5432, confirm_disposable=True,
                                  resume_database="f10_resume_test", compensate_database="f10_compensate_test",
                                  corrective_database="f10_corrective_test", output="unused.json")
        with patch.object(recovery.fixture, "required", return_value="synthetic"), patch.object(recovery.fixture, "Session") as session, patch.object(recovery, "target_sql", return_value="1"):
            session.return_value.call.side_effect = [
                {"groups": [{"name": "F10 editors"}, {"name": "F10 viewers"}]}, {"connections": []}]
            with self.assertRaisesRegex(ValueError, "no user tables"):
                recovery.seed(args)
            self.assertTrue(all(call.args[0] == "GET" for call in session.return_value.call.call_args_list))


if __name__ == "__main__":
    unittest.main()
