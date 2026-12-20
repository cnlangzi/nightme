package review

// The Data keys this package's outcomes carry.
//
// A key names a fact, not a category: the status says which branch
// the work took. A key with no value does not appear at all.
//
// A count is a decimal string and a boolean is "true" or "false".
const (
	// KeyAbandoned is how many groups a submission gave up on: the
	// groups that failed and were dropped from the review for good.
	// Their findings went with them.
	KeyAbandoned = "abandoned"
	// BoolKeyAddressed says whether the findings were acted on: the
	// workspace carries a new commit or a new change since the
	// findings went out. It is absent when the review found no
	// findings, when the agent's turn did not end cleanly, and when
	// the workspace could not be read.
	BoolKeyAddressed = "addressed"
	// KeyAgent is the name of the agent that ran the review.
	KeyAgent = "agent"
	// KeyContinuedGroups is how many groups a continuation finished.
	KeyContinuedGroups = "continued_groups"
	// KeyDelivered says whether the findings were handed to the agent.
	BoolKeyDelivered = "delivered"
	// KeyElapsed is how long the cancelled review had run.
	KeyElapsed = "elapsed"
	// KeyFindings is how many findings the review collected.
	KeyFindings = "findings"
	// KeyGroups is how many groups the review's group set holds: the
	// groups the verdict counts and the findings come from. A
	// submission gives up on the groups that failed — KeyAbandoned
	// counts them, and they are not in this count.
	KeyGroups = "groups"
	// KeyKind is which run was cancelled: review or continue.
	KeyKind = "kind"
	// BoolKeyPending says whether the findings were delivered: "true"
	// means they were not — the review is not complete yet, or the
	// chat moved on while the review ran. The key is absent once the
	// findings reached the agent.
	BoolKeyPending = "pending"
	// BoolKeyQueued says whether the findings were handed to the
	// chat's agent session: "true" means they are on their way — they
	// wait in the chat's message queue for the agent session, and they
	// become a turn of their own.
	BoolKeyQueued = "queued"
	// KeyScope is the scope the runner was written in: global, repo or
	// default.
	KeyScope = "scope"
	// KeyTimedOutGroups is how many groups ran out of time.
	KeyTimedOutGroups = "timed_out_groups"
	// KeyUnfinished is the number of review groups a continuation can
	// still pick up. It is the switch a consumer reads to decide how
	// to pick the work up — the chain of a step hands the unfinished
	// part over to the next agent, and the count is what tells it
	// that there is a part to hand over.
	//
	// A group whose recovery chance is spent does not count: a
	// continuation cannot finish it, and handing it over would spin
	// the chain on work nobody can pick up.
	//
	// The count is a number, not a list: the groups themselves stay
	// with the run that produced them.
	KeyUnfinished = "unfinished"
)
