// timeout.go — the per-group silence threshold of a review run, and
// what the chat is told when it fires.
//
// A review fan-out runs one subagent per group. A subagent that stops
// producing anything — a hung API call, a dead pipe the bridge never
// notices — would hold its group open forever. The threshold closes
// such a group on its own: the subagent is closed, the group is
// recorded as failed, and it stays resumable.
//
// The threshold is a silence window, not a deadline: every event on the
// group's session stream is a heartbeat that resets it. The window
// alone does not close a group — a bridge that batches its output says
// nothing while it works — so the group is judged only after its
// bridge was asked whether it still answers (see
// agent.WithReviewGroupTimeout). A bridge that answers means the group
// is busy: it keeps running, and the chat is told that it is quiet.
//
// The policy lives here, in the command layer; the watchdog lives in
// the agent package's fan-out core (agent.WithReviewGroupTimeout).

package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/config"
	"github.com/cnlangzi/nightme/internal/messages"
)

// resolveReviewTimeout picks the silence threshold of a review run: the
// --timeout flag of this invocation, else review.timeout from the
// config file, else the built-in default.
//
// The second return value is the notice the user must see — empty when
// the threshold was resolved without a problem. A broken config value
// is a warning, not a failure: the review still runs, with the
// built-in default.
func resolveReviewTimeout(spec Spec) (time.Duration, string) {
	if spec.TimeoutSet {
		return spec.Timeout, ""
	}
	path := config.DefaultPath()
	raw, err := readReviewTimeout(path)
	if err != nil {
		return agent.DefaultReviewGroupTimeout, fmt.Sprintf(
			"⚠️ cannot read review.timeout from %s: %v — using %s",
			path, err, agent.DefaultReviewGroupTimeout)
	}
	if raw == "" {
		return agent.DefaultReviewGroupTimeout, ""
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return agent.DefaultReviewGroupTimeout, fmt.Sprintf(
			"⚠️ review.timeout %q is not a duration — using %s",
			raw, agent.DefaultReviewGroupTimeout)
	}
	if d < 0 {
		return agent.DefaultReviewGroupTimeout, fmt.Sprintf(
			"⚠️ review.timeout %q must not be negative — using %s",
			raw, agent.DefaultReviewGroupTimeout)
	}
	return d, ""
}

// readReviewTimeout reads the persisted review.timeout from the config
// file at path. An empty string means "not configured".
//
// config.Load (not config.LoadDefault) is deliberate: LoadDefault
// probes the built-in agents and may persist a detected primary as a
// side effect, which a slash command must not cause.
func readReviewTimeout(path string) (string, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(cfg.Review.Timeout), nil
}

// isGroupTimeout reports whether a group's failure was a silence
// timeout.
func isGroupTimeout(err error) bool {
	return errors.Is(err, agent.ErrGroupTimeout)
}

// timedOutGroupNames names the groups of a run that timed out. The
// count of the timed-out groups is the length of the slice.
//
// The names go through the same code-span rule the verdict's failure
// block uses: a glob carries markdown metacharacters, and a glob left
// bare in the markdown stream turns the text around it bold.
func timedOutGroupNames(outcomes []reviewOutcome) []string {
	var names []string
	for _, o := range outcomes {
		if !isGroupTimeout(o.err) {
			continue
		}
		names = append(names, agent.CodeSpan(agent.ReviewGroupName(o.source, o.pattern)))
	}
	return names
}

// reviewTimeoutNotice renders the notice a run sends when one of its
// groups timed out: how many of them, how long the silence lasted, and
// which groups they were.
//
// The notice is the actionable half of the report — it names the groups
// and points at the command that picks them up again.
func reviewTimeoutNotice(outcomes []reviewOutcome, timeout time.Duration) string {
	names := timedOutGroupNames(outcomes)
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("⏱️ %d of %d subagents timed out — no heartbeat for %s (%s) → /review -c",
		len(names), len(outcomes), timeout, strings.Join(names, ", "))
}

// timeoutOutcomeData adds the timed-out group count to a run's outcome
// data. A run without a timed-out group carries no key.
func timeoutOutcomeData(data map[string]string, outcomes []reviewOutcome) map[string]string {
	if n := len(timedOutGroupNames(outcomes)); n > 0 {
		data[KeyTimedOutGroups] = fmt.Sprintf("%d", n)
	}
	return data
}

// stallObserver returns the agent.WithReviewGroupStallObserver callback
// of a review run: it tells the chat that a group went quiet past its
// threshold and is still alive.
//
// The callback runs on the goroutine that drives the group's watchdog,
// not on the group's own goroutine: a channel that is slow holds that
// watchdog back, but the group's event stream keeps moving.
func stallObserver(ctx context.Context, em messages.Emitter, collector *outcomeCollector,
	chatID, replyTo, runner string,
) func(agent.ReviewGroupStall) {
	return func(stall agent.ReviewGroupStall) {
		groups := collector.noteStall(stall.Group)
		total := collector.planSize()
		if total < len(groups) {
			total = len(groups)
		}
		sendReviewLine(ctx, em, chatID, replyTo, runner,
			renderStallLine(groups, total, stall.Silent))
	}
}

// renderStallLine renders the notice a run sends when a group went
// quiet but its bridge answered: how many of the run's groups are in
// that state, how long they have been quiet, and which they are.
//
// The names go through the same code-span rule the timeout notice
// uses: a glob carries markdown metacharacters, and a glob left bare
// in the markdown stream turns the text around it bold.
func renderStallLine(groups []string, total int, silent time.Duration) string {
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = agent.CodeSpan(g)
	}
	return fmt.Sprintf("⏱️ %d of %d subagents silent for %s but still alive (%s) — they keep running",
		len(groups), total, silent, strings.Join(names, ", "))
}
