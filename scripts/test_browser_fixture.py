import importlib.util
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch


spec = importlib.util.spec_from_file_location("browser_fixture", Path(__file__).with_name("seed-browser-fixture.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)


class BrowserFixtureGuards(unittest.TestCase):
    def test_only_loopback_origins_are_accepted(self):
        for value in ["http://127.0.0.1:55495", "http://localhost:3000/", "http://[::1]:3000"]:
            self.assertEqual(fixture.local_origin(value), value.rstrip("/"))
        for value in ["https://example.com", "http://localhost.example.com", "http://user:pass@localhost",
                      "http://localhost/path", "http://localhost?query=1", "http://local\nhost"]:
            with self.subTest(value=value), self.assertRaises(ValueError):
                fixture.local_origin(value)

    def test_requires_explicit_disposable_confirmation_before_connecting(self):
        args = SimpleNamespace(origin="http://localhost:3000", target_database="f10_workflow_test",
                               failure_database="f10_failure_test", confirm_disposable=False)
        with patch.object(fixture, "Session") as session, self.assertRaises(ValueError):
            fixture.seed(args)
        session.assert_not_called()

    def test_rejects_non_test_or_shared_targets_before_connecting(self):
        for target, failure in [("platform_dev", "f10_failure_test"), ("f10_test", "f10_test"),
                                ("f10_test;DROP_test", "f10_failure_test")]:
            args = SimpleNamespace(origin="http://localhost:3000", target_database=target,
                                   failure_database=failure, confirm_disposable=True, target_port=5432)
            with self.subTest(target=target), patch.object(fixture, "Session") as session, self.assertRaises(ValueError):
                fixture.seed(args)
            session.assert_not_called()

    def test_existing_platform_is_rejected_before_creating_data(self):
        admin = Mock()
        admin.call.return_value = {"users": [{"id": "1"}, {"id": "2"}]}
        args = SimpleNamespace(origin="http://localhost:3000", target_database="f10_workflow_test",
                               failure_database="f10_failure_test", confirm_disposable=True, target_port=5432)
        with patch.dict(fixture.os.environ, {"F10_ADMIN_PASSWORD": "fixture-password"}), \
                patch.object(fixture, "Session", return_value=admin), self.assertRaises(ValueError):
            fixture.seed(args)
        admin.call.assert_called_once_with("GET", "/users")

    def test_extra_history_is_bounded_before_connecting(self):
        for count in [-1, 101]:
            args = SimpleNamespace(origin="http://localhost:3000", target_database="f10_workflow_test",
                                   failure_database="f10_failure_test", confirm_disposable=True,
                                   target_port=5432, extra_history=count)
            with self.subTest(count=count), patch.object(fixture, "Session") as session, self.assertRaises(ValueError):
                fixture.seed(args)
            session.assert_not_called()


if __name__ == "__main__":
    unittest.main()
