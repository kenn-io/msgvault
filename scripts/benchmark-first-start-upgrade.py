#!/usr/bin/env python3
"""Measure a released archive upgrade using physical copies of a synthetic seed."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import selectors
import signal
import sqlite3
import subprocess
import threading
import time
import urllib.error
import urllib.request

def request(url, path, body=None, timeout=60):
    started = time.monotonic()
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url + path, data=data, headers={"Content-Type": "application/json"} if data else {})
    with urllib.request.urlopen(req, timeout=timeout) as response:
        data = json.load(response)
        upgrade = response.headers.get("X-Msgvault-Archive-Upgrade")
    return data, {"seconds": time.monotonic() - started, "upgrade": upgrade}


def stop(process):
    if process.poll() is None:
        process.send_signal(signal.SIGTERM)
        try:
            process.wait(timeout=30)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=10)


def mcp_read(binary, home, log):
    started = time.monotonic()
    with log.open("ab") as errors:
        process = subprocess.Popen([binary, "--home", str(home), "mcp"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=errors, text=True, bufsize=1)
        try:
            selector = selectors.DefaultSelector()
            selector.register(process.stdout, selectors.EVENT_READ)

            def send(message):
                process.stdin.write(json.dumps(message) + "\n")
                process.stdin.flush()

            def receive(identifier):
                deadline = time.monotonic() + 60
                while time.monotonic() < deadline:
                    if not selector.select(max(0, deadline - time.monotonic())):
                        break
                    line = process.stdout.readline()
                    if not line:
                        break
                    message = json.loads(line)
                    if message.get("id") == identifier:
                        if "error" in message:
                            raise RuntimeError(message["error"])
                        return message["result"]
                raise RuntimeError("MCP response timed out")

            send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "upgrade-replay", "version": "1"}}})
            receive(1)
            send({"jsonrpc": "2.0", "method": "notifications/initialized"})
            send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "get_message", "arguments": {"id": 1}}})
            result = receive(2)
            if result.get("isError"):
                raise RuntimeError("MCP message read failed")
            message = result.get("structuredContent", {})
            if message.get("id") != 1 or not (message.get("body_text") or message.get("body_html")):
                raise RuntimeError("MCP did not return the known message body")
            return {"seconds": time.monotonic() - started}
        finally:
            stop(process)


def reads(binary, home, url, log, started, page_limit):
    results = {}
    deadline = time.monotonic() + 120
    while True:
        try:
            explore, results["explore"] = request(url, "/api/v1/explore", {
                "filters": [], "presentation": "table",
                "sort": [{"field": "occurred_at", "direction": "desc"}],
                "limit": page_limit,
            })
            break
        except urllib.error.HTTPError as exc:
            if exc.code != 503 or time.monotonic() >= deadline:
                raise
            time.sleep(0.1)
    if not explore.get("rows"):
        raise RuntimeError("Messages view is empty")
    results["explore"]["requested_rows"] = page_limit
    results["explore"]["returned_rows"] = len(explore["rows"])
    results["first_read_seconds"] = time.monotonic() - started
    messages, results["list"] = request(url, "/api/v1/messages?page=1&page_size=1")
    if not messages.get("messages"):
        raise RuntimeError("message list is empty")
    message, results["email"] = request(url, "/api/v1/messages/1")
    if message.get("id") != 1 or not message.get("body"):
        raise RuntimeError("known email body is missing")
    chat, results["chat"] = request(url, "/api/v1/conversations/8114?anchor=4")
    if not any(message.get("message_type") == "whatsapp" for message in chat.get("messages", [])):
        raise RuntimeError("known WhatsApp thread is missing")
    started = time.monotonic()
    completed = subprocess.run([binary, "--home", str(home), "search", "subject:Welcome", "--limit", "1", "--json"], capture_output=True, text=True, timeout=60, check=True)
    if not json.loads(completed.stdout):
        raise RuntimeError("CLI search returned no hits")
    results["cli_search"] = {"seconds": time.monotonic() - started}
    results["mcp_read"] = mcp_read(binary, home, log)
    return results


def probe_write(url, pending):
    req = urllib.request.Request(url + "/api/v1/deletions", data=json.dumps({"message_ids": [1]}).encode(), headers={"Content-Type": "application/json"})
    deadline = time.monotonic() + 300
    while True:
        try:
            with urllib.request.urlopen(req, timeout=60) as response:
                if pending or response.status != 201:
                    raise RuntimeError(f"unexpected write status {response.status}")
                return response.status
        except urllib.error.HTTPError as exc:
            if exc.code != 503:
                raise
            if pending:
                return exc.code
            if time.monotonic() >= deadline:
                raise RuntimeError("write stayed busy after upgrade completion") from exc
            time.sleep(1)


def check_freshness(results, pending):
    for name in ("explore", "list", "email", "chat"):
        if results[name]["upgrade"] != ("pending" if pending else None):
            raise RuntimeError(f"{name} returned the wrong upgrade header")


def validate_seed(seed):
    with sqlite3.connect(f"file:{seed / 'msgvault.db'}?mode=ro", uri=True) as db:
        version = db.execute("SELECT value FROM archive_metadata WHERE key='schema_version'").fetchone()
        count, kinds, sources = db.execute("SELECT COUNT(*), COUNT(DISTINCT message_type), COUNT(DISTINCT source_id) FROM messages").fetchone()
        message_types = {row[0] for row in db.execute("SELECT DISTINCT message_type FROM messages")}
        recipients = db.execute("SELECT COUNT(*) FROM message_recipients").fetchone()[0]
        bodies = db.execute("SELECT COUNT(*) FROM message_bodies WHERE body_text <> '' OR body_html <> ''").fetchone()[0]
        known = db.execute("SELECT source_message_id FROM messages WHERE id=1").fetchone()
    if version != ("11",) or count != 1_000_000 or kinds < 2 or sources < 2 or not {"email", "whatsapp"}.issubset(message_types) or recipients == 0 or bodies == 0 or known != ("fake-0",):
        raise RuntimeError("seed is not the expected v0.22.0 million-message archive")


def run(binary, seed, scratch, name):
    home = scratch / "active"
    if home.exists():
        raise RuntimeError(f"scratch path already exists: {home}")
    subprocess.run(["cp", "-a", "--reflink=never", str(seed), str(home)], check=True)
    (home / "config.toml").write_text('[server]\napi_port = 0\nbind_addr = "127.0.0.1"\n\n[vector]\nenabled = false\n')
    log_path = scratch / f"{name}.log"
    with log_path.open("wb") as log:
        schema_complete = [None]
        started = time.monotonic()
        daemon = subprocess.Popen([binary, "--home", str(home), "serve"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, env={**os.environ, "TMPDIR": str(scratch)})

        def capture_log():
            for line in daemon.stdout:
                if b'daemon startup step complete' in line and b'step=init_archive_schema' in line:
                    schema_complete[0] = time.monotonic() - started
                log.write(line)
                log.flush()

        log_thread = threading.Thread(target=capture_log)
        log_thread.start()
        try:
            deadline = time.monotonic() + 1800
            url = None
            health = None
            while time.monotonic() < deadline:
                match = re.search(r'Server listener bound".*address=([^ ]+)', log_path.read_text(errors="replace"))
                if match:
                    url = "http://" + match.group(1)
                    try:
                        health, health_response = request(url, "/health", timeout=1)
                        break
                    except (OSError, urllib.error.URLError, TimeoutError):
                        pass
                if daemon.poll() is not None:
                    raise RuntimeError(f"daemon exited: {name}; see {log_path}")
                time.sleep(0.1)
            if health is None:
                raise RuntimeError(f"health timed out: {name}")
            if schema_complete[0] is None:
                raise RuntimeError(f"schema initialization completion missing: {name}")
            result = {"health_seconds": time.monotonic() - started, "health_pending": health_response["upgrade"] == "pending", "schema_init_seconds": schema_complete[0]}
            expect_pending = name.startswith("branch-")
            if health_response["upgrade"] != ("pending" if expect_pending else None):
                raise RuntimeError(f"unexpected upgrade state at health: {name}")
            completion = [None if result["health_pending"] else result["health_seconds"]]
            monitor_stop = threading.Event()

            def monitor():
                while completion[0] is None and not monitor_stop.wait(0.5):
                    try:
                        _, state = request(url, "/health", timeout=2)
                        if state["upgrade"] is None:
                            completion[0] = time.monotonic() - started
                    except (OSError, urllib.error.URLError, TimeoutError):
                        continue

            monitor_thread = threading.Thread(target=monitor)
            monitor_thread.start()
            try:
                with ThreadPoolExecutor(max_workers=1) as pool:
                    pending_write = pool.submit(probe_write, url, True) if expect_pending else None
                    result["first_reads"] = reads(binary, home, url, scratch / f"{name}-mcp.log", started, 50)
                    if pending_write:
                        result["pending_write_status"] = pending_write.result()
                check_freshness(result["first_reads"], expect_pending)
                result["first_read_seconds"] = result["first_reads"]["first_read_seconds"]
                while completion[0] is None:
                    if time.monotonic() >= deadline or daemon.poll() is not None:
                        raise RuntimeError(f"upgrade did not complete: {name}")
                    time.sleep(0.2)
            finally:
                monitor_stop.set()
                monitor_thread.join(timeout=5)
            result["upgrade_complete_seconds"] = completion[0]
            result["completed_reads"] = reads(binary, home, url, scratch / f"{name}-mcp.log", time.monotonic(), 500)
            check_freshness(result["completed_reads"], False)
            if expect_pending:
                result["completed_write_status"] = probe_write(url, False)
            return result
        finally:
            stop(daemon)
            log_thread.join()
            subprocess.run(["find", str(home), "-depth", "-delete"], check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--seed", type=Path, required=True)
    parser.add_argument("--release", help="v0.22.0 binary, used only when the seed does not exist")
    parser.add_argument("--base", required=True)
    parser.add_argument("--branch", required=True)
    parser.add_argument("--scratch", type=Path, required=True)
    parser.add_argument("--pairs", type=int, default=3)
    args = parser.parse_args()
    args.scratch.mkdir(parents=True, exist_ok=True)
    if not args.seed.exists():
        if not args.release:
            parser.error("--release is required to generate a seed")
        subprocess.run([args.release, "fake-vault", "--output", str(args.seed), "--messages", "1000000", "--attachment-bytes", "50MB", "--seed", "1"], check=True)
    validate_seed(args.seed)
    for number in range(1, args.pairs + 1):
        variants = (("base", args.base), ("branch", args.branch))
        if number % 2 == 0:
            variants = tuple(reversed(variants))
        for name, binary in variants:
            result = run(binary, args.seed, args.scratch, f"{name}-{number}")
            print(json.dumps({"run": number, "variant": name, **result}), flush=True)


if __name__ == "__main__":
    main()
