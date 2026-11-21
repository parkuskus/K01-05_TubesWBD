#!/usr/bin/env python3
"""Prepare F10 recovery cases using real API approvals, queue and worker.

Only dependency flags and an intentional external application write use psql.
No gate, checkpoint, history or proof is edited by the fixture.
"""
import argparse
import importlib.util
import json
import os
from pathlib import Path
import subprocess

spec = importlib.util.spec_from_file_location("browser_fixture", Path(__file__).with_name("seed-browser-fixture.py"))
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)


def targets(args):
    fixture.local_origin(args.origin)
    if not args.confirm_disposable or not 1 <= args.target_port <= 65535:
        raise ValueError("confirm the disposable recovery stack and a valid target port")
    names = [fixture.test_database(value) for value in
             [args.resume_database, args.compensate_database, args.corrective_database]]
    if any(not name.startswith("f10_") for name in names):
        raise ValueError("use explicitly named f10_*_test recovery targets")
    if len(set(names)) != 3:
        raise ValueError("use three separate fresh recovery target databases")
    return names


def target_sql(args, database, sql):
    # Only explicitly configured synthetic target credentials reach psql.
    env = {key: os.environ[key] for key in ["PATH", "TMPDIR"] if key in os.environ}
    env["PGPASSWORD"] = fixture.required("F10_TARGET_PASSWORD")
    result = subprocess.run(["psql", "-X", "-h", "127.0.0.1", "-p", str(args.target_port),
                             "-U", os.environ.get("F10_TARGET_USER", "platform_app"), "-d", database,
                             "-v", "ON_ERROR_STOP=1", "-At"],
                            input=sql, text=True, env=env, capture_output=True, timeout=20)
    if result.returncode:
        raise RuntimeError("synthetic recovery target operation failed")
    return result.stdout.strip()


