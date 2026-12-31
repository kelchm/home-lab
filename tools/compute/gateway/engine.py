"""Synthetic model servers for an isolated Docker network. Never log input bodies."""

import hashlib
import json
import socket
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

GLM = "GLM-5.3-Flash"
MUSE = "Muse-Glimmer-1.5"
MARKER = "LAB_COMPLETE"
PARTIAL = "LAB_PART"
CHAT = "/v1/chat/completions"
RESPONSES = "/v1/responses"
MESSAGES = "/v1/messages"
PORTS = {GLM: 8001, MUSE: 8002}
USAGE = {"input_tokens": 3, "output_tokens": 1}
CHAT_USAGE = {"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4}


class Scenario:
    def __init__(self, mode, tag=None):
        self.mode = mode
        self.tag = tag
        self.start = time.monotonic()
        self.other = 0
        self.calls = []
        self.entered = threading.Event()
        self.release = threading.Event()
        self.first_chunk = threading.Event()
        self.lock = threading.Lock()

    def dispatch(self, path, model, port, body=None):
        with self.lock:
            payload = json.dumps(body, sort_keys=True).encode()
            if self.tag and self.tag.encode() not in payload:
                self.other += 1
                return "unrelated", None
            case = self.mode
            if self.calls and case in ("wake", "drop", "cut", "busy", "pause", "abandon", "drain"):
                case = "healthy"
            call = {"path": path, "model": model, "port": port, "accepted": False, "completed": False,
                    "at": time.monotonic(), "digest": hashlib.sha256(payload).hexdigest(),
                    "stream": bool(body and body.get("stream"))}
            self.calls.append(call)
            self.entered.set()
            return case, call

    def report(self):
        with self.lock:
            return {"mode": self.mode, "dispatched": len(self.calls), "unrelated": self.other,
                    "accepted": sum(c["accepted"] for c in self.calls),
                    "completed": sum(c["completed"] for c in self.calls),
                    "paths": [c["path"] for c in self.calls], "ports": [c["port"] for c in self.calls],
                    "stream": [c["stream"] for c in self.calls],
                    "arrivalMs": [round((c["at"] - self.start)*1000) for c in self.calls],
                    "bodyDigests": [c["digest"] for c in self.calls]}


class Backend(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def body(self):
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

    def reply(self, data, status=200, retry=None):
        body = json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        if retry is not None:
            self.send_header("Retry-After", str(retry))
        self.end_headers()
        self.wfile.write(body)

    def drop(self):
        self.close_connection = True
        self.connection.shutdown(socket.SHUT_RDWR)
        self.connection.close()

    def do_POST(self):
        req = json.loads(self.body())
        path = self.path.partition("?")[0]
        model = req.get("model", "")
        scenario = self.server.scenario
        mode, call = scenario.dispatch(path, model, self.server.server_port, req)
        if mode == "unrelated":
            return self.reply({"error": {"message": "different case"}}, 400)
        if mode in ("wake", "offline", "overload"):
            overloaded = mode == "overload"
            return self.reply({"error": {"type": mode, "message": "lab-" + mode}},
                              429 if overloaded else 503, 1 if mode == "wake" else 2)
        call["accepted"] = True
        if mode == "tool" and len(scenario.calls) == 1:
            tool = {"type": "function", "id": "call_1", "function": {"name": "fixture", "arguments": "{}"}}
            choice = {"index": 0, "finish_reason": "tool_calls",
                      "message": {"role": "assistant", "content": None, "tool_calls": [tool]}}
            call["completed"] = True
            return self.reply({"id": "chatcmpl-1", "model": model, "object": "chat.completion",
                               "choices": [choice], "created": 1, "usage": CHAT_USAGE})
        if mode == "tool" and req["messages"][-1].get("tool_call_id") != "call_1":
            return self.reply({"error": {"message": "tool result not correlated"}}, 400)
        if mode == "abandon":
            scenario.release.wait(8)
        if mode in ("drop", "abandon"):
            return self.drop()
        if mode == "busy":
            scenario.release.wait(8)
        if mode == "pause":
            time.sleep(0.7)
        try:
            if req.get("stream"):
                self.send_response(200)
                self.send_header("content-type", "text/event-stream")
                self.send_header("transfer-encoding", "chunked")
                self.end_headers()
                for kind, event in events(path, model):
                    line = ("event: " + kind + "\n") if kind else ""
                    line += "data: " + (event if isinstance(event, str) else json.dumps(event)) + "\n\n"
                    if mode == "cut":
                        line = line.replace(MARKER, PARTIAL)
                    chunk = line.encode()
                    self.wfile.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
                    self.wfile.flush()
                    if PARTIAL in line:
                        time.sleep(0.1)
                        return self.drop()
                    if mode == "drain" and MARKER in line:
                        scenario.first_chunk.set()
                        if not scenario.release.wait(35):
                            return self.drop()
                self.wfile.write(b"0\r\n\r\n")
            else:
                self.reply(answer(path, model))
            call["completed"] = True
        except (BrokenPipeError, ConnectionResetError):
            self.close_connection = True


def answer(path, model):
    if path == MESSAGES:
        return {"id": "msg_1", "type": "message", "model": model, "role": "assistant", "stop_reason": "end_turn",
                    "stop_sequence": None, "content": [{"type": "text", "text": MARKER}], "usage": USAGE}
    if path == RESPONSES:
        content = [{"type": "output_text", "text": MARKER, "annotations": []}]
        item = {"id": "msg_1", "type": "message", "status": "completed", "role": "assistant", "content": content}
        return {"id": "resp_1", "object": "response", "model": model, "status": "completed", "created_at": 1,
                    "output": [item], "usage": {**USAGE, "total_tokens": 4, "input_tokens_details": {"cached_tokens": 0},
                                          "output_tokens_details": {"reasoning_tokens": 0}}}
    choice = {"index": 0, "message": {"role": "assistant", "content": MARKER}, "finish_reason": "stop"}
    return {"id": "chatcmpl-1", "object": "chat.completion", "model": model, "created": 1,
                "choices": [choice], "usage": CHAT_USAGE}


def events(path, model):
    full = answer(path, model)
    if path == MESSAGES:
        start = {**full, "content": [], "stop_reason": None, "usage": {**USAGE, "output_tokens": 0}}
        for name, data in (
            ("message_start", {"message": start}),
            ("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}),
            ("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": MARKER}}),
            ("content_block_stop", {"index": 0}),
            ("message_delta", {"delta": {"stop_reason": "end_turn", "stop_sequence": None},
                               "usage": {"output_tokens": 1}}),
            ("message_stop", {}),
        ):
            yield name, {"type": name, **data}
    elif path == RESPONSES:
        item = full["output"][0]
        for i, (name, data) in enumerate((
            ("response.created", {"response": {**full, "status": "in_progress", "output": [], "usage": None}}),
            ("response.output_item.added", {"output_index": 0, "item": {**item, "content": [], "status": "in_progress"}}),
            ("response.output_text.delta", {"item_id": item["id"], "output_index": 0, "content_index": 0,
                                            "delta": MARKER}),
            ("response.output_item.done", {"output_index": 0, "item": item}),
            ("response.completed", {"response": full}),
        )):
            yield name, {"type": name, "sequence_number": i, **data}
    else:
        for delta, reason in (({"role": "assistant", "content": MARKER}, None), ({}, "stop")):
            yield None, {"id": full["id"], "object": "chat.completion.chunk", "model": model, "created": 1,
                             "choices": [{"index": 0, "delta": delta, "finish_reason": reason}]}
        yield None, "[DONE]"


class Engines:
    def __init__(self):
        self.servers = [ThreadingHTTPServer(("0.0.0.0", p), Backend) for p in PORTS.values()]
        self.reset("healthy")
        for server in self.servers:
            threading.Thread(target=server.serve_forever, daemon=True).start()

    def reset(self, mode, tag=None):
        scenario = Scenario(mode, tag)
        for server in self.servers:
            server.scenario = scenario
        return scenario
