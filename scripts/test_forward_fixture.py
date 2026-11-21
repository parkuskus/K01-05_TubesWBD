import argparse
import importlib.util
from pathlib import Path
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("forward_fixture", Path(__file__).with_name("seed-forward-fixture.py"))
forward = importlib.util.module_from_spec(spec)
spec.loader.exec_module(forward)


class ForwardFixtureGuards(unittest.TestCase):
    def args(self, **change):
        return argparse.Namespace(**{**dict(origin="http://127.0.0.1:3000", target_port=5432,
            database="f10_forward_test", output="unused.json", confirm_disposable=True), **change})

    def test_invalid_configuration_cannot_connect_or_mutate(self):
        for change in [dict(origin="https://example.com"), dict(origin="http://127.0.0.1:3000/path"),
                       dict(confirm_disposable=False), dict(target_port=0), dict(target_port=65536),
                       dict(database="production"), dict(database="platform_test")]:
            with self.subTest(change=change), patch.object(forward.recovery, "target_sql") as sql, patch.object(forward.fixture, "Session") as session:
                with self.assertRaises(ValueError):
                    forward.seed(self.args(**change))
                sql.assert_not_called()
                session.assert_not_called()

    def test_nonempty_target_prevents_platform_mutations(self):
        with patch.object(forward.recovery, "target_sql", return_value="1"), patch.object(forward.fixture, "Session") as session:
            with self.assertRaisesRegex(ValueError, "empty disposable target"):
                forward.seed(self.args())
            session.assert_not_called()


if __name__ == "__main__":
    unittest.main()
