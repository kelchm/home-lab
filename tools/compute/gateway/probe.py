"""Single-attempt protocol probes and explicit fault injections. Runs only in the fixture."""

import http.client
import json
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, HTTPServer, ThreadingHTTPServer

from engine import CHAT, GLM, MARKER, MESSAGES, MUSE, PARTIAL, PORTS, RESPONSES, Engines

HEADERS = {"Authorization": "Bearer fixture", "Content-Type": "application/json", "anthropic-version": "2023-06-01"}


def require(value, reason):
    if not value:
        raise RuntimeError(reason)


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


def tool_round(engines):
    """Use one inert function call. Never execute a response supplied by the model."""
    state = engines.reset("tool")
    messages = [{"role": "user", "content": "call the fixture"}]
    tool = {"type": "function", "function": {"name": "fixture", "parameters": {"type": "object"}}}
    for turn in range(2):
        payload = {"model": GLM, "messages": messages, "tools": [tool]}
        client = http.client.HTTPConnection("gateway", 8080, timeout=5)
        try:
            client.request("POST", CHAT, json.dumps(payload), HEADERS)
            result = json.loads(client.getresponse().read())
        finally:
            client.close()
        message = result["choices"][0]["message"]
        if turn == 0:
            call, = message["tool_calls"]
            require(call["id"] == "call_1" and call["function"]["name"] == "fixture", "bad tool call")
            messages.extend([message, {"role": "tool", "tool_call_id": call["id"], "content": "ok"}])
        else:
            require(message["content"] == MARKER and len(state.calls) == 2, "unexpected tool replay")
    print("PASS  Two-turn Chat exchange with one inert tool call and correlated result")


def request(host, path=CHAT, model=GLM, stream=False, size=0, timeout=8, port=8080):
    conn = http.client.HTTPConnection(host, port, timeout=timeout)
    before = time.monotonic()
    try:
        if path in ("/healthz/ready", "/v1/models"):
            conn.request("GET", path, headers=HEADERS)
        else:
            prompt = "test" + "x" * size
            params = ({"input": prompt, "max_output_tokens": 16} if path == RESPONSES else
                      {"messages": [{"role": "user", "content": prompt}], "max_tokens": 16})
            conn.request("POST", path, json.dumps(dict(model=model, stream=stream, **params)), HEADERS)
        response = conn.getresponse()
        headers = time.monotonic()
        truncated = False
        try:
            raw = response.read()
        except http.client.IncompleteRead as exc:
            raw, truncated = exc.partial, True
        except ConnectionResetError:
            raw, truncated = b"", True
        body = raw.decode(errors="replace")
        ended = terminal(path, body) if stream else None
        complete = response.status == 200 and MARKER in body and not truncated and (not stream or ended)
        result = {"status": response.status, "complete": complete, "truncated": truncated,
                      "terminal": ended, "partial": PARTIAL in body,
                      "headersMs": round((headers-before)*1000), "elapsedMs": round((time.monotonic()-before)*1000),
                      "retryAfter": response.getheader("Retry-After")}
        if path == "/v1/models" and response.status == 200:
            result["models"] = [m["id"] for m in json.loads(raw)["data"]]
        return result
    finally:
        conn.close()


def ready(host):
    for _ in range(80):
        try:
            if request(host, "/healthz/ready", timeout=1, port=15021)["status"] == 200:
                return
        except OSError:
            pass
        time.sleep(.2)
    raise RuntimeError(f"{host} failed readiness")


def interrupted(result):
    return result["status"] == 200 and result["partial"] and not result["terminal"] and not result["complete"]


