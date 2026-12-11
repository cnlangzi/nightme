// session.go — the agent sessions the personal agent runs.
//
// A run speaks in four kinds of session. Every session hangs under one
// message: the anchor of every event the session sends. The chat
// renders the events of a session onto the card of that message — the
// way it renders a coding agent's turn.
//
// A round opens its own card: its first event goes out without an
// anchor, the chat answers with the id of the card it wrote, and the
// round goes on with that card.
//
// The run's own session is the exception: it posts no message. Its
// anchor is the message that started the run, and the chat folds the
// run's entries into the card it already holds for that message.
//
// A decision opens a card of its own the same way a round does: the
// line that says the agent takes the workflow over is the first entry
// of the card, and every judgment of that step lands on it.
//
// The state of the run opens a card of its own: the line that says
// where the run stands is the first entry of that card, and the chat
// renders the rest of the state onto it. The card of the state is the
// latest card of the round: the run goes on with it. The state the
// operator asks for lands on the card of the command's own message
// instead.
//
// The package speaks the standard outbound vocabulary
// (internal/messages), and the chat renders it. The blocks the run
// publishes itself — the overview of the run and the block that names
// the run a round belongs to — are entries of a card, and the chat
// renders them as such.
package me

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/llm"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/pkg/outcome"
	"github.com/cnlangzi/nightme/pkg/wfe"
)

// sessionKind is what a session of the run is.
type sessionKind string

const (
	// sessionRun is the session of the run itself: it hangs under the
	// message that started the run.
	sessionRun sessionKind = "run"
	// sessionRound is the session of one round of one job: the round
	// opens its own card.
	sessionRound sessionKind = "round"
	// sessionDecision is the session of one decision: the card of a
	// decision is the card of the step the decision is about.
	sessionDecision sessionKind = "decision"
	// sessionRecord is the session of the record a finished run
	// leaves behind: it rides on the card of the run, or on the card
	// of the stop when the operator stopped the run.
	sessionRecord sessionKind = "record"
)

// meAgentName is the name the sessions of the personal agent carry.
const meAgentName = "me"

// session is one agent session the run owns.
//
// The session hangs under one message: the anchor of every event the
// session sends. The chat renders the events onto the card of that
// message.
type session struct {
	// kind is what the session is.
	kind sessionKind
	// anchor is the message the session's events hang under. It is
	// empty when the chat refused the message: the session's events
	// then fall back to the chat's orphan handling.
	anchor string
	// id names the session: the run's id, the round's identity or
	// the decision's number.
	id string
	// job and round name the round the session is about. They are
	// empty for the sessions that are not about a round.
	job   string
	round int
	// step is the step the card of a decision is about. It is empty
	// for the sessions that are not about a step.
	step string
	// reason is the reason the decision was taken. The reason is
	// published once: a judgment that comes to the same reason again
	// adds nothing to the card.
	reason string
}

// decisionLine is what the takeover of the workflow says.
//
// The line opens the card of the decision: the chat renders the
// decision onto the card of that entry.
const decisionLine = "NightMe is taking over the workflow"

// openRunSession opens the session of the run.
//
// The session hangs under the message that started the run: the run
// posts no message of its own, and the chat folds the run's entries
// into the card it already holds for that message.
//
// A run that no message started — a synthetic inbound, a command
// without a message id — has no such card: its entries go to the
// chat's orphan handling, and the chat shows each of them on a card
// of its own.
//
// The session carries the plan of the run and nothing else: what the
// run is stays the same from the start to the end, and the state of the
// work is published on its own.
func (s *Service) openRunSession(ctx context.Context, r *run, anchor string) {
	sess := &session{kind: sessionRun, id: r.id, anchor: anchor}
	r.setRunSession(sess)
	r.setGitStatus(s.gitStatus(r))
	s.publishInit(ctx, r, sess)
	s.publishReply(ctx, r, sess, r.runCard())
}

