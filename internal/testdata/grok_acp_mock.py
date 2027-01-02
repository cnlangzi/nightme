#!/usr/bin/env python3
"""A fake Grok ACP server for the grok bridge tests.

Speaks the subset of the Grok CLI ACP wire the bridge drives:

  - initialize   -> protocolVersion + loadSession/resume capabilities +
                    authMethods and _meta.defaultAuthMethodId
  - session/new / session/resume / session/load
                 -> -32000 Authentication required until the client
                    authenticates (unless NIGHTME_GROK_MOCK_NO_AUTH=1),
                    then a session id
  - authenticate -> accepts cached_token / xai.api_key, rejects the
                    interactive grok.com method
  - session/prompt -> one agent_message_chunk reply then end_turn
  - unknown request -> -32601 Method not found (Ping probe)

Every received frame is appended as a JSON line to the log file named
by NIGHTME_GROK_MOCK_LOG. A startup line records argv and the
DISABLE_TELEMETRY value the child received, so tests can assert on both.
Nothing is written to stderr: under a PTY stderr and stdout share the
bridge's frame reader.
"""

import json
import os
import sys

SESSION_ID = "sess_fake_grok"
REPLY_TEXT = "grok mock reply"

log_handle = None
authenticated = [False]


def send(frame):
    sys.stdout.write(json.dumps(frame, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def log_record(record):
    if log_handle:
        log_handle.write(json.dumps(record, ensure_ascii=False) + "\n")
        log_handle.flush()


def env_flag(name):
    return os.environ.get(name, "") == "1"


def browser_only():
    return env_flag("NIGHTME_GROK_MOCK_BROWSER_ONLY")


def auth_required():
    if env_flag("NIGHTME_GROK_MOCK_NO_AUTH"):
        return False
    return not authenticated[0]


def auth_methods():
    if browser_only():
        return [{"id": "grok.com", "name": "Sign in with Grok"}], "grok.com"
    return [
        {"id": "cached_token", "name": "Cached token"},
        {"id": "xai.api_key", "name": "xAI API key"},
        {"id": "grok.com", "name": "Sign in with Grok"},
    ], "cached_token"


def send_auth_error(frame_id):
    send({
        "jsonrpc": "2.0",
        "id": frame_id,
        "error": {
            "code": -32000,
            "message": "Authentication required",
            "data": "no auth method id provided",
        },
    })


def handle_initialize(frame_id):
    methods, default_id = auth_methods()
    send({
        "jsonrpc": "2.0",
        "id": frame_id,
        "result": {
            "protocolVersion": 1,
            "agentCapabilities": {
                "loadSession": True,
                "sessionCapabilities": {"resume": {}},
            },
            "authMethods": methods,
            "_meta": {"defaultAuthMethodId": default_id},
        },
    })


def handle_authenticate(frame_id, params):
    method_id = (params or {}).get("methodId", "")
    if method_id == "grok.com":
        send({
            "jsonrpc": "2.0",
            "id": frame_id,
            "error": {"code": -32000, "message": "interactive authentication required"},
        })
        return
    if method_id in ("cached_token", "xai.api_key") and not browser_only():
        authenticated[0] = True
        send({"jsonrpc": "2.0", "id": frame_id, "result": {}})
        return
    send({
        "jsonrpc": "2.0",
        "id": frame_id,
        "error": {"code": -32602, "message": "unsupported auth method"},
    })


def handle_session_open(frame_id):
    if auth_required():
        send_auth_error(frame_id)
        return
    send({
        "jsonrpc": "2.0",
        "id": frame_id,
        "result": {"sessionId": SESSION_ID},
    })


def handle_prompt(frame_id):
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": SESSION_ID,
            "update": {
                "sessionUpdate": "agent_message_chunk",
                "content": {"type": "text", "text": REPLY_TEXT},
            },
        },
    })
    send({
        "jsonrpc": "2.0",
        "id": frame_id,
        "result": {"stopReason": "end_turn"},
    })


def main():
    global log_handle
    log_path = os.environ.get("NIGHTME_GROK_MOCK_LOG", "")
    if log_path:
        log_handle = open(log_path, "a", buffering=1, encoding="utf-8")
        log_record({
            "startup": {
                "argv": sys.argv[1:],
                "disableTelemetry": os.environ.get("DISABLE_TELEMETRY"),
                "xaiApiKeyPresent": bool(os.environ.get("XAI_API_KEY", "").strip()),
            }
        })

    while True:
        line = sys.stdin.readline()
        if not line:
            break
        line = line.strip()
        if not line:
            continue
        log_record({"raw": line})
        try:
            frame = json.loads(line)
        except ValueError:
            continue

        method = frame.get("method")
        frame_id = frame.get("id")
        if method == "initialize":
            handle_initialize(frame_id)
        elif method in ("session/new", "session/resume", "session/load"):
            handle_session_open(frame_id)
        elif method == "authenticate":
            handle_authenticate(frame_id, frame.get("params"))
        elif method == "session/prompt":
            handle_prompt(frame_id)
        elif method == "session/cancel":
            # Notification: no reply.
            pass
        elif frame_id is not None:
            send({
                "jsonrpc": "2.0",
                "id": frame_id,
                "error": {"code": -32601, "message": "Method not found"},
            })


if __name__ == "__main__":
    main()
