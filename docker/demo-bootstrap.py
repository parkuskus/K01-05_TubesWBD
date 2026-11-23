#!/usr/bin/env python3
"""Idempotently register default custom demo databases and admin group access via the API."""

import http.cookiejar
import json
import os
import time
import urllib.error
import urllib.request


class Client:
    def __init__(self, base_url: str, origin: str, username: str, password: str) -> None:
        self.base_url = base_url.rstrip("/")
        self.origin = origin.rstrip("/")
        self.username = username
        self.password = password
        self.opener = urllib.request.build_opener(
            urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar())
        )
        self.csrf_token = ""
        self.login()

    def call(self, method: str, path: str, body=None, retry: bool = True):
        headers = {"Origin": self.origin, "X-CSRF-Token": self.csrf_token}
        data = None
        if body is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(body).encode("utf-8")
        req = urllib.request.Request(
            f"{self.base_url}/api/v1{path}",
            method=method,
            headers=headers,
            data=data,
        )
        try:
            with self.opener.open(req, timeout=15) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as err:
            # Adding/changing group memberships revokes the user's current session by design.
            if err.code == 401 and retry:
                self.login()
                return self.call(method, path, body, retry=False)
            detail = err.read().decode("utf-8", errors="replace")
            raise RuntimeError(f"API {method} {path} failed with HTTP {err.code}: {detail}") from None
        return json.loads(raw)["data"] if raw else None

    def login(self) -> None:
        self.opener = urllib.request.build_opener(
            urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar())
        )
        self.csrf_token = self.call("GET", "/csrf", retry=False)["csrf_token"]
        self.call(
            "POST",
            "/auth/login",
            {"username": self.username, "password": self.password},
            retry=False,
        )
        self.csrf_token = self.call("GET", "/csrf", retry=False)["csrf_token"]


def wait_for_api(base_url: str) -> None:
    for _ in range(30):
        try:
            with urllib.request.urlopen(f"{base_url.rstrip('/')}/api/v1/csrf", timeout=3) as r:
                if r.status == 200:
                    return
        except Exception:
            time.sleep(1)
    raise RuntimeError("Web API did not become reachable in time")


def main() -> None:
    if os.environ.get("DEMO_SEED_CUSTOM_DBS", "true").lower() in {"0", "false", "no"}:
        print("DEMO_SEED_CUSTOM_DBS is disabled; skipping default custom database setup.")
        return

    base_url = os.environ.get("DEMO_API_BASE_URL", "http://127.0.0.1:8080")
    origin = os.environ.get("DEMO_FRONTEND_ORIGIN", "http://localhost:3000")
    admin_user = os.environ.get("DEMO_ADMIN_USERNAME", "admin")
    admin_pass = os.environ.get("DEMO_ADMIN_PASSWORD", "admin12345")
    target_user = os.environ.get("DEMO_TARGET_USER", "platform_app")
    target_pass = os.environ.get("DEMO_TARGET_PASSWORD", "demo_app_password_2026")

    wait_for_api(base_url)
    client = Client(base_url, origin, admin_user, admin_pass)

    existing_conns = client.call("GET", "/connections")["connections"]
    existing_groups = client.call("GET", "/groups")["groups"]

    # Skip if connections are already registered so user changes stay untouched on container restarts.
    if existing_conns:
        print(
            f"Platform already has {len(existing_conns)} connection(s); skipping default bootstrap."
        )
        return

    users = client.call("GET", "/users")["users"]
    admin_id = next(u["id"] for u in users if u["username"] == admin_user)

    demo_group = next((g for g in existing_groups if g["name"] == "Tim Admin Demo"), None)
    if demo_group is None:
        if existing_groups:
            print(
                f"Platform already has {len(existing_groups)} custom group(s); skipping default bootstrap."
            )
            return
        demo_group = client.call("POST", "/groups", {"name": "Tim Admin Demo"})

    group_id = demo_group["id"]
    client.call("PUT", f"/groups/{group_id}/members/{admin_id}")
    client.call("PUT", f"/groups/{group_id}/leader", {"user_id": admin_id})

    specs = [
        {
            "name": "Toko Online DB",
            "database": "target_demo_a",
            "grant": True,
        },
        {
            "name": "Analytics Events DB",
            "database": "target_demo_b",
            "grant": True,
        },
        {
            "name": "Legacy M1 Store",
            "database": "target_demo_m1",
            "grant": True,
        },
    ]

    for spec in specs:
        created = client.call(
            "POST",
            "/connections",
            {
                "name": spec["name"],
                "host": "127.0.0.1",
                "port": 5432,
                "database": spec["database"],
                "username": target_user,
                "password": target_pass,
                "ssl_mode": "disable",
            },
        )["connection"]
        if spec["grant"]:
            client.call("PUT", f"/groups/{group_id}/grants/{created['id']}", {"level": 2})
        print(f"Registered custom database id={created['id']} name={spec['name']} db={spec['database']}")

    print("Default custom databases and Tim Admin Demo group grant are ready.")


if __name__ == "__main__":
    main()