// openRoundSession opens the session of a job round.
//
// The round opens its own card: the tree of the rounds goes out
// without an anchor, the chat answers with the id of the card it
// wrote, and everything the round publishes from now on lands on that
// card. The card carries the tree of the rounds of the run and the
// steps of the round as its checklist. The checklist follows the steps
// of the round: the card shows what the round has done.
//
// A chat that cannot name the card leaves the round without an
// anchor: the run goes on, and the round's events fall back to the
// chat's orphan handling.
func (s *Service) openRoundSession(ctx context.Context, r *run, it iteration) {
	sess := &session{kind: sessionRound, id: r.roundIdentity(it), job: it.job, round: it.round}
	r.resetRound()
	// The round starts when its card opens: the first action of the
	// round follows a moment later.
	r.setRoundStarted(it, s.now())
	// The card of the round is opened by the tree: the chat writes a
	// card of its own and answers with the id of that card.
	sess.anchor = s.publishReply(ctx, r, sess, r.roundsTree(it))
	// The run goes on with the card of the round: everything the run
	// publishes from now on lands on it, and the card it replaces
	// keeps what it had. The round joins the run once its card is
	// known: a run that asks for the state in the meantime sees a
	// round that is not there yet.
	r.setRoundSession(sess)
	r.rememberRoundSession(it, sess)
	s.publishTasks(ctx, r, sess, r.roundTasks(it.job, it.round))
}

// showState publishes the state of the run on a card of its own.
//
// The run reports its state: the state opens a card of its own, and the
// chat renders the state onto that card.
func (s *Service) showState(ctx context.Context, r *run) {
	// No message of the operator's own and no answer: the state opens a
	// card of its own.
	s.answerCommand(ctx, r, "", "")
}

// showStateOnPause publishes the state of the run when it stops by
// itself.
//
// A card of the decision is open: the run stops on the card of the
// step it was judged at, and a card of its own would say the same
// thing twice. The round keeps the card it has.
//
// The card of a decision stays open until the run judges another step,
// so a pause that comes later publishes no state card either. The
// operator asks for the state with `/me status` whenever they want it:
// that answer lands on the card of their own command.
func (s *Service) showStateOnPause(ctx context.Context, r *run) {
	if r.decisionSessionRef() != nil {
		return
	}
	s.showState(ctx, r)
}

// stateSession builds the session the state of the run is published in.
//
// The state the operator asks for rides in the session of the round the
// run is in: the card of that round is the card the state goes on.
//
// The state the run publishes on its own opens a card of its own, and
// that card is a session of its own: stateSessionID names it.
func (r *run) stateSession(it iteration, inRound bool) *session {
	sess := &session{kind: sessionRun, id: r.id}
	if inRound {
		sess.kind = sessionRound
		sess.id = r.roundIdentity(it)
		sess.job = it.job
		sess.round = it.round
	}
	return sess
}

// stateSessionID names the session of a card the state opens.
//
// Every state the run publishes opens a card of its own, and every card
// of its own is a session of its own. The name is what the chat shows
// in the footer of that card: the state names itself the way a
// decision does.
func (r *run) stateSessionID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stateCount++
	return fmt.Sprintf("state-%d", r.stateCount)
}

// recordSessionID names the session of the record that opens a card of
// its own.
//
// The name carries the run it accounts for: the footer of the card
// says which run the record belongs to.
func (r *run) recordSessionID() string {
	return r.id + "-record"
}

// adoptState makes the card of the state the card the round goes on
// with.
//
// The card of the state is the latest card of the round: the run goes
// on with it, and the card it replaces keeps the content it had.
//
// The run may have moved on to another round while the state was on its
// way: the card of the round stays the one it had.
//
// A card the run opened for itself is a card of a pause. The operator
// may take the pause away while the state is on its way — the run goes
// on, and the operator is answered on the card of their own command.
// The card of the pause is then a snapshot of a moment that has passed,
// and it does not take the card of the round.
func (s *Service) adoptState(r *run, sess *session, it iteration, inRound, own bool) {
	now, still := r.roundIteration()
	if !inRound || !still || now != it || sess.anchor == "" {
		return
	}
	if own && !r.pausePending() {
		return
	}
	r.setRoundSession(sess)
	r.rememberRoundSession(it, sess)
}

// publishState publishes the state of the run in the given session.
//
// The state is a snapshot: the phase line of the run, the tree of the
// rounds and the checklist of the round the run is in.
//
// The session names itself before the state goes on it: see
// answerCommand.
func (s *Service) publishState(ctx context.Context, r *run, sess *session, it iteration, inRound bool) {
	s.publishReply(ctx, r, sess, r.phaseLine())
	s.publishStateBody(ctx, r, sess, it, inRound)
}

// publishStateBody publishes the state of the round the run is in.
//
// The body is the tree of the rounds and the checklist of the round. A
// run that has not entered a round yet has no round state to show: the
// body says nothing.
//
// A run that waits for its schedule has no round to draw: the schedule
// is what it has, and the schedule is what the body shows.
func (s *Service) publishStateBody(ctx context.Context, r *run, sess *session, it iteration, inRound bool) {
	if !inRound {
		if r.isWaiting() {
			s.publishReply(ctx, r, sess, r.scheduleBlock())
		}
		return
	}
	s.publishReply(ctx, r, sess, r.roundsTree(it))
	s.publishTasks(ctx, r, sess, r.roundTasks(it.job, it.round))
}

