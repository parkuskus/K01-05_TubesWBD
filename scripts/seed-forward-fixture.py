#!/usr/bin/env python3
"""Seed a failed ordinary migration for live forward/replacement acceptance."""
import argparse
import importlib.util
import json
import os
from pathlib import Path

spec = importlib.util.spec_from_file_location("recovery_fixture", Path(__file__).with_name("seed-recovery-fixture.py"))
recovery = importlib.util.module_from_spec(spec)
spec.loader.exec_module(recovery)
fixture = recovery.fixture


def seed(args):
    origin = fixture.local_origin(args.origin)
    database = fixture.test_database(args.database)
    if not args.confirm_disposable or not database.startswith("f10_") or not 1 <= args.target_port <= 65535:
        raise ValueError("confirm a disposable f10_*_test database and valid target port")
    if recovery.target_sql(args, database, "SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema');") != "0":
        raise ValueError("forward fixture requires an empty disposable target")
    admin = fixture.Session(origin, os.environ.get("F10_ADMIN_USER", "F10Admin"), fixture.required("F10_ADMIN_PASSWORD"))
    groups = admin.call("GET", "/groups")["groups"]
    if sorted(group["name"] for group in groups) != ["F10 editors", "F10 viewers"]:
        raise ValueError("forward fixture requires the two seeded F10 groups")
    if any(item["database"] == database for item in admin.call("GET", "/connections")["connections"]):
        raise ValueError("forward target must not be registered already")
    db = admin.call("POST", "/connections", {
        "name": "F10 forward after failure", "host": "127.0.0.1", "port": args.target_port,
        "database": database, "username": os.environ.get("F10_TARGET_USER", "platform_app"),
        "password": fixture.required("F10_TARGET_PASSWORD"), "ssl_mode": "disable"})["connection"]["id"]
    for group in groups:
        admin.call("PUT", f"/groups/{group['id']}/grants/{db}", {"level": 2 if group["name"] == "F10 editors" else 1})
    users = admin.call("GET", "/users")["users"]
    leaders = {user["id"]: fixture.Session(origin, user["username"], fixture.required("F10_USER_PASSWORD"))
               for user in users if user["username"] in {"F10Editor", "F10Viewer"}}
    baseline = fixture.definition(admin, db, "F10 forward baseline", """CREATE TABLE public.f10_forward_items(id bigint PRIMARY KEY,value int NOT NULL DEFAULT 0);
INSERT INTO public.f10_forward_items VALUES(1,0);
CREATE TABLE public.f10_forward_control(blocked boolean NOT NULL);
INSERT INTO public.f10_forward_control VALUES(true);""",
        "DROP TABLE public.f10_forward_items; DROP TABLE public.f10_forward_control;")
    first = fixture.operation(admin, leaders, db, baseline, "APPLY", "")
    if first["status"] != "SUCCESS":
        raise RuntimeError("forward baseline did not commit")
    migration = fixture.definition(admin, db, "F10 retry immutable SQL", """UPDATE public.f10_forward_items SET value=value+1;
DO $body$ BEGIN IF (SELECT blocked FROM public.f10_forward_control) THEN
RAISE EXCEPTION 'synthetic dependency unavailable' USING ERRCODE='23514'; END IF; END $body$;""",
        "UPDATE public.f10_forward_items SET value=value-1;")
    failed = fixture.operation(admin, leaders, db, migration, "APPLY", first["execution_id"])
    if failed["status"] != "FAILED" or recovery.target_sql(args, database, "SELECT value FROM public.f10_forward_items WHERE id=1;") != "0":
        raise RuntimeError("forward fixture did not produce a fully rolled-back failure")
    # Restore an external dependency; immutable migration SQL/history stay intact.
    recovery.target_sql(args, database, "UPDATE public.f10_forward_control SET blocked=false;")
    result = {"origin": origin, "database_id": db, "migration_id": migration["id"],
              "failed_job_id": failed["job_id"], "failed_execution_id": failed["execution_id"],
              "baseline_head": first["execution_id"]}
    Path(args.output).write_text(json.dumps(result, indent=2) + "\n")
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--origin", required=True)
    parser.add_argument("--target-port", required=True, type=int)
    parser.add_argument("--database", default="f10_forward_test")
    parser.add_argument("--output", required=True)
    parser.add_argument("--confirm-disposable", action="store_true")
    try:
        seed(parser.parse_args())
    except (ValueError, RuntimeError, OSError, fixture.urllib.error.URLError) as error:
        raise SystemExit(str(error)) from None
