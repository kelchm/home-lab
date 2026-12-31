"""Optional black-box client checks against synthetic inference. All homes are disposable."""

import hashlib
import json
import os
import secrets
import subprocess
import time
from pathlib import Path

from .engine import GLM, MARKER, PARTIAL

# Docker's internal network has no route to the lab or the internet.
BASE = "http://gateway:8080"
TOKEN = "fixture"
CONTROL = """import sys,urllib.request
with urllib.request.urlopen("http://127.0.0.1:9000/"+sys.argv[1],timeout=3) as r:
    print(r.read().decode())
"""


def command(name, home, tag):
    prompt = f"Reply briefly. Test identifier {tag}"
    env = {"HOME": home, "XDG_CONFIG_HOME": home, "NO_PROXY": "gateway,localhost,127.0.0.1"}
    if name == "pi":
        env["PI_OFFLINE"] = "1"
        args = ["/tmp/pi", "--agent-dir", home, "--no-session", "--no-extensions", "--no-skills",
                "--no-context-files", "--no-mcp", "--no-tools", "--offline",
                "--provider", "fixture", "--model", GLM, "-p", prompt]
    elif name == "codex":
        env.update(CODEX_HOME=home, FIXTURE_TOKEN=TOKEN)
        args = ["/tmp/codex", "exec", "--skip-git-repo-check", "-s", "read-only",
                "-c", "model=" + GLM, "-c", "model_provider=fixture",
                "-c", 'model_providers.fixture.name="fixture"',
                "-c", f'model_providers.fixture.base_url="{BASE}/v1"',
                "-c", 'model_providers.fixture.wire_api="responses"',
                "-c", 'model_providers.fixture.env_key="FIXTURE_TOKEN"', prompt]
    elif name == "claude":
        env.update(CLAUDE_CONFIG_DIR=home, ANTHROPIC_BASE_URL=BASE, ANTHROPIC_AUTH_TOKEN=TOKEN,
                   ANTHROPIC_MODEL=GLM, CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1")
        args = ["/tmp/claude", "-p", prompt, "--tools", ""]
    else:
        env.update(HERMES_HOME=home, HERMES_NO_UPDATE_CHECK="1")
        args = ["/opt/hermes/.venv/bin/hermes", "chat", "--oneshot", "--ignore-user-config",
                "--ignore-rules", "--safe-mode", "--provider", "custom", "--model", "spark",
                "--base-url", BASE + "/v1", "--api-key", TOKEN, "--max-turns", "1", "-Q", "-q", prompt]
    return [flag for k, v in env.items() for flag in ("-e", f"{k}={v}")], args


def exercise(docker, create, engine, helper, client_dir, hermes, cases):
    def control(mode):
        result = docker("exec", engine, "python", "-c", CONTROL, mode, capture_output=True)
        return json.loads(result.stdout)

    docker("exec", "-d", engine, "python", "/tmp/probe.py", "serve")
    for _ in range(30):
        try:
            control("status")
            break
        except subprocess.CalledProcessError:
            time.sleep(.1)
    else:
        raise RuntimeError("client fixture was not ready")
    clients = {}
    if client_dir:
        cid = create("clients", helper, user=True)
        docker("start", cid, stdout=subprocess.DEVNULL)
        for name in ("pi", "codex", "claude"):
            binary = Path(client_dir) / name
            if name == "pi" and binary.is_dir():
                # Pi's standalone executable reads its version from a sibling package.json.
                docker("cp", str(binary / "package.json"), f"{cid}:/tmp/package.json")
                binary = binary / "pi"
            if binary.is_file() and os.access(binary, os.X_OK):
                docker("cp", str(binary.resolve()), f"{cid}:/tmp/{name}")
                with binary.open("rb") as stream:
                    clients[name] = cid, hashlib.file_digest(stream, "sha256").hexdigest()
    if hermes:
        clients["hermes"] = None, hermes.split("@sha256:")[1]
    if not clients:
        raise RuntimeError("no client binaries selected")
    for name, (cid, digest) in clients.items():
        version = hermes
        if name != "hermes":
            flags, args = command(name, "/tmp", "")
            result = docker("exec", "-w", "/tmp", *flags, cid, "timeout", "25", args[0], "--version",
                            capture_output=True)
            version = result.stdout.strip().splitlines()[0]
        for index, case in enumerate(cases):
            if name == "hermes":
                # Hermes can write state outside its configured home. Isolate each invocation.
                cid = create(f"hermes-{index}", hermes, user=True)
                docker("start", cid, stdout=subprocess.DEVNULL)
            home = f"/tmp/{name}-{case}-{index}"
            docker("exec", cid, "mkdir", "-p", home)
            tag = secrets.token_hex(16)
            flags, args = command(name, home, tag)
            if name == "pi":
                settings = {"providers": {"fixture": {"baseUrl": BASE + "/v1", "api": "openai-completions",
                            "apiKey": TOKEN, "models": [{"id": GLM, "contextWindow": 1048576, "maxTokens": 4096}]}}}
                docker("exec", "-i", cid, "python", "-c",
                       f"import sys;open('{home}/models.json','w').write(sys.stdin.read())", input=json.dumps(settings))
            before = control(case + "/" + tag)
            start = time.monotonic()
            limit = "40" if name == "hermes" else "25"
            result = docker("exec", "-w", home, *flags, cid, "timeout", "-k", "2", limit, *args,
                            capture_output=True, check=False)
            report = control("status")
            report["posts"] -= before["posts"]
            refusal = case in ("offline", "overload", "wake")
            report.update(client=name, version=version, sha256=digest,
                          seconds=round(time.monotonic()-start, 2), exit=result.returncode,
                          observationEnded=result.returncode in (124, 137), answer=MARKER in result.stdout,
                          partial=PARTIAL in result.stdout, reasonShown=(
                              "lab-" + case in result.stdout + result.stderr if refusal else None))
            print(json.dumps(report, sort_keys=True), flush=True)
            if not report["dispatched"] or report["unrelated"] or report["dispatched"] != report["posts"]:
                raise RuntimeError(f"cannot attribute all requests in {name} {case}")
            if case == "cut" and not report["stream"][0]:
                raise RuntimeError(f"{name} did not request a stream")
            if case == "healthy" and not (result.returncode == 0 and report["answer"] and report["accepted"]
                                          and report["posts"]):
                raise RuntimeError(f"{name} did not pass its baseline")