// openDecisionSession opens the session of a decision.
//
// The card of a decision belongs to the step the decision is about: a
// step that is judged again in a row goes on with the card it has. A
// judgment about another step ends that card — the verdict rides in
// its footer — and a step the run comes back to opens a card of its
// own: one card belongs to one stretch of judgments.
//
// The step is the one the run is on (budgetStep): a judgment that
// names no step falls back to the step the plan may run now, and then
// to the step that ran last.
//
// The card is opened by the line that says the agent takes the
// workflow over. The line goes out without an anchor, the chat answers
// with the id of the card it wrote, and every entry of the decision
// lands on that card from now on.
func (s *Service) openDecisionSession(ctx context.Context, r *run) {
	step := r.budgetStep()
	if sess := r.decisionSessionRef(); sess != nil && sess.step == step {
		// The step is judged again: the card of the step takes the
		// judgment.
		s.publishReason(ctx, r, sess)
		return
	}
	// The decision that was open is over: its verdict rides in its own
	// footer.
	s.closeDecisionSession(ctx, r)
	r.mu.Lock()
	r.decisionCount++
	id := fmt.Sprintf("decision-%d", r.decisionCount)
	r.mu.Unlock()
	r.resetDecisionUsage()

	sess := &session{kind: sessionDecision, id: id, step: step}
	sess.anchor = s.publishReply(ctx, r, sess, decisionTakeover(step))
	r.setDecisionSession(sess)
	s.publishInit(ctx, r, sess)
	s.publishReason(ctx, r, sess)
}

// decisionTakeover renders the line that opens the card of a decision.
//
// The line names the step the agent takes over: the card is read on
// its own, and the step says what the decision is about. It carries
// the mark of the agent in bold: the takeover has to be seen at once
// among the entries of the card.
func decisionTakeover(stepID string) string {
	line := decisionLine
	if stepID != "" {
		line += " · " + stepID
	}
	return fmt.Sprintf("**%s%s**", BotMark, line)
}

// publishReason publishes why the decision was taken.
//
// The reason of a step is published once: a judgment that comes to the
// same reason again adds nothing to the card. A reason that changed is
// a new entry.
func (s *Service) publishReason(ctx context.Context, r *run, sess *session) {
	reason := r.decisionReasonLine()
	if reason == "" || reason == sess.reason {
		return
	}
	s.publishReply(ctx, r, sess, reason)
	sess.reason = reason
}

// switchRoundSession moves the run to the session of the round it is
// in.
//
// Every round gets a session of its own, and a card of its own: the
// round opens the card and goes on with it. The card of the round that
// ended stays in the chat as the record of that round: the engine
// clears the round's step records when the next round starts, so the
// finished card cannot be rebuilt afterwards. A run that comes back to
// a round goes on with the card that round has: the checklist of the
// round refreshes it in place.
//
// The switch happens before the first command of the round is sent to
// the chat, so the card of a round stands in front of the commands of
// that round.
func (s *Service) switchRoundSession(ctx context.Context, r *run, it iteration) {
	if it.job == "" {
		return
	}
	current := r.roundSessionRef()
	if current != nil && current.job == it.job && current.round == it.round {
		// The run is already in that round.
		return
	}
	// The round the run was in is over.
	s.closeRoundSession(ctx, r)
	if sess, known := r.roundSessionOf(it); known && sess != nil {
		// The round has a session of its own: the run goes back to it.
		r.setRoundSession(sess)
		r.resetRound()
		// The round starts again when the run enters it again.
		r.setRoundStarted(it, s.now())
		s.publishTasks(ctx, r, sess, r.roundTasks(it.job, it.round))
		return
	}
	s.openRoundSession(ctx, r, it)
}

// closeRoundSession ends the session of the round the run is in.
//
// The round's card says what the round came to, and the verdict of
// the round rides in its footer.
//
// A round that ended quietly says nothing else: it leaves the tree and
// the checklist of the card open, and the verdict is all it has.
func (s *Service) closeRoundSession(ctx context.Context, r *run) {
	sess := r.roundSessionRef()
	if sess == nil {
		return
	}
	rec := r.closeRound(sess.job, sess.round, s.now())
	ctx = context.WithoutCancel(r.ctx)
	if !r.skippedRound(sess.job, sess.round) {
		s.publishReply(ctx, r, sess, roundEndedLine(rec))
		s.publishReply(ctx, r, sess, decisionsText(rec))
	}
	s.publishResult(ctx, r, sess, strconv.Itoa(rec.Outcome.Status))
	r.setRoundSession(nil)
}

