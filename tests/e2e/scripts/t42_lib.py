#!/usr/bin/env python3
"""Shared deterministic E2E harness for APIS T4.2 chaos & boundary tests."""

import http.client
import http.server
import json
import os
import queue
import shutil
import sqlite3
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

SERVER_HTTP = os.environ.get("APIS_E2E_SERVER_HTTP", "http://127.0.0.1:18080")
ADMIN_PASSWORD = os.environ.get("APIS_E2E_ADMIN_PASSWORD", "ApisE2EAdmin!2026")
BRIDGE_BIND_IP = os.environ.get("APIS_E2E_BRIDGE_IP", "172.28.0.1")


def ts_iso():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


class APISClient:
    def __init__(self, base_url=SERVER_HTTP, password=ADMIN_PASSWORD):
        self.base_url = base_url.rstrip("/")
        self.password = password
        self.token = None

    def login(self):
        _, resp = self.req("POST", "/api/v1/auth/login", {"password": self.password}, auth=False)
        self.token = resp["token"]
        return self.token

    def req(self, method, path, body=None, auth=True, timeout=15):
        headers = {}
        data = None
        if auth:
            if not self.token:
                self.login()
            headers["Authorization"] = f"Bearer {self.token}"
        if body is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(body).encode("utf-8")
        r = urllib.request.Request(self.base_url + path, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(r, timeout=timeout) as resp:
                raw = resp.read().decode("utf-8")
                return resp.status, (json.loads(raw) if raw.strip() else {})
        except urllib.error.HTTPError as e:
            raw = e.read().decode("utf-8", errors="replace")
            raise RuntimeError(f"HTTP {e.code} {method} {path}: {raw}") from e

    def list_nodes(self):
        _, data = self.req("GET", "/api/v1/nodes")
        return data.get("nodes", [])

    def get_node_by_name(self, name):
        for n in self.list_nodes():
            if n.get("name") == name:
                return n
        raise RuntimeError(f"Node not found: {name}")

    def create_llm_provider(self, name, base_url, model_id="mock-gpt", max_tool_steps=15):
        _, data = self.req("POST", "/api/v1/settings/llm-providers", {
            "name": name,
            "base_url": base_url,
            "api_key": "sk-mock-e2e-test-key",
            "model_id": model_id,
            "temperature": 0.0,
            "max_tool_steps": max_tool_steps,
            "is_default": False,
        })
        return data

    def delete_llm_provider(self, provider_id):
        try:
            self.req("DELETE", f"/api/v1/settings/llm-providers/{provider_id}")
        except Exception:
            pass

    def create_session(self, title, node_ids, llm_provider_id):
        _, data = self.req("POST", "/api/v1/sessions", {
            "title": title,
            "node_ids": node_ids,
            "llm_provider_id": llm_provider_id,
        })
        return data

    def delete_session(self, session_id):
        try:
            self.req("DELETE", f"/api/v1/sessions/{session_id}")
        except Exception:
            pass

    def post_message(self, session_id, content, max_steps=0):
        body = {"content": content}
        if max_steps > 0:
            body["max_steps"] = max_steps
        return self.req("POST", f"/api/v1/sessions/{session_id}/messages", body)

    def get_session(self, session_id):
        _, data = self.req("GET", f"/api/v1/sessions/{session_id}")
        return data

    def approve_task(self, task_id, confirm_high_risk=False):
        return self.req("POST", f"/api/v1/approvals/{task_id}", {
            "action": "approve",
            "confirm_high_risk": confirm_high_risk,
        })


class SSESubscriber:
    """Background SSE reader for GET /api/v1/events."""

    def __init__(self, token, session_id=None, base_url=SERVER_HTTP):
        self.token = token
        self.session_id = session_id
        self.base_url = base_url.rstrip("/")
        self.events = queue.Queue()
        self.all_events = []
        self._stop = threading.Event()
        self._connected = threading.Event()
        self._conn = None
        self._thread = threading.Thread(target=self._run, daemon=True)

    def start(self, timeout=5.0):
        self._thread.start()
        if not self._connected.wait(timeout=timeout):
            raise RuntimeError("SSE did not receive initial connected event in time")

    def stop(self):
        self._stop.set()
        if self._conn is not None:
            try:
                self._conn.close()
            except Exception:
                pass

    def _run(self):
        parsed = urllib.parse.urlparse(self.base_url)
        host = parsed.hostname or "127.0.0.1"
        port = parsed.port or 80
        path = "/api/v1/events"
        if self.session_id:
            path += "?" + urllib.parse.urlencode({"session_id": self.session_id})
        conn = http.client.HTTPConnection(host, port, timeout=180)
        self._conn = conn
        try:
            conn.request("GET", path, headers={
                "Authorization": f"Bearer {self.token}",
                "Accept": "text/event-stream",
            })
            resp = conn.getresponse()
            ev_name = None
            data_lines = []
            while not self._stop.is_set():
                line_bytes = resp.readline()
                if not line_bytes:
                    break
                line = line_bytes.decode("utf-8", errors="replace").rstrip("\r\n")
                if line == "":
                    if ev_name is not None or data_lines:
                        raw_data = "\n".join(data_lines)
                        try:
                            payload = json.loads(raw_data) if raw_data else {}
                        except Exception:
                            payload = {"raw": raw_data}
                        rec = {
                            "ts": time.time(),
                            "event": ev_name or "message",
                            "data": payload,
                        }
                        self.all_events.append(rec)
                        self.events.put(rec)
                        if rec["event"] == "connected":
                            self._connected.set()
                    ev_name = None
                    data_lines = []
                elif line.startswith("event:"):
                    ev_name = line[len("event:"):].strip()
                elif line.startswith("data:"):
                    data_lines.append(line[len("data:"):].lstrip(" "))
        except Exception:
            pass
        finally:
            try:
                conn.close()
            except Exception:
                pass

    def wait_for(self, event_types, timeout=30.0, auto_approve_client=None):
        if isinstance(event_types, str):
            event_types = {event_types}
        else:
            event_types = set(event_types)
        deadline = time.time() + timeout
        while time.time() < deadline:
            rem = max(0.05, deadline - time.time())
            try:
                ev = self.events.get(timeout=min(0.5, rem))
            except queue.Empty:
                continue
            if auto_approve_client is not None and ev["event"] == "approval_required":
                tid = ev["data"].get("task_id") or ev["data"].get("approval", {}).get("task_id")
                if tid:
                    auto_approve_client.approve_task(tid)
            if ev["event"] in event_types:
                return ev
        return None


class MockLLMServer:
    """Local OpenAI-compatible HTTP server reachable from apis-e2e-server."""

    def __init__(self, responder, bind_ip=BRIDGE_BIND_IP, port=0):
        self.responder = responder
        self.requests = []
        self._lock = threading.Lock()
        outer = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                raw = self.rfile.read(length)
                req_json = json.loads(raw.decode("utf-8"))
                with outer._lock:
                    idx = len(outer.requests)
                    outer.requests.append({
                        "ts": time.time(),
                        "path": self.path,
                        "body": req_json,
                    })
                resp_obj = outer.responder(idx, req_json)
                resp_bytes = json.dumps(resp_obj, ensure_ascii=False).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(resp_bytes)))
                self.end_headers()
                self.wfile.write(resp_bytes)

            def log_message(self, format, *args):
                pass

        self._srv = http.server.ThreadingHTTPServer((bind_ip, port), Handler)
        self.host, self.port = self._srv.server_address
        self._thread = threading.Thread(target=self._srv.serve_forever, daemon=True)

    @property
    def base_url(self):
        return f"http://{self.host}:{self.port}/v1"

    def start(self):
        self._thread.start()

    def stop(self):
        self._srv.shutdown()
        self._srv.server_close()


