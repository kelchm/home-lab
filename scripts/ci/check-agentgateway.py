#!/usr/bin/env python3
"""Verify standalone agentgateway config, single dispatch, cut streams, and graceful drain."""

import argparse
import copy
import http.client
import json
import os
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

_HERE = Path(__file__).resolve()
ROOT = _HERE.parents[2] if len(_HERE.parents) > 2 else _HERE.parent
INFERENCE = ROOT / "kubernetes/apps/inference"
HELPER_IMAGE = "docker.io/library/python:3.13-slim@sha256:8ecf205d1da0963036b80808e1d91b2a92c6eb305ecf9e663b5b4934e33d0f1f"
DRAIN_ENV = {"CONNECTION_MIN_TERMINATION_DEADLINE": "10s", "CONNECTION_TERMINATION_DEADLINE": "300s"}

CHAT = "/v1/chat/completions"
RESPONSES = "/v1/responses"
MESSAGES = "/v1/messages"
MARKER = "GW_REG_COMPLETE"
PARTIAL = "GW_REG_PARTIAL"
HEADERS = {
    "Authorization": "Bearer fixture",
    "Content-Type": "application/json",
    "anthropic-version": "2023-06-01",
}
USAGE = {"input_tokens": 3, "output_tokens": 1}
CHAT_USAGE = {"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4}


def require(cond, message):
    if not cond:
        raise ValueError(message)


def has_key(obj, key):
    if isinstance(obj, dict):
        return key in obj or any(has_key(v, key) for v in obj.values())
    if isinstance(obj, list):
        return any(has_key(v, key) for v in obj)
    return False


def load_yaml_docs(text):
    proc = subprocess.run(["yq", "-o=json", "."], input=text, text=True, capture_output=True, check=True)
    decoder = json.JSONDecoder()
    docs, pos, raw = [], 0, proc.stdout
    while True:
        while pos < len(raw) and raw[pos].isspace():
            pos += 1
        if pos >= len(raw):
            break
        obj, pos = decoder.raw_decode(raw, pos)
        if obj is not None:
            docs.append(obj)
    return docs


def load_manifest(path):
    docs = load_yaml_docs(Path(path).read_text())
    require(len(docs) == 1, f"expected single YAML document in {path}")
    return docs[0]


def matches(paths, path):
    for rule in paths:
        value = rule["value"]
        if path == value or (rule["type"] == "PathPrefix" and path.startswith(value.rstrip("/") + "/")):
            return True
    return False


def check_route(route):
    require(set(route) == {"matches", "backendRefs", "timeouts"}, "unexpected HTTPRoute policy")
    require(route["timeouts"] == {"request": "0s", "backendRequest": "0s"}, "recheck long request timeouts")
    require(route["backendRefs"] == [{"name": "agentgateway", "port": 8080}], "unexpected route backend")
    paths = [m["path"] for m in route["matches"]]
    require(
        all(matches(paths, p) for p in (CHAT, MESSAGES, RESPONSES, "/v1/models", "/v1/completions")),
        "missing API path",
    )
    require(
        not any(matches(paths, p) for p in ("/metrics", "/v1/load", "/health", "/v1/tokenize")),
        "internal route exposed",
    )
    require(not matches(paths, "/v1/messages/count_tokens"), "recheck count_tokens support")


def load_settings(inference_dir=INFERENCE):
    gateway = inference_dir / "agentgateway/app"
    app = load_manifest(gateway / "helmrelease.yaml")["spec"]["values"]["controllers"]["agentgateway"]
    image = app["containers"]["app"]["image"]
    require(
        image["repository"] == "ghcr.io/agentgateway/agentgateway" and "@sha256:" in image["tag"],
        "expected a pinned agentgateway image",
    )
    require(app["replicas"] >= 2, "expected at least 2 agentgateway replicas")
    env = app["containers"]["app"]["env"]
    require(DRAIN_ENV.items() <= env.items(), "recheck gateway drain intervals")

    config_docs = load_yaml_docs(load_manifest(gateway / "configmap.yaml")["data"]["config.yaml"])
    require(len(config_docs) == 1, "expected single gateway config document")
    config = config_docs[0]
    llm = config["llm"]
    require(not has_key(config, "retry"), "unexpected gateway retry policy")

    models = llm["models"]
    virtual = llm["virtualModels"]
    require(bool(models) and bool(virtual), "expected configured models and virtualModels")

    ports = {}
    formats = {}
    for idx, model in enumerate(models):
        name = model["name"]
        port = 8001 + idx
        ports[name] = port
        custom = model.get("provider", {}).get("custom", {})
        formats[name] = sorted(f["type"] for f in custom.get("formats", []))
        model["params"] = {"baseUrl": f"http://engine:{port}/v1", "apiKey": "mock"}

    catalog = [v["name"] for v in virtual]
    targets = {}
    for v in virtual:
        weighted = v.get("routing", {}).get("weighted", {}).get("targets", [])
        require(len(weighted) >= 1, f"virtualModel {v['name']} has no targets")
        targets[v["name"]] = [t["model"] for t in weighted]

    # Replace real key hashes/secrets with one synthetic fixture credential.
    llm["policies"]["apiKey"]["keys"] = [
        {"key": "fixture", "metadata": {"client": "ci-regression"}, "allowedModels": catalog}
    ]

    route, = load_manifest(inference_dir / "ingress/app/httproute.yaml")["spec"]["rules"]
    check_route(route)

    plan = {"ports": ports, "formats": formats, "catalog": catalog, "targets": targets}
    return image["repository"] + ":" + image["tag"], config, plan


def terminal(path, body):
    data = [line[6:].strip() for line in body.splitlines() if line.startswith("data: ")]
    if not data:
        return False
    if path == CHAT:
        return data[-1] == "[DONE]"
    expected = "message_stop" if path == MESSAGES else "response.completed"
    try:
        last = json.loads(data[-1])
        return last.get("type") == expected and (path != RESPONSES or last["response"]["status"] == "completed")
    except (ValueError, KeyError, TypeError, AttributeError):
        return False


def interrupted(result):
    return result["status"] == 200 and result["partial"] and not result["terminal"] and not result["complete"]


# ---------------------------------------------------------------------------
# In-container mock engines and protocol probes
# ---------------------------------------------------------------------------
class Scenario:
    def __init__(self, mode):
        self.mode = mode
        self.calls = []
        self.first_chunk = threading.Event()
        self.release = threading.Event()
        self.lock = threading.Lock()

    def dispatch(self, path, model, port, stream):
        with self.lock:
            case = self.mode
            if self.calls and case in ("drop", "cut", "drain"):
                case = "healthy"
            call = {"path": path, "model": model, "port": port, "stream": stream, "accepted": False, "completed": False}
            self.calls.append(call)
            return case, call


def mock_answer(path, model):
    if path == MESSAGES:
        return {
            "id": "msg_1", "type": "message", "model": model, "role": "assistant",
            "stop_reason": "end_turn", "stop_sequence": None,
            "content": [{"type": "text", "text": MARKER}], "usage": USAGE,
        }
    if path == RESPONSES:
        item = {
            "id": "msg_1", "type": "message", "status": "completed", "role": "assistant",
            "content": [{"type": "output_text", "text": MARKER, "annotations": []}],
        }
        return {
            "id": "resp_1", "object": "response", "model": model, "status": "completed", "created_at": 1,
            "output": [item],
            "usage": {**USAGE, "total_tokens": 4, "input_tokens_details": {"cached_tokens": 0},
                      "output_tokens_details": {"reasoning_tokens": 0}},
        }
    choice = {"index": 0, "message": {"role": "assistant", "content": MARKER}, "finish_reason": "stop"}
    return {"id": "chatcmpl-1", "object": "chat.completion", "model": model, "created": 1,
            "choices": [choice], "usage": CHAT_USAGE}


def mock_events(path, model):
    full = mock_answer(path, model)
    if path == MESSAGES:
        start = {**full, "content": [], "stop_reason": None, "usage": {**USAGE, "output_tokens": 0}}
        for name, data in (
            ("message_start", {"message": start}),
            ("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}),
            ("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": MARKER}}),
            ("content_block_stop", {"index": 0}),
            ("message_delta", {"delta": {"stop_reason": "end_turn", "stop_sequence": None}, "usage": {"output_tokens": 1}}),
            ("message_stop", {}),
        ):
            yield name, {"type": name, **data}
    elif path == RESPONSES:
        item = full["output"][0]
        for i, (name, data) in enumerate((
            ("response.created", {"response": {**full, "status": "in_progress", "output": [], "usage": None}}),
            ("response.output_item.added", {"output_index": 0, "item": {**item, "content": [], "status": "in_progress"}}),
            ("response.output_text.delta", {"item_id": item["id"], "output_index": 0, "content_index": 0, "delta": MARKER}),
            ("response.output_item.done", {"output_index": 0, "item": item}),
            ("response.completed", {"response": full}),
        )):
            yield name, {"type": name, "sequence_number": i, **data}
    else:
        for delta, reason in (({"role": "assistant", "content": MARKER}, None), ({}, "stop")):
            yield None, {
                "id": full["id"], "object": "chat.completion.chunk", "model": model, "created": 1,
                "choices": [{"index": 0, "delta": delta, "finish_reason": reason}],
            }
        yield None, "[DONE]"


