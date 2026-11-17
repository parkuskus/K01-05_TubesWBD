#!/usr/bin/env python3
"""Prepare real F10 browser data through the API on a fresh disposable stack."""

import argparse
import http.cookiejar
import json
import os
from pathlib import Path
import time
import urllib.error
import urllib.parse
import urllib.request


def local_origin(value):
    url = urllib.parse.urlsplit(value)
    if (any(ord(char) <= 32 for char in value)
            or url.scheme != "http" or url.hostname not in {"localhost", "127.0.0.1", "::1"}
            or url.username or url.password or url.path not in {"", "/"}
            or url.query or url.fragment):
        raise ValueError("browser fixture requires a loopback HTTP origin")
    return value.rstrip("/")


def test_database(value):
    if not value.endswith("_test") or not value.replace("_", "").isalnum():
        raise ValueError("fixture database names must end in _test")
    return value


def required(name):
    value = os.environ.get(name, "")
    if not value:
        raise ValueError(f"set {name} for this disposable stack")
    return value


class Session:
    def __init__(self, origin, username, password):
        self.origin, self.username, self.password = origin, username, password
        self.http = urllib.request.build_opener(
            urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.token = ""
        self.login()

    def login(self):
        self.token = self.call("GET", "/csrf", retry=False)["csrf_token"]
        self.call("POST", "/auth/login", {"username": self.username, "password": self.password}, retry=False)

    def call(self, method, path, body=None, key=None, retry=True):
        headers = {"Origin": self.origin, "X-CSRF-Token": self.token}
        if body is not None:
            headers["Content-Type"] = "application/json"
        if key:
            headers["Idempotency-Key"] = key
        request = urllib.request.Request(self.origin + "/api/v1" + path,
                                         method=method, headers=headers,
                                         data=json.dumps(body).encode() if body is not None else None)
        try:
            with self.http.open(request, timeout=20) as response:
                data = response.read()
        except urllib.error.HTTPError as error:
            if error.code == 401 and retry:
                self.login()
                return self.call(method, path, body, key, retry=False)
            raise RuntimeError(f"fixture API rejected {method} {path}: HTTP {error.code}") from None
        return json.loads(data)["data"] if data else None


def operation(actor, leaders, database, migration, direction, head, origin=""):
    body = {"migration_id": migration["id"], "revision": migration["revision"],
            "direction": direction, "expected_head": head}
    if origin:
        body["origin_execution_id"] = origin
    request = actor.call("POST", f"/databases/{database}/operation-requests", body)["request"]
    path = f"/operation-requests/{request['id']}"
    for group in request["requirements"]:
        leaders[group["leader_user_id"]].call("POST", path + "/approvals", {
            "group_id": group["group_id"], "migration_revision": request["revision"],
            "review_round": request["review_round"], "checksum": request["checksum"]})
    job = actor.call("POST", path + "/enqueue", {}, key="f10-" + request["id"])["job"]
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        job = actor.call("GET", "/jobs/" + job["job_id"])["job"]
        if job["status"] in {"SUCCESS", "FAILED", "PARTIAL", "PARTIALLY_REVERTED", "UNKNOWN", "BLOCKED"}:
            return job
        time.sleep(.2)
    raise RuntimeError("fixture job did not finish; start the worker for this disposable stack")


def definition(actor, database, title, up, down, irreversible=False):
    return actor.call("POST", f"/databases/{database}/migrations", {
        "title": title, "up_sql": up, "down_sql": down, "irreversible": irreversible,
        "reason": "Disposable fixture baseline" if irreversible else "", "mode": "NORMAL",
        "batch_plan": {}, "notes": "F10 disposable browser validation data"})["migration"]


def seed(args):
    origin = local_origin(args.origin)
    databases = [test_database(args.target_database), test_database(args.failure_database)]
    if databases[0] == databases[1]:
        raise ValueError("use separate workflow and failure target databases")
    if not args.confirm_disposable:
        raise ValueError("pass --confirm-disposable only for a fresh test stack")
    if not 1 <= args.target_port <= 65535:
        raise ValueError("invalid fixture target port")
    extra_history = getattr(args, "extra_history", 0)
    if not 0 <= extra_history <= 100:
        raise ValueError("extra history must be between 0 and 100")
    admin = Session(origin, os.environ.get("F10_ADMIN_USER", "F10Admin"), required("F10_ADMIN_PASSWORD"))
    users = admin.call("GET", "/users")["users"]
    if len(users) != 1 or admin.call("GET", "/groups")["groups"] or admin.call("GET", "/connections")["connections"]:
        raise ValueError("fixture requires a fresh platform with only the initial admin; existing data is left untouched")
    password = required("F10_USER_PASSWORD")
    target_password = required("F10_TARGET_PASSWORD")
    identities = {name: admin.call("POST", "/users", {"username": name, "password": password})["id"]
                  for name in ["F10Editor", "F10Viewer", "F10NoGrant"]}
    connections = [admin.call("POST", "/connections", {
        "name": "F10 workflow target with a deliberately long connection name" if i == 0 else "F10 failed attempt",
        "host": "127.0.0.1", "port": args.target_port, "database": db,
        "username": os.environ.get("F10_TARGET_USER", "platform_app"),
        "password": target_password, "ssl_mode": "disable"})["connection"]["id"]
        for i, db in enumerate(databases)]
    for name, leader, level in [("F10 editors", "F10Editor", 2), ("F10 viewers", "F10Viewer", 1)]:
        group = admin.call("POST", "/groups", {"name": name})["id"]
        for member in ([identities[leader], users[0]["id"]] if level == 2 else [identities[leader]]):
            admin.call("PUT", f"/groups/{group}/members/{member}")
        admin.call("PUT", f"/groups/{group}/leader", {"user_id": identities[leader]})
        for connection in connections:
            admin.call("PUT", f"/groups/{group}/grants/{connection}", {"level": level})
    leaders = {identities[name]: Session(origin, name, password) for name in ["F10Editor", "F10Viewer"]}
    db = connections[0]
    baseline = definition(admin, db, "F10 baseline", """CREATE SCHEMA f10_reference;
CREATE TABLE f10_reference.f10_items (id bigint PRIMARY KEY);
CREATE TABLE public.f10_items (id bigint PRIMARY KEY, label text, email text, payload jsonb, active boolean DEFAULT false);
INSERT INTO public.f10_items(id,label,email,payload) SELECT n,repeat('Long label ',20),
'reader-'||n||'@example.test',jsonb_build_object('note',repeat('wide cell ',80)) FROM generate_series(1,80) n;""", "", True)
    first = operation(admin, leaders, db, baseline, "APPLY", "")
    if first["status"] != "SUCCESS":
        raise RuntimeError("fixture baseline migration failed")
    second = definition(admin, db, "F10 reversible note", "ALTER TABLE public.f10_items ADD COLUMN note text;",
                        "ALTER TABLE public.f10_items DROP COLUMN note;")
    applied = operation(admin, leaders, db, second, "APPLY", first["execution_id"])
    rolled = operation(admin, leaders, db, second, "ROLLBACK", applied["execution_id"])
    forwarded = operation(admin, leaders, db, second, "FORWARD", first["execution_id"], applied["execution_id"])
    third = definition(admin, db, "F10 score", "ALTER TABLE public.f10_items ADD COLUMN score integer;",
                       "ALTER TABLE public.f10_items DROP COLUMN score;")
    final = operation(admin, leaders, db, third, "APPLY", forwarded["execution_id"])
    if any(job["status"] != "SUCCESS" for job in [applied, rolled, forwarded, final]):
        raise RuntimeError("fixture linear workflow failed")
    linear_history = [job["execution_id"] for job in [first, applied, rolled, forwarded, final]]
    for index in range(extra_history):
        paging = definition(admin, db, f"F10 paging {index + 1:03d}", "SELECT 1;", "SELECT 1;")
        final = operation(admin, leaders, db, paging, "APPLY", final["execution_id"])
        if final["status"] != "SUCCESS":
            raise RuntimeError("fixture pagination migration failed")
    pending = definition(admin, db, "F10 browser review and asynchronous monitor",
                         "UPDATE public.f10_items SET active=true; SELECT pg_sleep(8);",
                         "UPDATE public.f10_items SET active=false;")
    review = admin.call("POST", f"/databases/{db}/operation-requests", {
        "migration_id": pending["id"], "revision": pending["revision"],
        "direction": "APPLY", "expected_head": final["execution_id"]})["request"]
    failed_definition = definition(admin, connections[1], "F10 SQL failure",
                                   "ALTER TABLE public.f10_missing_table ADD COLUMN value text;", "SELECT 1;")
    failed = operation(admin, leaders, connections[1], failed_definition, "APPLY", "")
    if failed["status"] != "FAILED":
        raise RuntimeError("fixture failure did not produce a real failed job")
    manifest = {"origin": origin, "users": identities, "database_id": db,
                "failure_database_id": connections[1], "failed_job_id": failed["job_id"],
                "review_id": review["id"], "review_migration_id": pending["id"],
                "history": linear_history,
                "active_head": final["execution_id"], "extra_history": extra_history}
    Path(args.output).write_text(json.dumps(manifest, indent=2) + "\n")
    print(json.dumps(manifest, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--origin", required=True)
    parser.add_argument("--target-port", type=int, required=True)
    parser.add_argument("--extra-history", type=int, default=0, help="additional API/worker jobs for browser pagination, max 100")
    parser.add_argument("--target-database", required=True)
    parser.add_argument("--failure-database", required=True)
    parser.add_argument("--output", required=True)
    parser.add_argument("--confirm-disposable", action="store_true")
    try:
        seed(parser.parse_args())
    except (ValueError, RuntimeError, urllib.error.URLError) as error:
        raise SystemExit(str(error)) from None
