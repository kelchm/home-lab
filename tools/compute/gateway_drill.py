#!/usr/bin/env python3
"""Run the pinned standalone gateway against mock engines on a private Docker network."""

import argparse
import copy
import json
import os
import secrets
import subprocess
import tempfile
from contextlib import ExitStack
from pathlib import Path

from gateway.engine import CHAT, GLM, MESSAGES, MUSE, PORTS, RESPONSES
from queue_policy import APPS, manifest, require, yaml_documents

ROOT = Path(__file__).resolve().parent
INFERENCE = APPS / "inference"
HELPER = "docker.io/library/python:3.13-slim@sha256:8ecf205d1da0963036b80808e1d91b2a92c6eb305ecf9e663b5b4934e33d0f1f"
DRAIN_ENV = {"CONNECTION_MIN_TERMINATION_DEADLINE": "10s", "CONNECTION_TERMINATION_DEADLINE": "300s"}


def matches(paths, path):
    for rule in paths:
        value = rule["value"]
        if path == value or (rule["type"] == "PathPrefix" and path.startswith(value.rstrip("/") + "/")):
            return True
    return False


def settings():
    gateway = INFERENCE / "agentgateway/app"
    app = manifest(gateway / "helmrelease.yaml")["spec"]["values"]["controllers"]["agentgateway"]
    image = app["containers"]["app"]["image"]
    require(image["repository"] == "ghcr.io/agentgateway/agentgateway" and "@sha256:" in image["tag"],
            "expected a pinned gateway image")
    require(app["replicas"] == 2, "check the handoff exercise for a changed replica count")
    require(DRAIN_ENV.items() <= app["containers"]["app"]["env"].items(), "recheck gateway drain intervals")
    config, = yaml_documents(manifest(gateway / "configmap.yaml")["data"]["config.yaml"])
    llm = config["llm"]
    require("retry" not in llm["policies"], "unexpected gateway retry policy")
    # Do not mount a checkout, a real credential, or any Kubernetes client config.
    llm["policies"]["apiKey"]["keys"] = [
        {"key": "fixture", "metadata": {"client": "drill"}, "allowedModels": [GLM, MUSE, "spark"]}]
    require({m["name"] for m in llm["models"]} == set(PORTS), "add a fixture for the new engine")
    for model in llm["models"]:
        model["params"] = {"baseUrl": f"http://engine:{PORTS[model['name']]}/v1", "apiKey": "mock"}
    route, = manifest(INFERENCE / "ingress/app/httproute.yaml")["spec"]["rules"]
    check_route(route)
    return image["repository"] + ":" + image["tag"], config


def check_route(route):
    require(set(route) == {"matches", "backendRefs", "timeouts"}, "unexpected HTTPRoute policy")
    require(route["timeouts"] == {"request": "0s", "backendRequest": "0s"}, "recheck long request timeouts")
    require(route["backendRefs"] == [{"name": "agentgateway", "port": 8080}], "unexpected route backend")
    paths = [m["path"] for m in route["matches"]]
    require(all(matches(paths, p) for p in (CHAT, MESSAGES, RESPONSES, "/v1/models", "/v1/completions")),
            "missing API path")
    require(not any(matches(paths, p) for p in ("/metrics", "/v1/load", "/health", "/v1/tokenize")),
            "internal route exposed")
    require(not matches(paths, "/v1/messages/count_tokens"), "recheck count_tokens support")


def docker(*args, **kw):
    return subprocess.run(["docker", *args], check=kw.pop("check", True), text=True, timeout=180, **kw)