def make_tool_call_response(call_id, node_id, command, reason="e2e test", timeout_sec=None):
    args = {"node_id": node_id, "command": command, "reason": reason}
    if timeout_sec is not None:
        args["timeout_sec"] = timeout_sec
    return {
        "id": f"chatcmpl-{call_id}",
        "model": "mock-gpt",
        "choices": [{
            "index": 0,
            "message": {
                "role": "assistant",
                "content": "",
                "tool_calls": [{
                    "id": call_id,
                    "type": "function",
                    "function": {
                        "name": "execute_command",
                        "arguments": json.dumps(args, ensure_ascii=False),
                    },
                }],
            },
            "finish_reason": "tool_calls",
        }],
    }


def make_text_response(content, resp_id="chatcmpl-final"):
    return {
        "id": resp_id,
        "model": "mock-gpt",
        "choices": [{
            "index": 0,
            "message": {
                "role": "assistant",
                "content": content,
            },
            "finish_reason": "stop",
        }],
    }


def query_sqlite(sql, params=()):
    """Copy /data from apis-e2e-server (including WAL/SHM) and run a read query."""
    tmp = tempfile.mkdtemp(prefix="apis_db_snap_")
    try:
        subprocess.check_call(
            ["docker", "cp", "apis-e2e-server:/data/.", tmp],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        conn = sqlite3.connect(os.path.join(tmp, "apis.db"))
        conn.row_factory = sqlite3.Row
        cur = conn.execute(sql, params)
        rows = [dict(r) for r in cur.fetchall()]
        conn.close()
        return rows
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def run_cmd(args, check=True, timeout=30):
    p = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    if check and p.returncode != 0:
        raise RuntimeError(f"Command failed ({p.returncode}): {' '.join(args)}\nSTDOUT: {p.stdout}\nSTDERR: {p.stderr}")
    return p


def docker_logs_since(container, since_iso, tail=100):
    p = run_cmd(["docker", "logs", "--since", since_iso, "--tail", str(tail), container], check=False)
    return (p.stdout or "") + (p.stderr or "")
