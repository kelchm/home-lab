#!/usr/bin/env python3
"""Add projects and machines to Hangar.

    access.py project NAME ...    create a project and let every machine write to it
    access.py machine NAME        create or renew a machine, and save its token to a file
    access.py cancel NAME         cancel a machine's tokens at once
    access.py list                show projects, machines and their tokens

A project is a Hangar organisation. A machine is a local account that can
read, add and update datasets in every project, but not delete them.

Set HANGAR_URL (default https://hangar.home.kelch.io) and HANGAR_ADMIN_TOKEN,
an admin-scope token from Settings, Tokens.
"""
import http.cookiejar
import json
import os
import secrets
import sys
import urllib.error
import urllib.parse
import urllib.request

URL = os.environ.get("HANGAR_URL", "https://hangar.home.kelch.io").rstrip("/")
# Accounts made here carry this address, which is how the script tells them from people.
DOMAIN = "machines.invalid"


class Hangar:
    def __init__(self, token=None):
        self.token = token
        self.cookies = http.cookiejar.CookieJar()
        self.http = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.cookies))

    def __call__(self, method, path, body=None):
        headers = {"Content-Type": "application/json", "Origin": URL}
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        for cookie in self.cookies:
            if "csrf" in cookie.name.lower():
                headers["X-CSRF-Token"] = cookie.value
        data = None if body is None else json.dumps(body).encode()
        # Password reset links live outside the API's prefix.
        base = URL if path.startswith("/auth/reset/") else f"{URL}/api/hangar/v1"
        request = urllib.request.Request(base + path, data, headers, method=method)
        try:
            with self.http.open(request) as response:
                return json.loads(response.read() or "null")
        except urllib.error.HTTPError as error:
            sys.exit(f"{method} {path}: HTTP {error.code} {error.read().decode(errors='replace')[:300]}")

    def every(self, path):
        cursor, items = "", []
        while True:
            page = self("GET", f"{path}{'&' if '?' in path else '?'}limit=100{cursor}")
            items += page["items"]
            if not page.get("next_cursor"):
                return items
            cursor = f"&cursor={page['next_cursor']}"


def main():
    if len(sys.argv) < 2 or sys.argv[1] not in ("project", "machine", "cancel", "list"):
        sys.exit(__doc__)
    command, names = sys.argv[1], sys.argv[2:]
    if not os.environ.get("HANGAR_ADMIN_TOKEN"):
        sys.exit("Set HANGAR_ADMIN_TOKEN to an admin-scope token first.")
    hangar = Hangar(os.environ["HANGAR_ADMIN_TOKEN"])
    machines = {u["username"]: u for u in hangar.every("/admin/users") if u.get("email", "").endswith("@" + DOMAIN)}
    # Upstream owners such as openai-community are reserved for mirrored models.
    projects = [o["name"] for o in hangar.every("/admin/orgs") if not o.get("reserved_mirror")]

    if command == "list":
        tokens = hangar.every("/admin/tokens")
        print("Projects:", ", ".join(projects) or "none")
        for name in sorted(machines):
            used = [t.get("last_used_at", "never")[:16] for t in tokens if t.get("username") == name]
            print(f"Machine {name}: {len(used)} token(s)" + (f", last used {', '.join(used)}" if used else ""))

    elif command == "project" and names:
        for name in names:
            if name not in projects:
                hangar("POST", "/orgs", {"name": name})
            for machine in machines:
                hangar("PUT", f"/orgs/{name}/members/{machine}", {"role": "write"})
            print(f"{name}: ready, {len(machines)} machine(s) can write to it")

    elif command == "machine" and len(names) == 1:
        name = names[0]
        if name not in machines:
            machines[name] = hangar("POST", "/admin/users", {"username": name, "email": f"{name}@{DOMAIN}"})
        for project in projects:
            hangar("PUT", f"/orgs/{project}/members/{name}", {"role": "write"})
        # Only the account itself can make its token, so set a password that is
        # used once and thrown away.
        password = secrets.token_urlsafe(32)
        link = hangar("POST", f"/admin/users/{machines[name]['id']}/reset-link")
        account = Hangar()
        account("POST", urllib.parse.urlsplit(link["url"]).path, {"password": password})
        account("POST", "/auth/login", {"username": name, "password": password})
        token = account("POST", "/me/tokens", {"name": name, "scope": "write"})["secret"]
        path = os.path.abspath(f"hangar-{name}.token")
        with open(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as file:
            file.write(token + "\n")
        print(f"{name}: can write to {len(projects)} project(s). Token saved in {path}; move it to the machine and delete it here.")

    elif command == "cancel" and len(names) == 1:
        if names[0] not in machines:
            sys.exit(f"No machine called {names[0]}.")
        mine = [t for t in hangar.every("/admin/tokens") if t.get("username") == names[0]]
        for token in mine:
            hangar("DELETE", f"/admin/tokens/{token['id']}")
        print(f"{names[0]}: {len(mine)} token(s) cancelled")

    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main()
