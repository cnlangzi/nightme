package review

// The record of a review: what the groups said, the findings that
// have not been delivered yet, and the state of every group.
//
// The record is what a review leaves behind between its rounds: the
// findings of the groups that finished wait there until every group
// is in.

import (
	"errors"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

// testRecord builds a review record the way a finished run leaves it:
// the state of every group, what the groups that finished said, and
// the plan that named them.
func testRecord(outcomes []reviewOutcome, contributions []reviewContribution,
	plan []agent.ReviewPlanGroup,
) reviewRecord {
	var rec reviewRecord
	rec.merge(reviewRun{outcomes: outcomes, contributions: contributions, plan: plan})
	return rec
}

// testContribution is what a group that finished says: its output and
// the findings it found.
func testContribution(pattern string, findings ...agent.ReviewFinding) reviewContribution {
	return reviewContribution{
		pattern:  pattern,
		text:     "the findings of " + pattern,
		findings: findings,
		parsed:   true,
	}
}

// TestRecord_MergeKeepsTheFindingsOfEveryRound: the record
// accumulates — the findings of the second round join the ones of the
// first, and both rounds' contributions stay.
func TestRecord_MergeKeepsTheFindingsOfEveryRound(t *testing.T) {
	rec := testRecord(
		[]reviewOutcome{{pattern: "**/*.go"}},
		[]reviewContribution{
			testContribution("**/*.go", agent.ReviewFinding{Path: "a.go", Content: "the first"}),
		},
		nil,
	)
	rec.merge(reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.ts"}},
		contributions: []reviewContribution{
			testContribution("**/*.ts", agent.ReviewFinding{Path: "b.ts", Content: "the second"}),
		},
	})

	if len(rec.findings) != 2 {
		t.Fatalf("the record holds %d findings, want 2", len(rec.findings))
	}
	if len(rec.contributions) != 2 {
		t.Errorf("the record holds %d contributions, want 2", len(rec.contributions))
	}
	if rec.delivered {
		t.Error("the record says its findings were delivered")
	}
}

// TestRecord_MergeDropsTheRepeatedFinding: the same group reporting
// the same finding twice keeps one — the finding's identity is the
// group, the path and the content.
//
// Two groups reporting the same path and content are two findings:
// each group's word is its own.
func TestRecord_MergeDropsTheRepeatedFinding(t *testing.T) {
	finding := agent.ReviewFinding{Path: "a.go", Line: "42", Severity: agent.SeverityHigh, Content: "the problem"}
	rec := testRecord(
		[]reviewOutcome{{pattern: "**/*.go"}},
		[]reviewContribution{testContribution("**/*.go", finding)},
		nil,
	)
	rec.merge(reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.go"}},
		contributions: []reviewContribution{
			testContribution("**/*.go", agent.ReviewFinding{
				Path: "a.go", Line: "99", Severity: agent.SeverityLow, Content: "the problem",
			}),
		},
	})
	if len(rec.findings) != 1 {
		t.Fatalf("the record holds %d findings, want 1", len(rec.findings))
	}
	if rec.findings[0].finding.Line != "42" {
		t.Errorf("the finding's line = %q, want the first one (%q)", rec.findings[0].finding.Line, "42")
	}
	if rec.findings[0].finding.Severity != agent.SeverityHigh {
		t.Errorf("the finding's severity = %q, want the first one (%q)",
			rec.findings[0].finding.Severity, agent.SeverityHigh)
	}

	other := testRecord(
		[]reviewOutcome{{pattern: "**/*.go"}},
		[]reviewContribution{testContribution("**/*.go", finding)},
		nil,
	)
	other.merge(reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.ts"}},
		contributions: []reviewContribution{
			testContribution("**/*.ts", agent.ReviewFinding{Path: "a.go", Content: "the problem"}),
		},
	})
	if len(other.findings) != 2 {
		t.Errorf("the record holds %d findings, want 2 — two groups, two findings", len(other.findings))
	}
}

