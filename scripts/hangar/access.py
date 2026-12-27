#!/usr/bin/env python3
"""Add projects and machines to Hangar.

    access.py project NAME ...    create a project and let every machine write to it
    access.py closed NAME ...     create a project that no machine can open, or close one
    access.py machine NAME        create a machine, or replace its token, and save the token to a file
    access.py cancel NAME         shut a machine out at once
    access.py list                show projects, machines and their tokens

A project is a Hangar organisation. A machine is an account made here that can
read, add and update datasets in every project, but not delete them. Every
account that is neither an admin nor signed in through Kanidm counts as one.

A closed project is for data that machines must not read. Its description starts
with "Closed:", which is how this script knows it. Leaving machines out is not
enough: Hangar shows a repository to everyone who is signed in unless the
repository is private, so push with --private. `list` names any that are not.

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
from pathlib import Path

URL = os.environ.get("HANGAR_URL", "https://hangar.home.kelch.io").rstrip("/")
# Ignored by Git, because this repository is public.
TOKENS = Path(__file__).resolve().parents[2] / ".private"
CLOSED = "Closed:"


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
            shown = "/auth/reset/..." if path.startswith("/auth/reset/") else path
            sys.exit(f"{method} {shown}: HTTP {error.code} {error.read().decode(errors='replace')[:300]}")

    def every(self, path):
        cursor, items = "", []
        while True:
            page = self("GET", f"{path}{'&' if '?' in path else '?'}limit=100{cursor}")
            items += page["items"]
            if not page.get("next_cursor"):
                return items
            cursor = f"&cursor={page['next_cursor']}"


def main():
    if len(sys.argv) < 2 or sys.argv[1] not in ("project", "closed", "machine", "cancel", "list"):
        sys.exit(__doc__)
    command, names = sys.argv[1], sys.argv[2:]
    if not os.environ.get("HANGAR_ADMIN_TOKEN"):
        sys.exit("Set HANGAR_ADMIN_TOKEN to an admin-scope token first.")
    hangar = Hangar(os.environ["HANGAR_ADMIN_TOKEN"])
    machines = {u["username"]: u for u in hangar.every("/admin/users") if not u["is_admin"] and not u.get("oidc_providers")}

    def tokens_of(name):
        return [t for t in hangar.every("/admin/tokens") if t.get("username") == name]

    def shut_out(user):
        """Disable an account, then cancel its tokens, so it cannot make another meanwhile."""
        hangar("PATCH", f"/admin/users/{user['id']}", {"disabled": True})
        tokens = tokens_of(user["username"])
        for token in tokens:
            hangar("DELETE", f"/admin/tokens/{token['id']}")
        return len(tokens)

    # Upstream owners such as openai-community are reserved for mirrored models.
    orgs = [o for o in hangar.every("/admin/orgs") if not o.get("reserved_mirror")]
    closed = [o["name"] for o in orgs if o.get("description", "").startswith(CLOSED)]
    projects = [o["name"] for o in orgs if o["name"] not in closed]

    def exposed(name):
        """The repositories of a project that everyone who is signed in can read."""
        return [r["id"] for r in hangar.every(f"/repos?ns={name}") if r["visibility"] != "private"]

    if command == "list":
        print("Projects:", ", ".join(projects) or "none")
        print("Closed projects:", ", ".join(closed) or "none")
        for repository in [r for name in closed for r in exposed(name)]:
            print(f"WARNING: {repository} is in a closed project but is not private.")
        for name, user in sorted(machines.items()):
            used = [t.get("last_used_at", "never")[:16] for t in tokens_of(name)]
            state = "shut out" if user["disabled"] else f"{len(used)} token(s)" + (f", last used {', '.join(used)}" if used else "")
            print(f"Machine {name}: {state}")

    elif command == "closed" and names:
        for name in names:
            description = f"{CLOSED} no machine can open this project, and everything in it must be private."
            if name in projects:
                hangar("PATCH", f"/orgs/{name}", {"description": description})
                members = {m["username"] for m in hangar.every(f"/orgs/{name}/members")}
                for machine in members & machines.keys():
                    hangar("DELETE", f"/orgs/{name}/members/{machine}")
            elif name not in closed:
                hangar("POST", "/orgs", {"name": name, "description": description})
            print(f"{name}: closed to all {len(machines)} machine(s). Push to it with --private.")
            for repository in exposed(name):
                print(f"WARNING: {repository} is not private yet, so every machine can still read it.")

    elif command == "project" and names:
        if set(names) & set(closed):
            sys.exit(f"Closed to machines: {', '.join(sorted(set(names) & set(closed)))}. Nothing was changed.")
        for name in names:
            if name not in projects:
                hangar("POST", "/orgs", {"name": name})
            for machine in machines:
                hangar("PUT", f"/orgs/{name}/members/{machine}", {"role": "write"})
            print(f"{name}: ready, {len(machines)} machine(s) can write to it")

    elif command == "machine" and len(names) == 1:
        name = names[0]
        if name not in machines:
            machines[name] = hangar("POST", "/admin/users", {"username": name})
        user = machines[name]
        path = TOKENS / f"hangar-{name}.token"
        if path.exists():
            sys.exit(f"{path} is still there. Move or delete it first.")
        old = shut_out(user)
        hangar("PATCH", f"/admin/users/{user['id']}", {"disabled": False})
        for project in projects:
            hangar("PUT", f"/orgs/{project}/members/{name}", {"role": "write"})
        # Only the account itself can make its token, so set a password that is
        # used once and thrown away.
        password = secrets.token_urlsafe(32)
        link = hangar("POST", f"/admin/users/{user['id']}/reset-link")
        account = Hangar()
        account("POST", urllib.parse.urlsplit(link["url"]).path, {"password": password})
        account("POST", "/auth/login", {"username": name, "password": password})
        token = account("POST", "/me/tokens", {"name": name, "scope": "write"})["secret"]
        TOKENS.mkdir(mode=0o700, exist_ok=True)
        with open(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as file:
            file.write(token + "\n")
        print(f"{name}: can write to {len(projects)} project(s), {old} earlier token(s) cancelled.")
        print(f"Its token is in {path}. Move it to the machine and delete it here.")

    elif command == "cancel" and len(names) == 1:
        if names[0] not in machines:
            sys.exit(f"No machine called {names[0]}.")
        count = shut_out(machines[names[0]])
        print(f"{names[0]}: shut out, {count} token(s) cancelled. 'machine {names[0]}' lets it back in.")

    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main()