def seed(args):
    names = targets(args)
    origin = fixture.local_origin(args.origin)
    admin = fixture.Session(origin, os.environ.get("F10_ADMIN_USER", "F10Admin"), fixture.required("F10_ADMIN_PASSWORD"))
    groups = admin.call("GET", "/groups")["groups"]
    if sorted(group["name"] for group in groups) != ["F10 editors", "F10 viewers"]:
        raise ValueError("recovery fixture requires only the two seeded F10 groups")
    existing = admin.call("GET", "/connections")["connections"]
    if any(connection["database"] in names for connection in existing):
        raise ValueError("recovery targets must be fresh and not already registered")
    # Verify all three targets before the first mutation. Existing target data
    # causes a refusal, rather than being dropped or reset.
    for name in names:
        if target_sql(args, name, "SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema');") != "0":
            raise ValueError("recovery targets must contain no user tables")
    out = {}
    for mode, name in zip(["resume", "compensate", "corrective"], names):
        db = admin.call("POST", "/connections", {
            "name": "F10 recovery " + mode + " " + name, "host": "127.0.0.1", "port": args.target_port,
            "database": name, "username": os.environ.get("F10_TARGET_USER", "platform_app"),
            "password": fixture.required("F10_TARGET_PASSWORD"), "ssl_mode": "disable"})["connection"]["id"]
        for group in groups:
            admin.call("PUT", f"/groups/{group['id']}/grants/{db}", {"level": 2 if group["name"] == "F10 editors" else 1})
        out[mode] = {"database_id": db, "target_name": name}
    users = admin.call("GET", "/users")["users"]
    leaders = {person["id"]: fixture.Session(origin, person["username"], fixture.required("F10_USER_PASSWORD"))
               for person in users if person["username"] in {"F10Editor", "F10Viewer"}}
    for mode, info in out.items():
        db = info["database_id"]
        fail_id = 5 if mode == "compensate" else 3
        up = f"""CREATE TABLE public.f10_recovery_items(id bigint PRIMARY KEY,value int NOT NULL DEFAULT 0);
INSERT INTO public.f10_recovery_items(id) SELECT n FROM generate_series(1,5) n;
CREATE TABLE public.f10_control(fail_up boolean NOT NULL,fail_down boolean NOT NULL);
INSERT INTO public.f10_control VALUES(true,{str(mode == 'compensate').lower()});
CREATE FUNCTION public.f10_pause() RETURNS trigger LANGUAGE plpgsql AS $body$ BEGIN
IF NEW.id={fail_id} AND NEW.value=1 AND (SELECT fail_up FROM public.f10_control) THEN
RAISE EXCEPTION 'synthetic up dependency paused' USING ERRCODE='23514'; END IF;
IF NEW.id=1 AND NEW.value=0 AND (SELECT fail_down FROM public.f10_control) THEN
RAISE EXCEPTION 'synthetic down dependency paused' USING ERRCODE='23514'; END IF;
RETURN NEW; END $body$;
CREATE TRIGGER f10_pause BEFORE UPDATE ON public.f10_recovery_items FOR EACH ROW EXECUTE FUNCTION public.f10_pause();"""
        baseline = fixture.definition(admin, db, "F10 recovery baseline " + mode, up,
                                      "DROP TABLE public.f10_recovery_items; DROP TABLE public.f10_control; DROP FUNCTION public.f10_pause();")
        first = fixture.operation(admin, leaders, db, baseline, "APPLY", "")
        if first["status"] != "SUCCESS":
            raise RuntimeError("recovery baseline did not commit")
        draft = admin.call("POST", f"/databases/{db}/migrations", {
            "title": "F10 recover " + mode, "up_sql": "UPDATE public.f10_recovery_items SET value=value+1;",
            "down_sql": "UPDATE public.f10_recovery_items SET value=value-1;", "irreversible": False,
            "reason": "", "mode": "BATCH", "batch_plan": {"table_schema": "public", "table_name": "f10_recovery_items",
                "primary_key_column": "id", "scope_where": "", "batch_size": 2},
            "notes": "Disposable dependency failure; immutable non-idempotent up/down."})["migration"]
        partial = fixture.operation(admin, leaders, db, draft, "APPLY", first["execution_id"])
        if partial["status"] != "PARTIAL" or partial["committed_rows"] != fail_id - 1:
            raise RuntimeError("recovery fixture did not reach its expected checkpoint")
        info.update({"partial_job_id": partial["job_id"], "origin_execution_id": partial["execution_id"],
                     "baseline_head": first["execution_id"], "migration_id": draft["id"]})
        if mode == "resume":
            target_sql(args, info["target_name"], "UPDATE public.f10_control SET fail_up=false;")
        if mode == "corrective":
            # Simulate an external application changing a committed row.
            target_sql(args, info["target_name"], "UPDATE public.f10_recovery_items SET value=99 WHERE id=1;")
        if mode in {"compensate", "corrective"}:
            result = fixture.operation(admin, leaders, db, draft, "COMPENSATE", first["execution_id"], partial["execution_id"])
            wanted = "PARTIALLY_REVERTED" if mode == "compensate" else "FAILED"
            if result["status"] != wanted or (mode == "corrective" and result["error_code"] != "UNSAFE_BATCH_COMPENSATION"):
                raise RuntimeError("recovery fixture did not reach the expected reverse state")
            info["recovery_job_id"] = result["job_id"]
            if mode == "compensate":
                target_sql(args, info["target_name"], "UPDATE public.f10_control SET fail_down=false;")
    Path(args.output).write_text(json.dumps(out, indent=2) + "\n")
    print(json.dumps(out, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--origin", required=True)
    parser.add_argument("--target-port", required=True, type=int)
    parser.add_argument("--resume-database", default="f10_resume_test")
    parser.add_argument("--compensate-database", default="f10_compensate_test")
    parser.add_argument("--corrective-database", default="f10_corrective_test")
    parser.add_argument("--output", required=True)
    parser.add_argument("--confirm-disposable", action="store_true")
    try:
        seed(parser.parse_args())
    except (ValueError, RuntimeError, OSError, fixture.urllib.error.URLError) as error:
        raise SystemExit(str(error)) from None