// TestRecord_ANewReviewAbandonsTheGroupsThatFailed: a new review does
// not carry the groups that failed over — they have had their one
// recovery chance. The groups that finished stay, with their findings.
func TestRecord_ANewReviewAbandonsTheGroupsThatFailed(t *testing.T) {
	rec := testRecord(
		[]reviewOutcome{
			{pattern: "**/*.go"},
			{pattern: "**/*.ts", err: errors.New("boom")},
		},
		[]reviewContribution{
			testContribution("**/*.go", agent.ReviewFinding{Path: "a.go", Content: "the problem"}),
		},
		nil,
	)
	rec.merge(reviewRun{
		kind: reviewKindReview,
		outcomes: []reviewOutcome{
			{pattern: "**/*.rs"},
			{pattern: "**/*.py"},
		},
		contributions: []reviewContribution{
			testContribution("**/*.rs"),
			testContribution("**/*.py"),
		},
	})

	if len(rec.outcomes) != 3 {
		t.Fatalf("the record holds %d outcomes, want 3 (the group that finished and the two of this round)", len(rec.outcomes))
	}
	for _, o := range rec.outcomes {
		if o.pattern == "**/*.ts" {
			t.Errorf("the group that failed is still in the review: %+v", o)
		}
	}
	if failed := rec.failedGroups(); len(failed) != 0 {
		t.Errorf("the failure block names %d groups, want none", len(failed))
	}
	if len(rec.findings) != 1 {
		t.Errorf("the record holds %d findings, want the one of the group that finished", len(rec.findings))
	}
}

// TestRecord_RecordOfAnotherContextIsDropped: a record that belongs to
// another conversation goes when a round writes this one — the chat
// moved on, and the groups and findings of the old conversation are
// not its own.
func TestRecord_RecordOfAnotherContextIsDropped(t *testing.T) {
	f := NewFactory()
	f.record("chat-a", "agent-x", reviewContext{cwd: "/ws", sessionID: "sess-1"}, reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.go", err: errors.New("boom")}},
	})

	f.record("chat-a", "agent-x", reviewContext{cwd: "/ws", sessionID: "sess-2"}, reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.ts"}},
	})

	rec, ok := f.lookup("chat-a")
	if !ok {
		t.Fatal("the record is gone")
	}
	if len(rec.outcomes) != 1 {
		t.Fatalf("the record holds %d outcomes, want the one of this round", len(rec.outcomes))
	}
	if rec.outcomes[0].pattern != "**/*.ts" {
		t.Errorf("the record holds the group of the old conversation: %+v", rec.outcomes[0])
	}
}

// TestRecord_AnOlderRoundDoesNotDropTheNewerFailure: a round that
// started before the round that wrote the states does not touch them —
// it may not drop the groups the newer round found failed.
func TestRecord_AnOlderRoundDoesNotDropTheNewerFailure(t *testing.T) {
	rec := testRecord(
		[]reviewOutcome{{pattern: "**/*.go", err: errors.New("boom")}},
		nil,
		nil,
	)
	rec.generation = 2
	rec.merge(reviewRun{
		id:       1,
		kind:     reviewKindReview,
		outcomes: []reviewOutcome{{pattern: "**/*.go", err: errors.New("boom")}},
	})

	if len(rec.outcomes) != 1 {
		t.Fatalf("the record holds %d outcomes, want the newer round's one", len(rec.outcomes))
	}
	if !rec.pending() {
		t.Error("the record is not pending any more — the newer round's failed group is gone")
	}
}

// TestFactory_DeliveryLeavesANewerRoundsRecordAlone: a newer round
// that merged while the delivery was in flight owns the record — the
// delivery does not wipe its groups.
func TestFactory_DeliveryLeavesANewerRoundsRecordAlone(t *testing.T) {
	f := NewFactory()
	f.record("chat-a", "agent-x", reviewContext{cwd: "/ws"}, reviewRun{
		id:       1,
		outcomes: []reviewOutcome{{pattern: "**/*.go"}},
	})
	// A newer round merges while the first one is still in flight.
	f.record("chat-a", "agent-x", reviewContext{cwd: "/ws"}, reviewRun{
		id:       2,
		outcomes: []reviewOutcome{{pattern: "**/*.ts", err: errors.New("boom")}},
	})

	// The first round's delivery lands late.
	f.markDelivered("chat-a", 1)

	rec, ok := f.lookup("chat-a")
	if !ok {
		t.Fatal("the record is gone")
	}
	if len(rec.outcomes) != 2 {
		t.Fatalf("the record holds %d outcomes, want the groups of both rounds", len(rec.outcomes))
	}
	if !rec.pending() {
		t.Error("the newer round's failed group is gone")
	}
	if rec.delivered {
		t.Error("the record says the review was delivered")
	}
}