// closeDecisionSession ends the session of the decision that is open.
//
// The verdict of the decision rides in the session's footer.
func (s *Service) closeDecisionSession(ctx context.Context, r *run) {
	sess := r.decisionSessionRef()
	if sess == nil {
		return
	}
	ctx = context.WithoutCancel(r.ctx)
	s.publishResult(ctx, r, sess, r.decisionVerdict())
	r.setDecisionSession(nil)
}

// runVerdict renders how the run ended.
//
// The summary of the run says what it did; a run that has no summary
// says the phase it ended in.
func (r *run) runVerdict() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.summary != "" {
		return r.summary
	}
	return string(r.phase)
}

// decisionVerdict renders what the decision came to.
//
// The verdict is what the model decided: the command it picked, or
// what it asked for.
func (r *run) decisionVerdict() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.wakes) == 0 {
		return ""
	}
	return r.wakes[len(r.wakes)-1].What
}

// decisionReasonLine renders why the decision was taken.
//
// The line is the judgment the workflow could not decide on, and the
// error of the step the judgment is about.
func (r *run) decisionReasonLine() string {
	r.mu.Lock()
	reason := r.judgment
	stepID := r.judgmentStep
	errText := ""
	if stepID != "" {
		errText = r.stepErrorLocked(stepID)
	}
	r.mu.Unlock()
	switch {
	case reason != "" && errText != "":
		return "reason: " + reason + " — " + errText
	case reason != "":
		return "reason: " + reason
	case errText != "":
		return "reason: " + errText
	}
	return ""
}

// stepErrorLocked returns the error of a step. The caller holds the
// lock.
func (r *run) stepErrorLocked(stepID string) string {
	for _, st := range r.state.Steps {
		if st.ID != stepID {
			continue
		}
		if st.Outcome.StatusText != "" && !st.Outcome.Succeeded() {
			return st.Outcome.StatusText
		}
	}
	return ""
}

// roundOutcome returns what a round of a job came to.
//
// The verdict is the last action the round took: the outcome of the
// step that ended it.
func (r *run) roundOutcome(job string, round int) outcome.Outcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.policy.History) - 1; i >= 0; i-- {
		rec := r.policy.History[i]
		if rec.StepID == "" {
			continue
		}
		if wfe.JobOf(r.workflow, rec.StepID) != job {
			continue
		}
		if rec.Round != round {
			continue
		}
		return rec.Outcome
	}
	return outcome.Outcome{}
}

// roundIdentity renders the name of a job round.
//
// A run that waits for a schedule works through its workflow again and
// again: the name of its round carries the pass, so every pass owns a
// card of its own.
func (r *run) roundIdentity(it iteration) string {
	r.mu.Lock()
	pass := r.triggers
	r.mu.Unlock()
	name := fmt.Sprintf("%s · round %d", it.job, it.round)
	if pass > 1 {
		name += fmt.Sprintf(" · pass %d", pass)
	}
	return name
}

// publishInit announces the session to the chat.
//
// The chat turns the announcement into the session's identity line:
// the agent, the model and the session's own name.
func (s *Service) publishInit(ctx context.Context, r *run, sess *session) {
	if sess == nil {
		return
	}
	s.emit(ctx, r, sess, messages.OutboundMessage{
		Kind:      messages.OutInit,
		SessionID: sess.id,
		Model:     r.modelName(),
		AgentName: meAgentName,
		Workspace: r.workCwd(),
	})
}

// publishRecordInit announces the record of the run on the card the
// chat opened for it.
//
// The announcement carries the verdict of the run: a chat stamps the
// footer of a card as a whole, so the stamp that lands last on the
// card has to carry the verdict itself.
func (s *Service) publishRecordInit(ctx context.Context, r *run, sess *session) {
	if sess == nil {
		return
	}
	s.emit(ctx, r, sess, messages.OutboundMessage{
		Kind:          messages.OutInit,
		SessionID:     sess.id,
		Model:         r.modelName(),
		AgentName:     meAgentName,
		Workspace:     r.workCwd(),
		SessionResult: r.runVerdict(),
	})
}

// publishTasks publishes the checklist of a session.
//
// The snapshot is the whole list: the chat renders it as the card's
// checklist and replaces the previous one with it.
func (s *Service) publishTasks(ctx context.Context, r *run, sess *session, items []agent.AgentTaskItem) {
	if sess == nil {
		return
	}
	s.emit(ctx, r, sess, messages.OutboundMessage{
		Kind:     messages.OutTaskUpdate,
		TaskList: &agent.AgentTaskListEvent{Items: items},
	})
}