class Gate(BaseHTTPRequestHandler):
    """Optional pre-dispatch experiment. No access to either model or the queue."""

    def log_message(self, *args):
        pass

    def do_POST(self):
        length = int(self.headers.get("content-length", 0))
        model = self.rfile.read(length)
        safe = (self.path == "/admit" and model in (GLM.encode(), MUSE.encode(), b"spark")
                and "Authorization" not in self.headers and "x-api-key" not in self.headers)
        self.server.seen.append((safe, len(model)))
        self.server.entered.set()
        if not self.server.release.wait(4):
            return
        body = b'{"error":{"message":"planned absence"}}' if self.server.refuse else b""
        self.server.decided = time.monotonic()
        try:
            self.send_response(503 if body else 200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            if body:
                self.send_header("Retry-After", "30")
            self.end_headers()
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            self.server.finished.set()


def abandon(host, entered):
    """Close only after the request reached the expected gate or mock engine."""
    client = http.client.HTTPConnection(host, 8080, timeout=4)
    try:
        params = {"model": GLM, "messages": [{"role": "user", "content": "cancel"}]}
        client.request("POST", CHAT, json.dumps(params), HEADERS)
        require(entered.wait(3), "request never reached the expected boundary")
    finally:
        client.close()


def gate_cases(engines):
    ready("gated")
    with ThreadingHTTPServer(("0.0.0.0", 8003), Gate) as gate:
        gate.seen = []
        gate.entered = threading.Event()
        gate.release = threading.Event()
        gate.finished = threading.Event()
        gate.refuse = True
        gate.release.set()
        threading.Thread(target=gate.serve_forever, daemon=True).start()
        state = engines.reset("healthy")
        denied = request("gated", size=5_000_000)
        require(denied["status"] == 503 and denied["retryAfter"] == "30" and not state.calls, denied)
        gate.refuse = False
        gate.release.clear()
        gate.entered.clear()
        with ThreadPoolExecutor(1) as pool:
            future = pool.submit(request, "gated", CHAT, "spark")
            require(gate.entered.wait(3), "no decision requested")
            require(not state.entered.wait(.6), "dispatch before decision")
            gate.release.set()
            require(future.result()["complete"] and len(state.calls) == 1, "held request lost or duplicated")
            require(state.calls[0]["at"] >= gate.decided, "engine started before admission")
        state = engines.reset("healthy")
        gate.entered.clear()
        gate.release.clear()
        gate.finished.clear()
        abandon("gated", gate.entered)
        # Allow the disconnect to propagate before the admission response.
        require(not state.entered.wait(.3), "engine started while admission was held")
        gate.release.set()
        require(gate.finished.wait(3), "admission check never finished")
        require(not state.entered.wait(2), "work started after the waiting client exited")
        require(len(gate.seen) == 3 and all(ok for ok, size in gate.seen), gate.seen)
        gate.shutdown()
    lost = request("gated")
    require(lost["status"] >= 400 and not state.calls, "missing admission decision allowed work")
    require(request("gateway")["complete"], "healthy independent route blocked")
    print("PASS  Model-only decision, refusal, hold, no dispatch for 2s after cancellation, unavailable gate")


def probe():
    for gateway in ("gateway", "peer", "unsafe"):
        ready(gateway)
        models = request(gateway, "/v1/models").get("models", [])
        require(models == [GLM, MUSE, "spark"], f"unexpected catalog or default on {gateway}")
    print("PASS  Catalog and gateway readiness served even without engine listeners")
    engines = Engines()
    for gateway in ("gateway", "peer"):
        for model in (GLM, MUSE, "spark"):
            for path in (CHAT, MESSAGES, RESPONSES):
                for stream in (False, True):
                    s = engines.reset("healthy")
                    reply = request(gateway, path, model, stream)
                    actual = GLM if model == "spark" else model
                    endpoint = CHAT if model == MUSE and path == RESPONSES else path
                    require(reply["complete"] and len(s.calls) == 1, (gateway, model, path, stream, reply))
                    call = s.calls[0]
                    require((call["path"], call["port"], call["model"]) ==
                            (endpoint, PORTS[actual], actual), (model, path, call))
    print("PASS  Two replicas, direct names and alias, Chat, Messages and native or translated Responses")
    tool_round(engines)
    for path, model in ((CHAT, GLM), (MESSAGES, MUSE), (RESPONSES, GLM), (RESPONSES, MUSE)):
        s = engines.reset("cut")
        r = request("gateway", path, model, stream=True)
        require(interrupted(r) and len(s.calls) == 1, (path, model, r))
    print("PASS  Cut streams are incomplete even when HTTP succeeded")
    for mode, code in (("overload", 429), ("offline", 503), ("wake", 503)):
        s = engines.reset(mode)
        r = request("gateway", size=5_000_000 if mode == "wake" else 0)
        require(r["status"] == code and r["retryAfter"] == ("1" if mode == "wake" else "2")
                and len(s.calls) == 1 and not s.calls[0]["accepted"], (mode, r))
    print("PASS  Overload, deliberate absence and a refused 5 MB request")
    for path in (CHAT, RESPONSES, MESSAGES):
        for host in ("gateway", "peer", "unsafe"):
            s = engines.reset("drop")
            reply = request(host, path)
            count = s.report()["accepted"]
            if host == "unsafe":
                # Test-only negative control. A transport error can replay even with codes: [].
                require(count == 2 and reply["complete"], f"recheck retry behavior on {path}: {s.report()}")
            else:
                require(count == 1 and not reply["complete"], f"unsafe replay on {host}: {s.report()}")
    print("PASS  Detected seeded replay after acceptance. Baseline dispatched once in all three formats")
    s = engines.reset("busy")
    with ThreadPoolExecutor(2) as pool:
        slow = pool.submit(request, "gateway")
        try:
            require(s.entered.wait(2), "slow prefill never reached the engine")
            require(request("gateway", CHAT, MUSE)["complete"], "an unrelated model was blocked")
        finally:
            s.release.set()
        require(slow.result()["complete"], "a healthy slow request was lost")
    print("PASS  Independent request during slow prefill")
    for host in ("gateway", "unsafe"):
        s = engines.reset("abandon")
        abandon(host, s.entered)
        s.release.set()
        time.sleep(2)
        require(host == "unsafe" or len(s.calls) == 1, "abandoned generation replayed")
        print(f"OBS   {host}: {len(s.calls)} dispatch(es) through 2s after disconnect and backend loss")
    gate_cases(engines)


def serve():
    """Optional real clients use this process. Control is accessible only inside this container."""
    engines = Engines()

    class Control(BaseHTTPRequestHandler):
        active = engines.reset("healthy")

        def log_message(self, *args):
            pass

        def do_GET(self):
            mode, _, tag = self.path[1:].partition("/")
            if mode in ("healthy", "wake", "drop", "cut", "overload", "offline", "pause"):
                Control.active = engines.reset(mode, tag)
            # No probes run concurrently with a real client. The LLM POST
            # counter delta measures arrivals independently of mock dispatches.
            conn = http.client.HTTPConnection("gateway", 15020, timeout=2)
            try:
                conn.request("GET", "/metrics")
                metrics = conn.getresponse().read().decode()
            finally:
                conn.close()
            posts = sum(int(line.split("} ", 1)[1].split()[0]) for line in metrics.splitlines()
                        if line.startswith("agentgateway_requests_total{") and 'protocol="llm"' in line
                        and 'method="POST"' in line and 'client="drill"' in line)
            data = json.dumps({**Control.active.report(), "posts": posts}).encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    HTTPServer(("127.0.0.1", 9000), Control).serve_forever()


def drain():
    engines = Engines()
    for _ in range(50):
        if request("peer", "/v1/models").get("models") == [GLM, MUSE]:
            break
        time.sleep(.2)
    else:
        raise RuntimeError("peer did not reload its changed model allowlist")
    state = engines.reset("healthy")
    require(request("peer", model="spark")["status"] >= 400 and not state.calls, "stale access on peer")
    require(request("gateway", model="spark")["complete"], "unchanged replica failed")
    state = engines.reset("drain")
    with ThreadPoolExecutor(1) as pool:
        active = pool.submit(request, "peer", stream=True, timeout=25)
        try:
            require(state.first_chunk.wait(4), "no stream to drain")
            print("streaming", flush=True)
            require(sys.stdin.readline().strip() == "terminating", "missing shutdown signal")
            require(request("gateway", model=MUSE)["complete"], "surviving replica unavailable")
            # Outlast the configured 10-second minimum termination interval.
            time.sleep(11)
            require(not active.done(), "peer exited before the engine finished")
        finally:
            state.release.set()
        require(active.result()["complete"] and len(state.calls) == 2, "drained answer lost or repeated")
    print("PASS  Mixed allowlists after reload, other replica served, active stream finished during shutdown")


def restarted():
    engines = Engines()
    ready("peer")
    state = engines.reset("healthy")
    require(request("peer", model="spark", stream=True)["complete"] and len(state.calls) == 1,
            "restarted peer did not restore the original route")
    print("PASS  Restored configuration and completed a fresh stream after restart")


if __name__ == "__main__":
    if len(sys.argv) == 1:
        probe()
    else:
        {"serve": serve, "drain": drain, "restarted": restarted}[sys.argv[1]]()