class MockBackend(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _read_body(self):
        if self.headers.get("Transfer-Encoding", "").lower() != "chunked":
            return self.rfile.read(int(self.headers.get("Content-Length", 0)))
        chunks = []
        while True:
            size = int(self.rfile.readline().split(b";")[0], 16)
            if not size:
                self.rfile.readline()
                return b"".join(chunks)
            chunks.append(self.rfile.read(size))
            self.rfile.read(2)

    def _reply_json(self, data, status=200):
        body = json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _drop(self):
        self.close_connection = True
        self.connection.shutdown(socket.SHUT_RDWR)
        self.connection.close()

    def do_POST(self):
        req = json.loads(self._read_body())
        path = self.path.partition("?")[0]
        model = req.get("model", "")
        scenario = self.server.scenario
        mode, call = scenario.dispatch(path, model, self.server.server_port, bool(req.get("stream")))
        call["accepted"] = True
        if mode == "drop":
            return self._drop()
        try:
            if req.get("stream"):
                self.send_response(200)
                self.send_header("content-type", "text/event-stream")
                self.send_header("transfer-encoding", "chunked")
                self.end_headers()
                for kind, event in mock_events(path, model):
                    line = ("event: " + kind + "\n") if kind else ""
                    line += "data: " + (event if isinstance(event, str) else json.dumps(event)) + "\n\n"
                    if mode == "cut":
                        line = line.replace(MARKER, PARTIAL)
                    chunk = line.encode()
                    self.wfile.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
                    self.wfile.flush()
                    if PARTIAL in line:
                        time.sleep(0.1)
                        return self._drop()
                    if mode == "drain" and MARKER in line:
                        scenario.first_chunk.set()
                        if not scenario.release.wait(35):
                            return self._drop()
                self.wfile.write(b"0\r\n\r\n")
            else:
                self._reply_json(mock_answer(path, model))
            call["completed"] = True
        except (BrokenPipeError, ConnectionResetError):
            self.close_connection = True


class Engines:
    def __init__(self, ports):
        self.servers = [ThreadingHTTPServer(("0.0.0.0", p), MockBackend) for p in ports.values()]
        self.reset("healthy")
        for srv in self.servers:
            threading.Thread(target=srv.serve_forever, daemon=True).start()

    def reset(self, mode):
        scenario = Scenario(mode)
        for srv in self.servers:
            srv.scenario = scenario
        return scenario


def send_request(host, path, model=None, stream=False, timeout=10, port=8080):
    conn = http.client.HTTPConnection(host, port, timeout=timeout)
    try:
        if path in ("/healthz/ready", "/v1/models"):
            conn.request("GET", path, headers=HEADERS)
        else:
            params = (
                {"input": "probe", "max_output_tokens": 16}
                if path == RESPONSES
                else {"messages": [{"role": "user", "content": "probe"}], "max_tokens": 16}
            )
            conn.request("POST", path, json.dumps(dict(model=model, stream=stream, **params)), HEADERS)
        resp = conn.getresponse()
        truncated = False
        try:
            raw = resp.read()
        except (http.client.IncompleteRead, ConnectionResetError) as exc:
            raw = getattr(exc, "partial", b"")
            truncated = True
        body = raw.decode(errors="replace")
        ended = terminal(path, body) if stream else None
        complete = resp.status == 200 and MARKER in body and not truncated and (not stream or ended)
        result = {"status": resp.status, "complete": complete, "truncated": truncated,
                  "terminal": ended, "partial": PARTIAL in body}
        if path == "/v1/models" and resp.status == 200:
            result["models"] = [m["id"] for m in json.loads(raw)["data"]]
        return result
    finally:
        conn.close()


def wait_ready(host):
    for _ in range(80):
        try:
            if send_request(host, "/healthz/ready", timeout=1, port=15021)["status"] == 200:
                return
        except OSError:
            pass
        time.sleep(0.2)
    raise RuntimeError(f"{host} failed readiness")


def run_probes(plan):
    catalog = plan["catalog"]
    ports = plan["ports"]
    formats = plan["formats"]
    targets = plan["targets"]

    # 1. Readiness and catalog ordering before any backend is listening.
    for gw in ("gateway", "peer", "unsafe"):
        wait_ready(gw)
        models = send_request(gw, "/v1/models").get("models", [])
        require(models == catalog, f"unexpected catalog on {gw}: {models} != {catalog}")
    print(f"PASS  Readiness and ordered catalog ({', '.join(catalog)}) served without engines", flush=True)

    engines = Engines(ports)

    # 2. Healthy streaming and non-streaming dispatch across all configured virtual models and formats.
    for gw in ("gateway", "peer"):
        for vname in catalog:
            expected_models = set(targets[vname])
            for path in (CHAT, MESSAGES, RESPONSES):
                for stream in (False, True):
                    s = engines.reset("healthy")
                    reply = send_request(gw, path, vname, stream)
                    require(reply["complete"] and len(s.calls) == 1, (gw, vname, path, stream, reply))
                    call = s.calls[0]
                    actual = call["model"]
                    require(actual in expected_models and call["port"] == ports[actual], (vname, call))
                    expected_path = (
                        RESPONSES if path == RESPONSES and "responses" in formats[actual] else
                        MESSAGES if path == MESSAGES and "messages" in formats[actual] else
                        CHAT
                    )
                    require(call["path"] == expected_path, (vname, path, expected_path, call))
    print("PASS  All configured models and aliases across Chat, Messages, and native/translated Responses", flush=True)

    # 3. Cut stream after first text delta must never register as complete.
    first_model = catalog[0]
    for path in (CHAT, MESSAGES, RESPONSES):
        s = engines.reset("cut")
        r = send_request("gateway", path, first_model, stream=True)
        require(interrupted(r) and len(s.calls) == 1, (path, r))
    print("PASS  Cut streams detected as incomplete despite HTTP 200", flush=True)

    # 4. Single dispatch on pre-header drop after acceptance; retry negative control double-dispatches.
    for path in (CHAT, MESSAGES, RESPONSES):
        for host in ("gateway", "peer", "unsafe"):
            s = engines.reset("drop")
            reply = send_request(host, path, first_model)
            accepted = sum(c["accepted"] for c in s.calls)
            if host == "unsafe":
                require(accepted == 2 and reply["complete"], f"expected retry replay on {path}: {s.calls}")
            else:
                require(accepted == 1 and not reply["complete"], f"unexpected replay on {host}/{path}: {s.calls}")
    print("PASS  Baseline dispatched once on pre-header drop; retry negative control double-dispatched", flush=True)


def run_drain(plan):
    engines = Engines(plan["ports"])
    first_model = plan["catalog"][0]
    second_model = plan["catalog"][-1]
    s = engines.reset("drain")
    with ThreadPoolExecutor(1) as pool:
        active = pool.submit(send_request, "peer", CHAT, first_model, True, 25)
        try:
            require(s.first_chunk.wait(4), "drain stream never started")
            print("streaming", flush=True)
            require(sys.stdin.readline().strip() == "terminating", "missing SIGTERM handshake")
            require(send_request("gateway", CHAT, second_model)["complete"], "surviving replica failed during drain")
            # Outlast CONNECTION_MIN_TERMINATION_DEADLINE (10s).
            time.sleep(11)
            require(not active.done(), "peer exited before active stream finished")
        finally:
            s.release.set()
        require(active.result()["complete"] and len(s.calls) == 2, "drained stream lost or repeated")
    print("PASS  Active stream completed across SIGTERM drain while peer served new work", flush=True)


# ---------------------------------------------------------------------------
# Host orchestrator
# ---------------------------------------------------------------------------
def docker(*args, **kw):
    return subprocess.run(["docker", *args], check=kw.pop("check", True), text=True, timeout=180, **kw)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config-only", action="store_true", help="validate repo manifests without Docker")
    parser.add_argument("--in-container", choices=("probe", "drain"), help=argparse.SUPPRESS)
    args = parser.parse_args()

    if args.in_container:
        plan = json.loads(Path("/tmp/plan.json").read_text())
        if args.in_container == "probe":
            run_probes(plan)
        else:
            run_drain(plan)
        return

    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))

    image, cfg, plan = load_settings()
    print(f"PASS  Static HTTPRoute and agentgateway policy checks for {image}", flush=True)
    if args.config_only:
        return

    endpoint = docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}", capture_output=True)
    require(endpoint.stdout.strip().startswith("unix://") and not os.environ.get("DOCKER_HOST"),
            "run against a local Docker daemon")

    name = "gw-reg-" + secrets.token_hex(6)
    with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
        def create(alias, ref, *cmd, env=None):
            flags = [item for k, v in (env or {}).items() for item in ("-e", f"{k}={v}")]
            cid = docker(
                "create", "--name", f"{name}-{alias}", "--network", name,
                "--network-alias", alias, "--cpus", "1", "--memory", "1536m", *flags, ref, *cmd,
                stdout=subprocess.PIPE,
            ).stdout.strip()
            stack.callback(docker, "rm", "-f", cid, stdout=subprocess.DEVNULL)
            return cid

        docker("network", "create", "--internal", name, stdout=subprocess.DEVNULL)
        stack.callback(docker, "network", "rm", name, stdout=subprocess.DEVNULL)

        engine = create("engine", HELPER_IMAGE, "sleep", "600")
        plan_path = Path(tmp) / "plan.json"
        plan_path.write_text(json.dumps(plan))
        docker("cp", str(Path(__file__).resolve()), f"{engine}:/tmp/check.py")
        docker("cp", str(plan_path), f"{engine}:/tmp/plan.json")
        docker("start", engine, stdout=subprocess.DEVNULL)

        peer_cid = None
        for alias in ("gateway", "peer", "unsafe"):
            fixture = copy.deepcopy(cfg)
            if alias == "unsafe":
                fixture["llm"]["policies"]["retry"] = {"attempts": 1, "backoff": "1s", "codes": []}
            cfg_path = Path(tmp) / f"{alias}.json"
            cfg_path.write_text(json.dumps(fixture))
            cfg_path.chmod(0o644)
            cid = create(alias, image, "-f", "/fixture.json", env=DRAIN_ENV)
            if alias == "peer":
                peer_cid = cid
            docker("cp", str(cfg_path), f"{cid}:/fixture.json")
            docker("start", cid, stdout=subprocess.DEVNULL)

        docker("exec", engine, "python", "-u", "/tmp/check.py", "--in-container", "probe")

        with subprocess.Popen(
            ["docker", "exec", "-i", engine, "python", "-u", "/tmp/check.py", "--in-container", "drain"],
            text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
        ) as proc:
            try:
                require(proc.stdout.readline().strip() == "streaming", "drain stream setup failed")
                docker("kill", "--signal=TERM", peer_cid, stdout=subprocess.DEVNULL)
                out, _ = proc.communicate("terminating\n", timeout=30)
                require(proc.returncode == 0, "gateway shutdown interrupted active stream")
                print(out, end="", flush=True)
            finally:
                if proc.poll() is None:
                    proc.kill()
        require(docker("wait", peer_cid, capture_output=True).stdout.strip() == "0", "unclean gateway shutdown")


if __name__ == "__main__":
    main()