// TestRecord_PendingUntilEveryGroupFinished: the review is pending
// while a group of it has not finished — a group whose recovery
// attempt is spent counts too: the review it belongs to is not
// complete, whatever happens to the group next.
func TestRecord_PendingUntilEveryGroupFinished(t *testing.T) {
	cases := []struct {
		name    string
		outcome reviewOutcome
		pending bool
	}{
		{"the group reached the agent", reviewOutcome{pattern: "**/*.go", sessionID: "sess-go", err: errors.New("boom")}, true},
		{"the group kept its prompt", reviewOutcome{pattern: "**/*.go", prompt: "the prompt", err: errors.New("boom")}, true},
		{"the group's recovery attempt is spent", reviewOutcome{pattern: "**/*.go", sessionID: "sess-go", spent: true, err: errors.New("boom")}, true},
		{"the group reached neither the agent nor a prompt", reviewOutcome{pattern: "**/*.go", err: errors.New("boom")}, true},
		{"the group finished", reviewOutcome{pattern: "**/*.go"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := testRecord([]reviewOutcome{tc.outcome}, nil, nil)
			if got := rec.pending(); got != tc.pending {
				t.Errorf("pending() = %v, want %v", got, tc.pending)
			}
		})
	}
}

// TestRecord_RecoverableGroupsAreTheOnesAContinuationCanPickUp: the
// groups a continuation can still finish — the ones whose recovery
// chance is not spent and that have something to recover with.
func TestRecord_RecoverableGroupsAreTheOnesAContinuationCanPickUp(t *testing.T) {
	cases := []struct {
		name        string
		outcome     reviewOutcome
		recoverable int
	}{
		{"the group reached the agent", reviewOutcome{pattern: "**/*.go", sessionID: "sess-go", err: errors.New("boom")}, 1},
		{"the group kept its prompt", reviewOutcome{pattern: "**/*.go", prompt: "the prompt", err: errors.New("boom")}, 1},
		{"the group's recovery attempt is spent", reviewOutcome{pattern: "**/*.go", sessionID: "sess-go", spent: true, err: errors.New("boom")}, 0},
		{"the group reached neither the agent nor a prompt", reviewOutcome{pattern: "**/*.go", err: errors.New("boom")}, 0},
		{"the group finished", reviewOutcome{pattern: "**/*.go"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := testRecord([]reviewOutcome{tc.outcome}, nil, nil)
			if got := rec.recoverableGroups(); got != tc.recoverable {
				t.Errorf("recoverableGroups() = %d, want %d", got, tc.recoverable)
			}
		})
	}
}

// TestRecord_MergedDocumentRebuildsTheReview: the merged document is
// rebuilt from the record — the groups that finished carry their own
// output, the group that failed carries the error that ended it.
func TestRecord_MergedDocumentRebuildsTheReview(t *testing.T) {
	rec := testRecord(
		[]reviewOutcome{
			{pattern: "**/*.go", files: []string{"a.go", "b.go"}},
			{pattern: "**/*.ts", files: []string{"c.ts"}, err: errors.New("boom")},
		},
		[]reviewContribution{
			{pattern: "**/*.go", files: []string{"a.go", "b.go"}, text: "the go findings"},
		},
		[]agent.ReviewPlanGroup{
			{Pattern: "**/*.go"},
			{Pattern: "**/*.ts"},
		},
	)

	want := "Reviewed 2 groups.\n\n" +
		"### Group: pattern **/*.go — files: a.go, b.go\n\n" +
		"the go findings\n\n" +
		"### Group: pattern **/*.ts — failed: boom"
	if got := rec.mergedDocument(); got != want {
		t.Errorf("the merged document is:\\n%s\\nwant:\\n%s", got, want)
	}
}

// TestRecord_ContributingOutputsKeepTheLatestWord: the group's
// latest output is its current word, and an earlier output that only
// repeats it does not go into the document again.
func TestRecord_ContributingOutputsKeepTheLatestWord(t *testing.T) {
	finding := agent.ReviewFinding{Path: "a.go", Content: "the problem"}
	rec := testRecord(
		[]reviewOutcome{{pattern: "**/*.go"}},
		[]reviewContribution{
			{pattern: "**/*.go", text: "the first output", findings: []agent.ReviewFinding{finding}},
		},
		nil,
	)
	rec.merge(reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.go"}},
		contributions: []reviewContribution{
			{pattern: "**/*.go", text: "the same output again", findings: []agent.ReviewFinding{finding}},
		},
	})

	outputs := rec.contributingOutputs("", "**/*.go", nil)
	if len(outputs) != 1 || outputs[0].text != "the same output again" {
		t.Errorf("the contributing outputs are %v, want the latest one alone", outputs)
	}
}

