#!/usr/bin/env python3
"""PERF-01 through real API approvals and a separately running production worker.

Run only on a fresh disposable stack; servers are managed by the caller.
Credentials stay in F10_* environment variables, reused from the browser fixture.
"""

import argparse
import importlib.util
import json
import os
from pathlib import Path
import platform
import statistics
import subprocess
import time
import uuid

spec = importlib.util.spec_from_file_location("browser_fixture", Path(__file__).with_name("seed-browser-fixture.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)


def seed_sql(schema, rows):
    # Reuse the same columns, values and indexes as the established benchmark.
    sql = Path(__file__).with_name("seed-benchmark.sql").read_text()
    sql = sql.replace("DROP TABLE IF EXISTS public.bench_orders;", "CREATE SCHEMA " + schema + ";")
    sql = sql.replace("VACUUM ANALYZE public.bench_orders;", "ANALYZE public.bench_orders;")
    return sql.replace("public.bench_orders", schema + ".bench_orders").replace("generate_series(1, 1000000)", f"generate_series(1, {rows})")


def sampled_rss(pid):
    if not pid:
        return None
    result = subprocess.run(["ps", "-o", "rss=", "-p", str(pid)], capture_output=True, text=True, check=False)
    value = result.stdout.strip()
    return int(value) * 1024 if result.returncode == 0 and value.isdigit() else None


def percentile(values, fraction):
    return sorted(values)[min(len(values) - 1, int((len(values) - 1) * fraction))] if values else None


def statement_evidence(results, log_path):
    """Require actual statement timing, not enqueue/poll wall time, for PERF-01."""
    if not log_path:
        return False
    events = []
    for line in Path(log_path).read_text().splitlines():
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if event.get("event") == "sql.result":
            events.append(event)
    baselines = [run for run in results["runs"] if run["title"].startswith("Full-row baseline ")]
    if len(baselines) != 3:
        raise RuntimeError("three full-row baselines are required")
    for run in baselines:
        statements = [event for event in events if event.get("job_id") == run["job_id"]]
        if len(statements) != 1 or statements[0].get("status") != "SUCCESS" or statements[0].get("affected_rows") != results["rows"]:
            raise RuntimeError("missing successful full-row statement evidence")
        run["statement_ms"] = statements[0]["duration_ms"]
        if run["statement_ms"] <= 1000:
            raise RuntimeError("full-row UPDATE must exceed one second; use a larger fresh fixture")
    return True


class RuntimeBenchmark:
    def __init__(self, args):
        self.args = args
        self.head = ""
        self.results = {"completed": False, "rows": args.rows, "batch_size": args.batch_size,
                        "os": platform.platform(), "architecture": platform.machine(), "cpu_count": os.cpu_count(),
                        "memory_measurement": "maximum sampled worker RSS via ps, not OS high-water mark",
                        "runs": [], "browser_verified": False}

    def save(self):
        Path(self.args.output).write_text(json.dumps(self.results, indent=2) + "\n")

    def execute(self, title, up, down="SELECT 1;", batch=False):
        body = {"title": title, "up_sql": up, "down_sql": down, "irreversible": False,
                "reason": "", "mode": "BATCH" if batch else "NORMAL", "batch_plan": {},
                "notes": "PERF-01 disposable API/worker benchmark; synthetic data only"}
        if batch:
            body["batch_plan"] = {"table_schema": self.schema, "table_name": "bench_orders",
                                  "primary_key_column": "id", "scope_where": "", "batch_size": self.args.batch_size}
        migration = self.admin.call("POST", f"/databases/{self.database}/migrations", body)["migration"]
        report = self.admin.call("POST", f"/databases/{self.database}/migrations/{migration['id']}/validate", {})
        if not report["validation"]["valid"]:
            raise RuntimeError("benchmark definition validation failed")
        request = self.admin.call("POST", f"/databases/{self.database}/operation-requests", {
            "migration_id": migration["id"], "revision": migration["revision"], "direction": "APPLY",
            "expected_head": self.head})["request"]
        path = f"/operation-requests/{request['id']}"
        for requirement in request["requirements"]:
            self.leaders[requirement["leader_user_id"]].call("POST", path + "/approvals", {
                "group_id": requirement["group_id"], "migration_revision": request["revision"],
                "review_round": request["review_round"], "checksum": request["checksum"]})
        started = time.monotonic()
        job = self.admin.call("POST", path + "/enqueue", {}, key="runtime-perf-" + request["id"])["job"]
        enqueue_ms = (time.monotonic() - started) * 1000
        self.results["active_job_id"] = job["job_id"]
        self.results["active_title"] = title
        self.save()
        latencies, rss, progress = [], [], []
        deadline = started + self.args.timeout
        while time.monotonic() < deadline:
            poll = time.monotonic()
            job = self.admin.call("GET", "/jobs/" + job["job_id"])["job"]
            if job["status"] in {"SUCCESS", "FAILED", "BLOCKED", "PARTIAL", "PARTIALLY_REVERTED", "UNKNOWN"}:
                break
            # Independent read through the same frontend proxy while SQL runs.
            self.admin.call("GET", "/databases")
            latencies.append((time.monotonic() - poll) * 1000)
            value = sampled_rss(self.args.worker_pid)
            if value is not None:
                rss.append(value)
            committed = job.get("committed_rows", 0)
            if not progress or committed != progress[-1]:
                progress.append(committed)
            time.sleep(.25)
        else:
            raise RuntimeError("benchmark job timed out; inspect the persisted job before any retry")
        if job["status"] != "SUCCESS":
            raise RuntimeError(f"benchmark job {job['job_id']} ended {job['status']} ({job.get('error_code', '')})")
        self.head = job["execution_id"]
        result = {"title": title, "job_id": job["job_id"], "execution_id": self.head,
                  "mode": body["mode"], "enqueue_ms": enqueue_ms,
                  "elapsed_ms": (time.monotonic() - started) * 1000,
                  "committed_rows": job["committed_rows"], "committed_batches": job["committed_batches"],
                  "progress_samples": progress, "read_samples": len(latencies),
                  "poll_and_read_p50_ms": statistics.median(latencies) if latencies else None,
                  "poll_and_read_p95_ms": percentile(latencies, .95),
                  "sampled_peak_worker_rss_bytes": max(rss) if rss else None}
        self.results["runs"].append(result)
        self.save()
        print(json.dumps(result), flush=True)
        return result

    def verify(self, migrated):
        amount = "((id * 37) % 500000) + 1000" + (" + 100" if migrated else "")
        status = "'RECONCILED_V2'" if migrated else "CASE WHEN id % 10=0 THEN 'CANCELLED' ELSE 'SETTLED' END"
        tier, flag = ("GOLD", "true") if migrated else ("STANDARD", "false")
        sql = f"""DO $verify$ BEGIN
IF (SELECT count(*) FROM {self.table}) <> {self.args.rows}
OR EXISTS (SELECT 1 FROM {self.table} WHERE amount_cents <> {amount}
 OR status <> ({status}) OR loyalty_tier <> '{tier}' OR updated_flag <> {flag})
THEN RAISE EXCEPTION 'benchmark state mismatch'; END IF; END $verify$;"""
        self.execute("Verify migrated state" if migrated else "Verify initial state", sql)

    def run(self):
        args = self.args
        # All guards precede HTTP, filesystem writes and mutations.
        origin = fixture.local_origin(args.origin)
        fixture.test_database(args.target_database)
        if not args.confirm_disposable or args.rows < 1_000_000 or not 1 <= args.batch_size <= 10_000 or not 1 <= args.target_port <= 65535:
            raise ValueError("requires --confirm-disposable, rows >= 1000000, batch size 1..10000 and valid target port")
        password = fixture.required("F10_USER_PASSWORD")
        target_password = fixture.required("F10_TARGET_PASSWORD")
        self.admin = fixture.Session(origin, os.environ.get("F10_ADMIN_USER", "F10Admin"), fixture.required("F10_ADMIN_PASSWORD"))
        users = self.admin.call("GET", "/users")["users"]
        if len(users) != 1 or self.admin.call("GET", "/groups")["groups"] or self.admin.call("GET", "/connections")["connections"]:
            raise ValueError("requires a fresh disposable platform with only its initial admin")
        self.database = self.admin.call("POST", "/connections", {
            "name": "PERF-01 runtime fixture", "host": "127.0.0.1", "port": args.target_port,
            "database": args.target_database, "username": os.environ.get("F10_TARGET_USER", "platform_app"),
            "password": target_password, "ssl_mode": "disable"})["connection"]["id"]
        identities = {}
        for name, level in [("PerfEditor", 2), ("PerfViewer", 1)]:
            user = self.admin.call("POST", "/users", {"username": name, "password": password})["id"]
            group = self.admin.call("POST", "/groups", {"name": name})["id"]
            for member in ([user, users[0]["id"]] if level == 2 else [user]):
                self.admin.call("PUT", f"/groups/{group}/members/{member}")
            self.admin.call("PUT", f"/groups/{group}/leader", {"user_id": user})
            self.admin.call("PUT", f"/groups/{group}/grants/{self.database}", {"level": level})
            identities[user] = name
        self.leaders = {user: fixture.Session(origin, name, password) for user, name in identities.items()}
        self.schema = "perf_runtime_" + uuid.uuid4().hex[:12]
        self.table = self.schema + ".bench_orders"
        self.results.update({"database_id": self.database, "schema": self.schema})
        self.execute("Seed runtime dataset", seed_sql(self.schema, args.rows), f"DROP SCHEMA {self.schema} CASCADE;")
        up = f"UPDATE {self.table} SET status='RECONCILED_V2', amount_cents=amount_cents+100, loyalty_tier='GOLD', updated_flag=TRUE;"
        reset = f"UPDATE {self.table} SET status=CASE WHEN id%10=0 THEN 'CANCELLED' ELSE 'SETTLED' END, amount_cents=((id*37)%500000)+1000, loyalty_tier='STANDARD', updated_flag=FALSE; ANALYZE {self.table};"
        for i in range(3):
            if i:
                self.execute("Reset baseline dataset", reset, up)
            self.verify(False)
            self.execute(f"Full-row baseline {i+1}", up, reset)
            self.verify(True)
        self.execute("Reset batch dataset", reset, up)
        self.verify(False)
        self.execute("Full-row batch", up, f"UPDATE {self.table} SET amount_cents=amount_cents-100, status=CASE WHEN id%10=0 THEN 'CANCELLED' ELSE 'SETTLED' END, loyalty_tier='STANDARD', updated_flag=FALSE;", batch=True)
        self.verify(True)
        self.results["perf01_statement_verified"] = statement_evidence(self.results, args.worker_log)
        self.results["completed"] = True
        self.save()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--origin", required=True)
    parser.add_argument("--target-port", type=int, required=True)
    parser.add_argument("--target-database", required=True)
    parser.add_argument("--rows", type=int, default=1_000_000)
    parser.add_argument("--batch-size", type=int, default=10_000)
    parser.add_argument("--worker-pid", type=int)
    parser.add_argument("--worker-log", help="worker JSON stdout for mandatory statement-only timing")
    parser.add_argument("--timeout", type=int, default=1200)
    parser.add_argument("--output", required=True)
    parser.add_argument("--confirm-disposable", action="store_true")
    RuntimeBenchmark(parser.parse_args()).run()
