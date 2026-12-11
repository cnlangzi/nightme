package me

// The Data keys this package's outcomes carry.
//
// A key names a fact, not a category: the status says which branch
// the work took. A key with no value does not appear at all.
const (
	// KeyIterations is how many rounds the run was asked to make.
	KeyIterations = "iterations"
	// KeyNextRunAt is when the run fires next: the moment of the next
	// trigger, in the local time of the daemon.
	KeyNextRunAt = "next_run_at"
	// KeyRunID is the id of the run.
	KeyRunID = "run_id"
	// KeySchedule is the cron expression the run waits for. Several
	// expressions are joined by a comma.
	KeySchedule = "schedule"
	// KeyStep is the id of the step the command acted on.
	KeyStep = "step"
	// KeyWorkflow is the name of the workflow.
	KeyWorkflow = "workflow"
)

// nextRunAtLayout is how the moment of the next trigger is written.
//
// The moment is the wall clock of the daemon: the cron expression is
// read in the local timezone, so the time is the one the operator reads
// off their own clock.
const nextRunAtLayout = "2006-01-02 15:04"
