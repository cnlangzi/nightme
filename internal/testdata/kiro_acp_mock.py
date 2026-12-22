#!/usr/bin/env python3
"""A fake Kiro ACP server for the kiro bridge tests.

It speaks the same wire as `kiro-cli acp --agent-engine v3`:

  - initialize   -> protocolVersion + loadSession capability
  - session/new  -> a session id + a model config option
  - session/prompt -> a reply chunk that carries the deepseek DSML
    markup, a session/request_permission with kiro's four options,
    and the end_turn response once the permission is answered
  - session/cancel -> accepted as a notification (no answer)

Every frame it reads is appended to the log file named by the
NIGHTME_KIRO_MOCK_LOG environment variable, so a test can assert on
the exact wire the bridge produced (the cancel frame's shape, for
instance).

Nothing is written to stderr: under a PTY stderr and stdout are the
same stream, and a stray line would land in the bridge's frame reader.
"""

import json
import os
import sys
import threading

SESSION_ID = "sess_fake_kiro"

# The prose the models write before the tool-call markup.
REPLY_PROSE = "I'll create the file."

# The markup the deepseek models append to their reply text. The
# vertical lines are U+FF5C FULLWIDTH VERTICAL LINE.
REPLY_MARKUP = "<｜DSML｜function_calls"

# The four options kiro offers on a tool approval.
PERMISSION_OPTIONS = [
    {"optionId": "accept", "name": "Allow", "kind": "allow_once"},
    {"optionId": "always-accept", "name": "Always allow", "kind": "allow_always"},
    {"optionId": "reject", "name": "Deny", "kind": "reject_once"},
    {"optionId": "always-reject", "name": "Always deny", "kind": "reject_always"},
]

# Permission requests get their own id per turn, so a second turn on
# the same session does not reuse a pending id.
PERMISSION_REQUEST_ID_BASE = 990000

_next_permission_id = [PERMISSION_REQUEST_ID_BASE]
# permission_events maps a permission request id to the event that
# fires when the client answers it.
permission_events = {}


def send(frame):
    sys.stdout.write(json.dumps(frame, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def run_turn(prompt_id):
    """Answer one prompt: reply text, ask for permission, end the turn."""
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": SESSION_ID,
            "update": {
                "sessionUpdate": "agent_message_chunk",
                "content": {"type": "text", "text": REPLY_PROSE + "\n\n" + REPLY_MARKUP},
            },
        },
    })

    _next_permission_id[0] += 1
    permission_id = _next_permission_id[0]
    answered = threading.Event()
    permission_events[permission_id] = answered

    send({
        "jsonrpc": "2.0",
        "id": permission_id,
        "method": "session/request_permission",
        "params": {
            "sessionId": SESSION_ID,
            "toolCall": {"toolCallId": "tool-1", "status": "pending", "title": "Write File"},
            "options": PERMISSION_OPTIONS,
        },
    })

    # The turn ends only once the client answered the approval.
    answered.wait(timeout=30)

    send({
        "jsonrpc": "2.0",
        "id": prompt_id,
        "result": {"stopReason": "end_turn"},
    })


def session_result():
    return {
        "sessionId": SESSION_ID,
        "configOptions": [{
            "type": "select",
            "id": "model",
            "name": "Model",
            "category": "model",
            "currentValue": "auto",
        }],
    }


def main():
    log_path = os.environ.get("NIGHTME_KIRO_MOCK_LOG", "")
    log = open(log_path, "a", buffering=1, encoding="utf-8") if log_path else None

    while True:
        line = sys.stdin.readline()
        if not line:
            break
        line = line.strip()
        if not line:
            continue

        if log:
            log.write(line + "\n")
            log.flush()

        try:
            frame = json.loads(line)
        except ValueError:
            continue

        method = frame.get("method")
        frame_id = frame.get("id")

        if method == "initialize":
            send({
                "jsonrpc": "2.0",
                "id": frame_id,
                "result": {
                    "protocolVersion": 1,
                    "agentCapabilities": {"loadSession": True},
                },
            })
        elif method in ("session/new", "session/load"):
            send({
                "jsonrpc": "2.0",
                "id": frame_id,
                "result": session_result(),
            })
        elif method == "session/prompt":
            turn = threading.Thread(target=run_turn, args=(frame_id,))
            turn.daemon = True
            turn.start()
        elif method == "session/cancel":
            # A notification: nothing waits for an answer.
            pass
        elif frame_id in permission_events:
            permission_events.pop(frame_id).set()


if __name__ == "__main__":
    main()
