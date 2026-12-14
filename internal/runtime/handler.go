// handler.go — per-ChatSession AgentEvent → OutboundMessage
// translation.
//
// NewEventHandler is the per-cs factory the runtime installs
// via WireRuntimeCallbacksAndRestore. The handler translates
// AgentEvent → OutboundMessage and dispatches via the channel,
// with a configurable outbound.OutboundPolicy chain layered between
// translate and send (see policy.go).
//
// The handler factory is exported so cmd/nightme tests (and
// any future runtime-internal caller) can install it on a
// per-cs basis without going through the full
// Manager.WithOnCreate → WireRuntimeCallbacksAndRestore path.

package runtime

import (
	"context"
	"log/slog"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/gateway/outbound"
	"github.com/cnlangzi/nightme/internal/messages"
)

// NewEventHandler returns the per-event callback installed on
// every ChatSession by the runtime. The callback translates
// AgentEvent → OutboundMessage and dispatches via the channel.
//
// The optional policies slice lets callers customise the
// post-translate behaviour (/think gate, /tools gate are the
// defaults; see outbound.DefaultPolicies). GitStatus stamping is no longer
// a policy — it happens at the outbound Emitter chokepoint
// (outbound.Options.GitStatusLookup) and is invisible here. When
// policies is empty, outbound.DefaultPolicies is used. To add a custom
// policy, append it after outbound.DefaultPolicies(...) — order
// matters; the first drop wins.
//
// chatID is passed by ChatSession's readPump directly (the
// ChatSession knows its own ChatID); the handler doesn't need
// to look it up.
//
// userMsgID is the current turn's single anchor (passed by
// readPump from AgentSession.currentPrompt.LastMessageID; F-53
// moved it there from the deleted cs.currentTurnUserMsgID
// scalar). The handler stamps it onto OutboundMessage.ReplyTo
// so each Channel can route the event to its own per-userMsgID
// receipt (card / thread / DOM node). Empty when the event has
// no anchor (startup EventAgentReady, post-/use while no Prompt
// is active, etc.) — Channel falls back to plain text.
//
// v1.3 (SPEC §2.2): 1 turn : 1 anchor. Receipt rendering and
// FSM are Channel-internal; Gateway only knows about userMsgID.
//
// Per-cs construction (not per-Mgr): the F-think / F-tools
// gates (now extracted as outbound.OutboundPolicy) read cs.ThinkMode() /
// cs.ToolsMode() on every relevant event, and the readPump
// fires only for ChatSessions that already exist, so the
// ChatSession is statically known at install time. Capturing
// it in the closure eliminates the per-event mgr.Get round-
// trip (RLock + map lookup). mgr is still passed because
// EventAgentReady persistence needs mgr.PersistAgentSession,
// which is the cold path (once per AgentSession lifetime,
// not per event).
//
// F-54: the handler takes a typed chatsession.AgentEventEnvelope
// (delivered by cs.AgentEventBus). The legacy
// `chatsession.EventHandler` callback signature is gone — see docs/SPEC.md §1.2.
func NewEventHandler(
	em messages.Emitter,
	cs *chatsession.ChatSession,
	mgr *chatsession.Manager,
	logger *slog.Logger,
	sbDeps chatsession.GitStatusDeps,
	policies ...outbound.OutboundPolicy,
) func(env chatsession.AgentEventEnvelope) {
	// Per-cs closure. No per-handler mutable state needed anymore:
	// the bridge layer now attaches per-turn Usage to the SAME
	// AgentResultEvent that delivers the final text (claudecode
	// result.usage + result.modelUsage; Pi message_end.usage), so
	// the runtime does not buffer OutResult waiting for a follow-up
	// usage event. F-52 / AgentEvent-flattening unified the data on
	// a single wire event; this collapsing was the bridge-layer
	// artefact it dissolved.
	if len(policies) == 0 {
		policies = outbound.DefaultPolicies(sbDeps, cs, logger)
	}
	return func(env chatsession.AgentEventEnvelope) {
		chatID, s, ev, userMsgID := env.ChatID, env.AgentSession, env.Event, env.UserMsgID
		// Capture the agent's own session id so the next respawn can
		// replay `--resume <id>` (claude) or `session/load <id>`
		// (cursor). We persist immediately on every non-empty
		// SessionID different from what we already hold. Bridges
		// decide when their id is durable to resume and stamp
		// ev.SessionID only at that point; the runtime doesn't
		// reason about per-bridge timing. (Cursor pre-creates
		// store.db at session/new so its id is durable
		// immediately — see bridge/cursor/stub.go.)
		//
		// Guard: a blank SessionID does not wipe a previously
		// captured id. Some bridges re-emit EventAgentReady after a
		// child restart with a blank SessionID.
		//
		// Guard: skip the whole block when ev.SessionID equals
		// what we already hold, so a long-lived bridge re-emitting
		// the same id (e.g. cursor on every Done{settled}) doesn't
		// rewrite agent_sessions.json once per turn.
		if ev.SessionID != "" && s.SessionID() != ev.SessionID {
			s.SetSessionID(ev.SessionID)
			if mgr != nil {
				if err := mgr.PersistAgentSession(s); err != nil && logger != nil {
					logger.Warn("persist agent session (init) failed",
						"chat_id", chatID,
						"agent_session_id", s.ID,
						"err", err)
				}
			}
		}
		// F-45 §1.4: capture model. Originally only on
		// EventAgentReady (matching the SessionID capture above);
		// broadened to ANY non-empty ev.Model so bridges whose
		// wire doesn't carry the model at handshake (e.g. ACP,
		// whose initialize / session/new responses don't report
		// it) can still populate s.Model() from a later
		// usage_update / session_info_update that the bridge
		// stamps via deliver(). SetModel is idempotent — empty
		// incoming values don't overwrite, so the broadened
		// guard is safe for existing bridges that already
		// populate Ready.Model.
		if ev.Model != "" {
			s.SetModel(ev.Model)
		}
		// Per-event usage flows from bridge → out.Usage (via
		// gateway.Translate) → StatusBar.Usage (via
		// StatusBarStampPolicy → StampFromAS) → channel footer. The
		// runtime is a passive pass-through; no accumulation, no
		// dedup, no priority. Usage rides on EventAgentResult
		// (populated by the bridges via AgentResultEvent.Usage) —
		// AgentDoneEvent.Usage is not currently surfaced because
		// gateway.Translate drops EventAgentDone events before the
		// runtime applies policies.
		//
		// PersistIfDirty is no longer driven from here (the
		// cumulative-dirty trigger is gone with cross-turn usage
		// aggregation). Future per-AgentSession dirty state can
		// hook in without changing call sites — see
		// AgentSession.PersistIfDirty for the new contract.
		// F-49 compaction tracking removed: bridges no longer
		// emit a dedicated compaction event; runtime is a pure
		// pass-through.

		// Translate the AgentEvent to an OutboundMessage.
		translatedAt := time.Now()
		out, ok := outbound.TranslateFor(chatID, s.ID, *ev)
		if !ok {
			if logger != nil {
				logger.Debug("runtime: Translate dropped event",
					"chat_id", chatID,
					"kind", ev.Kind.String(),
					"agent_session_id", s.ID)
			}
			// Translate drops events that don't surface to the
			// channel (EventAgentDone, EventAgentCompaction
			// (F-49 deleted), thread-only kinds, etc.). The
			// runtime no longer folds usage anywhere — Agent is a
			// passive pass-through, and the channel-side footer
			// reads ctx.Usage directly from OutboundMessage on the
			// OK path below. Done. Usage, if any, dies with the
			// dropped event (channel never sees it). See
			// docs/channel/feishu-rendering.md §A10 for
			// the per-turn snapshot contract.
			return
		}
		// A question card is the one outbound message the user has to
		// answer for the agent to move on, so the hop that built it
		// is logged with the request it answers.
		if isAnswerCard(out) && logger != nil {
			_, requestKey, _ := agent.ParseKeyedChoiceRequestID(out.Choice.RequestID)
			logger.Info("runtime: answer card translated",
				"chat_id", chatID,
				"agent_session_id", s.ID,
				"request_id", out.Choice.RequestID,
				"request_key", requestKey,
				"step_ms", time.Since(translatedAt).Milliseconds())
		}
		// The runtime is a passive pass-through: out.Usage is
		// populated by gateway.Translate from the bridge event
		// (AgentResultEvent.Usage / AgentDoneEvent.Usage) and rendered
		// verbatim by the channel footer. No accumulation, no
		// dedup, no priority — bridges are free to populate
		// either field and the channel reads out.Usage directly.
		//
		// Stamp the current turn's anchor so the Channel can
		// route to the right per-userMsgID receipt. ReplyTo
		// stays empty for orphan events (EventAgentReady at
		// startup, internal logs) — Channel renders those as
		// plain text.
		out.ReplyTo = userMsgID

		// F-CLAUDE-PRINT-002: identity (Agent / Model / SessionID)
		// is sticky on the AgentSession (set by EventAgentReady
		// once at session start). Per-event bridge events
		// (EventAgentResult, EventAgentText, etc.) don't carry
		// these fields — translate leaves the flat identity
		// fields empty on those events. Stamp them here from the
		// AS state so the Channel always has them. Out-of-band
		// /override: dispatcher that wants a different model
		// (one-shot /gtw commit on a cheaper model) sets
		// out.Model itself; the `if == ""` guard below respects
		// that override.
		if out.AgentName == "" {
			out.AgentName = s.Agent
		}
		if out.Model == "" {
			out.Model = s.Model()
		}
		if out.SessionID == "" {
			out.SessionID = s.SessionID()
		}
		if out.Workspace == "" {
			out.Workspace = s.Cwd
		}
		// Pre-stamp git from the emitting AS so warm events don't
		// pick up SelectedCwd via Emitter.GitStatusLookup (§3.3).
		if out.GitStatus == nil && s != nil && s.Cwd != "" && cs != nil {
			out.GitStatus = cs.GitStatusAt(context.Background(), s.Cwd, s)
		}

		// ══════════════════════════════════════════════════════════════════
		// ⭐ F-63 核心不变量:Heartbeat 观测必须在 Policy 链之前 ⭐
		// ══════════════════════════════════════════════════════════════════
		//
		// /think off (ThinkModeGatePolicy) 和 /tools off
		// (ToolsModeGatePolicy) 是显示策略,不是 agent 行为策略。它们
		// 在下面的 Policy.Apply 时 drop 消息,但 agent 实际上仍在
		// thinking / 调工具。计数器必须反映真实动作,放在 policy
		// 之前才能保证 /think off / /tools off 期间数字也照常累计。
		//
		// 守护测试:handler_test.go::TestEventHandler_ThinkOff_StillCounts
		// 和 TestEventHandler_ToolsOff_StillCounts。任一破坏即 test fail。
		//
		// OutHeartbeat 自身不发到这里——这是 OutboundKind 由
		// gateway.Translate 从 AgentEvent 翻译出来的产物,
		// OutHeartbeat 是观测结果经 em.Send 二次产出,不会进入
		// Observe 路径,所以也不会自递归。
		if userMsgID != "" && cs != nil && cs.Heartbeat() != nil {
			// Observe is the single choke point for both
			// counting (OutThinking / OutToolStart) and terminal
			// flip (OutResult → Done/Error by msg.Err). The
			// follow-up emit fires whenever something visible
			// changed — counter bump OR status transition — so
			// the receipt PATCHes its header to ✅ / ❌ on the
			// OutResult branch and to 💭 N · 🔧 M · ⏱ HH:MM:SS
			// during counting activity. Ordering invariant
			// (F-63 §3.2): Observe runs BEFORE the policy chain,
			// so /think off / /tools off gates below can never
			// suppress the counter increment. See heartbeat.go
			// Observe doc for the per-kind action table.
			if cs.Heartbeat().Observe(userMsgID, out) {
				sendHeartbeatFollowUp(em, logger, chatID, userMsgID,
					"observe:"+out.Kind.String(), cs.Heartbeat().Snapshot(userMsgID))
			}
		}

		// Apply outbound.OutboundPolicy chain. Each policy may mutate
		// out (e.g. StatusBarStampPolicy fills out.StatusBar)
		// or short-circuit with drop=true (e.g. ThinkMode /
		// ToolsMode gates when the corresponding mode is Hide).
		// The runtime never inspects a policy's verdict — it
		// just hands the message to the next policy / em.Send.
		//
		// F-63: the heartbeat observe above runs BEFORE this loop,
		// so even when a policy drops the original Out* (e.g. /think
		// off hides OutThinking), the heartbeat counter has already
		// been incremented and the OutHeartbeat follow-up has
		// already been sent. See F-63 §3.2 for the invariant.
		for _, p := range policies {
			if p.Apply(&out, env) {
				return
			}
		}

		sentAt := time.Now()
		_, err := em.Send(context.Background(), out)
		// Whether the card reached the chat is what tells a user
		// apart from an agent that waits for an answer nobody can
		// give, so the hop is logged with the request it answers.
		if isAnswerCard(out) && logger != nil {
			_, requestKey, _ := agent.ParseKeyedChoiceRequestID(out.Choice.RequestID)
			if err != nil {
				logger.Warn("runtime: answer card send failed",
					"chat_id", chatID,
					"user_msg_id", userMsgID,
					"agent_session_id", s.ID,
					"request_id", out.Choice.RequestID,
					"request_key", requestKey,
					"send_elapsed_ms", time.Since(sentAt).Milliseconds(),
					"err", err)
			} else {
				logger.Info("runtime: answer card sent",
					"chat_id", chatID,
					"user_msg_id", userMsgID,
					"agent_session_id", s.ID,
					"request_id", out.Choice.RequestID,
					"request_key", requestKey,
					"send_elapsed_ms", time.Since(sentAt).Milliseconds())
			}
		} else if err != nil && logger != nil {
			logger.Warn("channel send failed",
				"chat_id", chatID,
				"user_msg_id", userMsgID,
				"agent_session_id", s.ID,
				"err", err)
		}
		if logger != nil {
			logger.Debug("runtime: ch.Send dispatched",
				"chat_id", chatID,
				"user_msg_id", userMsgID,
				"agent_session_id", s.ID,
				"kind", out.Kind.String(),
				"text_len", len(out.Text))
		}
	}
}

// isAnswerCard reports whether the outbound message is a card the
// user answers for the agent: a tool approval or a question. The
// chat's own decision cards are not one — they are the chat asking
// the user something, not the agent.
func isAnswerCard(out messages.OutboundMessage) bool {
	if out.Kind != messages.OutChoice || out.Choice == nil {
		return false
	}
	return out.Choice.Kind == messages.ChoiceKindPermission ||
		out.Choice.Kind == messages.ChoiceKindQuestion
}