def rollout(engine, peer, cfg, path):
    """Run two configurations concurrently, then terminate the changed peer mid-stream."""
    changed = copy.deepcopy(cfg)
    changed["llm"]["policies"]["apiKey"]["keys"][0]["allowedModels"].remove("spark")
    path.write_text(json.dumps(changed))
    docker("cp", str(path), peer + ":/fixture.json")
    with subprocess.Popen(["docker", "exec", "-i", engine, "python", "-u", "/tmp/probe.py", "drain"],
                          text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as probe:
        try:
            require(probe.stdout.readline().strip() == "streaming", "reload or stream setup failed")
            docker("kill", "--signal=TERM", peer, stdout=subprocess.DEVNULL)
            out, _ = probe.communicate("terminating\n", timeout=30)
            require(probe.returncode == 0, "gateway shutdown interrupted the stream")
            print(out, end="")
        finally:
            if probe.poll() is None:
                probe.kill()
    require(docker("wait", peer, capture_output=True).stdout.strip() == "0", "unclean shutdown")
    path.write_text(json.dumps(cfg))
    docker("cp", str(path), peer + ":/fixture.json")
    docker("start", peer, stdout=subprocess.DEVNULL)
    docker("exec", engine, "python", "-u", "/tmp/probe.py", "restarted")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config-only", action="store_true", help="check the repo inputs without Docker")
    parser.add_argument("--clients", type=Path, help="directory of trusted native Linux pi, codex or claude binaries")
    parser.add_argument("--hermes", action="store_true", help="also test the pinned Hermes container")
    parser.add_argument("--cases", nargs="+", choices=("healthy", "pause", "wake", "drop", "cut", "overload", "offline"),
                        default=["healthy", "pause", "wake", "drop", "cut", "overload", "offline"])
    args = parser.parse_args()
    image, cfg = settings()
    print(f"PASS  Static HTTPRoute paths and fixture config for {image}", flush=True)
    if args.config_only:
        return
    endpoint = docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}", capture_output=True)
    require(endpoint.stdout.strip().startswith("unix://") and not os.environ.get("DOCKER_HOST"),
            "run with local Docker")
    name = "gw-test-" + secrets.token_hex(6)
    with tempfile.TemporaryDirectory() as temp, ExitStack() as stack:
        def create(alias, ref, *args, user=False, env=None):
            flags = [item for key, value in (env or {}).items() for item in ("-e", f"{key}={value}")]
            if user:
                flags = ["--user", "1000:1000", "--init", "--entrypoint", "sleep"]
                args = ("1800",)
            cid = docker("create", "--name", name + "-" + alias, "--network", name,
                         "--network-alias", alias, "--cpus", "1", "--memory", "1536m", *flags, ref,
                         *args, stdout=subprocess.PIPE).stdout.strip()
            stack.callback(docker, "rm", "-f", cid, stdout=subprocess.DEVNULL)
            return cid

        docker("network", "create", "--internal", name, stdout=subprocess.DEVNULL)
        stack.callback(docker, "network", "rm", name, stdout=subprocess.DEVNULL)
        engine = create("engine", HELPER, "sleep", "1800")
        for file in ("engine.py", "probe.py"):
            docker("cp", str(ROOT / "gateway" / file), f"{engine}:/tmp/{file}")
        docker("start", engine, stdout=subprocess.DEVNULL)
        for alias in ("gateway", "peer", "unsafe", "gated"):
            fixture = copy.deepcopy(cfg)
            if alias == "unsafe":
                fixture["llm"]["policies"]["retry"] = {"attempts": 1, "backoff": "1s", "codes": []}
            if alias == "gated":
                fixture["llm"]["policies"]["extAuthz"] = {
                    "host": "engine:8003", "failureMode": "deny",
                    "includeRequestHeaders": ["x-request-id"],
                    "protocol": {"http": {"path": '"/admit"', "body": "llm.requestModel"}},
                }
            path = Path(temp) / "fixture.json"
            path.write_text(json.dumps(fixture))
            path.chmod(0o644)
            cid = create(alias, image, "-f", "/fixture.json", env=DRAIN_ENV)
            if alias == "peer":
                peer = cid
            docker("cp", str(path), cid + ":/fixture.json")
            docker("start", cid, stdout=subprocess.DEVNULL)
        docker("exec", engine, "python", "-u", "/tmp/probe.py")
        rollout(engine, peer, cfg, path)
        if args.clients or args.hermes:
            from gateway.clients import exercise
            hermes = None
            if args.hermes:
                services = manifest(ROOT.parents[1] / "proxmox/guests/hermes-1/compose.yaml")["services"]
                hermes, = [s["image"] for s in services.values()
                           if s.get("image", "").startswith("nousresearch/hermes-agent:")]
                require("@sha256:" in hermes, "Hermes must be pinned")
            exercise(docker, create, engine, HELPER, args.clients, hermes, args.cases)


if __name__ == "__main__":
    main()
