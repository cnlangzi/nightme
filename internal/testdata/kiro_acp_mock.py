#!/usr/bin/env python3
"""A fake Kiro ACP server for the kiro bridge tests.

It speaks the same wire as `kiro-cli acp --agent-engine v3`:

  - initialize   -> protocolVersion + loadSession capability
  - session/new  -> a session id + model and autopilot config options
  - session/set_config_option -> refreshed option list (or -32602)
  - session/prompt -> a reply chunk that carries the deepseek DSML
    markup; a session/request_permission with kiro's four options
    when autopilot is not on (or NIGHTME_KIRO_MOCK_ASK=1); and the
    end_turn response once the permission is answered
  - session/cancel -> accepted as a notification (no answer)

Every frame it reads is appended to the log file named by the
NIGHTME_KIRO_MOCK_LOG environment variable, so a test can assert on
the exact wire the bridge produced (the cancel frame's shape, for
instance). Each text chunk it sends is logged under a `sentChunk` key,
so a test can see how the reply was cut.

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

# Session posture. Starts off so a test that never sees the
# autopilot write still asks; a successful write of "on" turns
# asking off unless NIGHTME_KIRO_MOCK_ASK=1.
_autopilot = ["off"]
_autopilot_lock = threading.Lock()


def send(frame):
    sys.stdout.write(json.dumps(frame, ensure_ascii=False) + "\n")
    sys.stdout.flush()


# log_handle is the wire log, opened in main().
log_handle = None


def log_sent_chunk(text):
    """Record a text chunk the mock sent.

    The received-frame log cannot show how the reply was cut, so the
    sent chunks go into the same file under a distinct key.
    """
    if log_handle:
        log_handle.write(json.dumps({"sentChunk": text}, ensure_ascii=False) + "\n")
        log_handle.flush()


def reply_chunks():
    """The reply text, split the way the test asks for.

    NIGHTME_KIRO_MOCK_SPLIT is the rune offset the reply is cut at
    (0 = one chunk). The server chooses where to cut, so a test can
    put the cut inside the DSML marker.
    """
    text = REPLY_PROSE + "\n\n" + REPLY_MARKUP
    try:
        split = int(os.environ.get("NIGHTME_KIRO_MOCK_SPLIT", "0"))
    except ValueError:
        split = 0
    if split <= 0 or split >= len(text):
        return [text]
    return [text[:split], text[split:]]


def env_flag(name):
    return os.environ.get(name, "") == "1"


def current_autopilot():
    with _autopilot_lock:
        return _autopilot[0]


def set_autopilot(value):
    with _autopilot_lock:
        _autopilot[0] = value


def should_ask():
    """Whether this turn emits session/request_permission.

    Autopilot on means the agent runs tools without asking. The
    MOCK_ASK flag forces the ask anyway, so mapping tests and the
    one-shot drain fallback still have a permission request.
    """
    if env_flag("NIGHTME_KIRO_MOCK_ASK"):
        return True
    return current_autopilot() != "on"


def config_options():
    return [
        {
            "type": "select",
            "id": "model",
            "name": "Model",
            "category": "model",
            "currentValue": "auto",
        },
        {
            "type": "select",
            "id": "autopilot",
            "name": "Autopilot",
            "currentValue": current_autopilot(),
        },
    ]


def run_turn(prompt_id):
    """Answer one prompt: reply text, maybe ask for permission, end the turn."""
    for chunk in reply_chunks():
        log_sent_chunk(chunk)
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": SESSION_ID,
                "update": {
                    "sessionUpdate": "agent_message_chunk",
                    "content": {"type": "text", "text": chunk},
                },
            },
        })

    if should_ask():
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
        "configOptions": config_options(),
    }


def handle_set_config_option(frame):
    frame_id = frame.get("id")
    params = frame.get("params") or {}
    config_id = params.get("configId", "")
    value = params.get("value", "")

    if env_flag("NIGHTME_KIRO_MOCK_REJECT_AUTOPILOT"):
        send({
            "jsonrpc": "2.0",
            "id": frame_id,
            "error": {"code": -32602, "message": "Invalid params: unknown option"},
        })
        return

    if config_id == "autopilot" and not env_flag("NIGHTME_KIRO_MOCK_STALE_AUTOPILOT"):
        set_autopilot(value)

    send({
        "jsonrpc": "2.0",
        "id": frame_id,
        "result": {"configOptions": config_options()},
    })


def main():
    global log_handle
    log_path = os.environ.get("NIGHTME_KIRO_MOCK_LOG", "")
    log = open(log_path, "a", buffering=1, encoding="utf-8") if log_path else None
    log_handle = log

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
        elif method == "session/set_config_option":
            handle_set_config_option(frame)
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