// TestRecord_ContributingOutputsKeepTheUniqueFinding: an earlier
// output that carries a finding the later one does not have stays in
// the document — the agent needs to know what that finding says.
func TestRecord_ContributingOutputsKeepTheUniqueFinding(t *testing.T) {
	rec := testRecord(
		[]reviewOutcome{{pattern: "**/*.go"}},
		[]reviewContribution{
			{pattern: "**/*.go", text: "the first output", findings: []agent.ReviewFinding{
				{Path: "a.go", Content: "the problem"},
			}},
		},
		nil,
	)
	rec.merge(reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.go"}},
		contributions: []reviewContribution{
			{pattern: "**/*.go", text: "the later output", findings: []agent.ReviewFinding{
				{Path: "b.go", Content: "another problem"},
			}},
		},
	})

	outputs := rec.contributingOutputs("", "**/*.go", nil)
	if len(outputs) != 2 {
		t.Fatalf("the contributing outputs are %v, want both", outputs)
	}
	if outputs[0].text != "the first output" || outputs[1].text != "the later output" {
		t.Errorf("the contributing outputs are %v, want them in the order they arrived", outputs)
	}
}

// TestFactory_DeliveredRecordIsEmpty: the delivery empties the
// record — the next review starts from scratch, and the merged
// document of an empty record says nothing.
func TestFactory_DeliveredRecordIsEmpty(t *testing.T) {
	f := NewFactory()
	f.record("chat-a", "agent-x", reviewContext{cwd: "/ws"}, reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.go"}},
		contributions: []reviewContribution{
			{pattern: "**/*.go", text: "the output", findings: []agent.ReviewFinding{
				{Path: "a.go", Content: "the problem"},
			}},
		},
	})
	f.markDelivered("chat-a", 0)

	rec, ok := f.lookup("chat-a")
	if !ok {
		t.Fatal("the record was not found")
	}
	if !rec.delivered {
		t.Error("the record does not know that the review was delivered")
	}
	if len(rec.outcomes) != 0 {
		t.Errorf("the delivered record still holds %d outcomes, want none", len(rec.outcomes))
	}
	if len(rec.contributions) != 0 {
		t.Errorf("the delivered record still holds %d contributions, want none", len(rec.contributions))
	}
	if len(rec.findings) != 0 {
		t.Errorf("the delivered record still holds %d findings, want none", len(rec.findings))
	}
	if doc := rec.mergedDocument(); strings.Contains(doc, "the output") {
		t.Errorf("the delivered output is in the document again:\n%s", doc)
	}

	// The next review starts from scratch: its group count is its own.
	f.record("chat-a", "agent-x", reviewContext{cwd: "/ws"}, reviewRun{
		kind:     reviewKindReview,
		outcomes: []reviewOutcome{{pattern: "**/*.ts"}},
	})
	rec, ok = f.lookup("chat-a")
	if !ok {
		t.Fatal("the record is gone")
	}
	if len(rec.outcomes) != 1 {
		t.Errorf("the record holds %d outcomes, want the one of the new review", len(rec.outcomes))
	}
	if rec.outcomes[0].pattern != "**/*.ts" {
		t.Errorf("the record holds a group of the delivered review: %+v", rec.outcomes[0])
	}
}

// TestRecord_AnOlderRoundDoesNotOverwriteTheNewerState: a run that
// started before the round that wrote the states does not overwrite
// them — it only adds what it found.
func TestRecord_AnOlderRoundDoesNotOverwriteTheNewerState(t *testing.T) {
	rec := testRecord(
		[]reviewOutcome{{pattern: "**/*.go", err: errors.New("boom"), sessionID: "sess-go"}},
		nil,
		nil,
	)
	rec.generation = 2
	rec.merge(reviewRun{
		id:       1,
		outcomes: []reviewOutcome{{pattern: "**/*.go", err: errors.New("boom"), sessionID: "sess-go"}},
	})

	if len(rec.outcomes) != 1 {
		t.Fatalf("the record holds %d outcomes, want 1", len(rec.outcomes))
	}
	if rec.outcomes[0].err == nil {
		t.Error("the older round's state replaced the newer one")
	}
}

// TestRecord_MergeReplacesTheGroupState: the newer word about a group
// wins — a group that ran again and succeeded is a group that
// succeeded.
func TestRecord_MergeReplacesTheGroupState(t *testing.T) {
	rec := testRecord(
		[]reviewOutcome{{pattern: "**/*.go", sessionID: "sess-go", err: errors.New("boom")}},
		nil,
		nil,
	)
	rec.merge(reviewRun{
		outcomes: []reviewOutcome{{pattern: "**/*.go", sessionID: "sess-go"}},
		plan:     []agent.ReviewPlanGroup{{Pattern: "**/*.go"}},
	})

	if len(rec.outcomes) != 1 {
		t.Fatalf("the record holds %d outcomes, want 1", len(rec.outcomes))
	}
	if rec.outcomes[0].err != nil {
		t.Errorf("the group still carries the failure of the round before: %+v", rec.outcomes[0])
	}
	if rec.pending() {
		t.Error("the review is pending although every group finished")
	}
}