// refreshRoundTasks publishes the checklist of the round the run is in.
//
// The checklist belongs to the latest card of the round: a card that
// was left behind keeps the checklist of the moment it was left. The
// run publishes it once per step, so the card shows what the round has
// done so far.
//
// A run that is in no round has no checklist to publish.
func (s *Service) refreshRoundTasks(r *run) {
	sess := r.roundSessionRef()
	if sess == nil {
		return
	}
	it, inRound := r.roundIteration()
	if !inRound {
		return
	}
	s.publishTasks(context.WithoutCancel(r.ctx), r, sess, r.roundTasks(it.job, it.round))
}

// publishReply publishes one entry of a session.
//
// The entry is what the session has to say: the reason a decision was
// taken, the words a model spoke, the outcome of a step.
//
// It returns the id of the chat message the entry landed on: the
// session that opened its card takes that id as its anchor.
func (s *Service) publishReply(ctx context.Context, r *run, sess *session, text string) string {
	if sess == nil || strings.TrimSpace(text) == "" {
		return ""
	}
	return s.emit(ctx, r, sess, messages.OutboundMessage{
		Kind: messages.OutReply,
		Text: text,
	})
}

// publishRecord publishes the record of the run.
//
// The record is the last word of the run: it carries the verdict in
// its footer, so the card of the run still says how the run ended
// after the record lands on it.
//
// It returns the id of the chat message the record landed on: the
// record that opens a card of its own takes that id as its anchor.
func (s *Service) publishRecord(ctx context.Context, r *run, sess *session, text string) string {
	if sess == nil || strings.TrimSpace(text) == "" {
		return ""
	}
	return s.emit(ctx, r, sess, messages.OutboundMessage{
		Kind:          messages.OutReply,
		Text:          text,
		SessionResult: r.runVerdict(),
	})
}

// publishResult ends a session.
//
// The verdict rides in the session's footer: the chat stamps the
// footer and leaves the card where it is.
func (s *Service) publishResult(ctx context.Context, r *run, sess *session, verdict string) {
	if sess == nil {
		return
	}
	s.emit(ctx, r, sess, messages.OutboundMessage{
		Kind: messages.OutResult,
		// The body is empty: the verdict is the footer of the card,
		// not a message of its own.
		Result:        &agent.AgentResultEvent{},
		SessionResult: verdict,
	})
}

// modelName returns the name of the model the run thinks with.
//
// The decision model reports the name it answered with; the chat
// model does not, so the run shows what it knows.
func (r *run) modelName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.system1Model
}

// sessionUsage returns what a session spent.
//
// The run session shows what the whole run spent, the round session
// what the round spent and the decision session what the decision
// spent.
func (r *run) sessionUsage(sess *session) llm.Usage {
	if sess == nil {
		return llm.Usage{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch sess.kind {
	case sessionRound:
		return r.roundUsage
	case sessionDecision:
		return r.decisionUsage
	default:
		usage := r.system1Usage
		usage.Add(r.system2Usage)
		return usage
	}
}

// gitStatusTimeout is how long the repository facts may take to read.
const gitStatusTimeout = 5 * time.Second

// gitStatus returns the repository facts of the run's workspace.
//
// The facts ride in the footer's workspace line: where the run works
// and which branch it is on.
func (s *Service) gitStatus(r *run) *messages.GitStatus {
	dir := s.workDir(r)
	if dir == "" {
		return nil
	}
	status := &messages.GitStatus{Workspace: dir}
	if s.cfg.Git == nil {
		return status
	}
	// The git call must not hold the run: a repository that hangs
	// would hang the run with it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), gitStatusTimeout)
	defer cancel()
	out, _, err := s.cfg.Git.Run(ctx, dir, "status", "--porcelain", "--branch")
	if err != nil {
		return status
	}
	branch := gitBranch(out)
	if branch == "" {
		return status
	}
	status.Snapshot = &messages.GitStatusSnapshot{Branch: branch}
	return status
}

// gitBranch reads the branch out of a `git status --porcelain
// --branch` answer.
//
// The answer's first line names the branch: "## main...origin/main"
// or "## main".
func gitBranch(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "## ") {
			continue
		}
		name := strings.TrimPrefix(line, "## ")
		if idx := strings.IndexAny(name, "..."); idx >= 0 {
			name = name[:idx]
		}
		return strings.TrimSpace(name)
	}
	return ""
}
