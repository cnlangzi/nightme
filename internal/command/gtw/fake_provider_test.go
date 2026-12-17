package gtw

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// fakeGitProvider is a test-only GitProvider that returns
// pre-set issues / errors and records every call. Used by
// fix_remote_integration_test.go to drive /gtw fix ID mode
// end-to-end without touching github.com / gitlab.com.
//
// Tests construct one via newFakeGitProvider(kind, host),
// seed it via SetIssue / SetGetIssueErr / SetAddIssueLabelErr /
// SetRemoveIssueLabelErr, then wire the package-level fakeDetect
// into deps.Detect so runFixRemote's `detect(ctx, remoteURL,
// prober)` returns it.
//
// Recording: every method appends a fakeProviderCall to .calls
// under the provider's own mutex so concurrent tests (or a
// test that intentionally fires two provider actions in
// parallel) don't race the slice.
type fakeGitProvider struct {
	kind    ProviderKind
	host    string
	version string

	mu sync.Mutex

	// Per-issue responses. issueByID[id] is returned when
	// GetIssue is called; issueErr[id] is returned as error if
	// set (overrides issueByID). "default" sentinel is used when
	// id is not in the map.
	issueByID      map[int]*Issue
	issueErr       map[int]error
	updateIssueErr error
	closeIssueErr  error

	// ListIssues response. listIssues is returned as-is;
	// listIssuesErr wins when non-nil. A nil listIssues means
	// "the repository has no open issues".
	listIssues    []*Issue
	listIssuesErr error

	// ListBlockedBy response. blockedBy[id] is the blocker list
	// for that issue; blockedByErr[id] wins when set.
	blockedBy    map[int][]*Issue
	blockedByErr map[int]error

	// AddBlockedBy response. addBlockedByErr is returned by every
	// call; addBlockedByFn, when set, answers per relation and
	// wins over it — lets a test fail one relation and let the
	// others through.
	addBlockedByErr error
	addBlockedByFn  func(id, blocker int) error

	// Generic response for AddIssueLabel / RemoveIssueLabel. Returning
	// nil = success.
	addIssueLabelErr    error
	removeIssueLabelErr error

	// Generic response for AddPRLabel. Returning nil = success.
	addPRLabelErr error

	// Per-call response for AddIssueLabel. When set, the function
	// answers instead of the generic error — lets a test fail one
	// specific call (e.g. the restore of a removed label) and let
	// the others through.
	addIssueLabelFn func(id int, label string) error

	// Generic response for CreateLabel. Returning nil = success.
	// Used by tests that simulate a label-create failure
	// (network / 403 / etc.) on the bootstrap path.
	createLabelErr error

	// ListLabels response. listLabels is the catalog the fake
	// reports; listLabelsErr wins when non-nil. A nil listLabels
	// means "the repository has no labels at all" — the state of a
	// repository whose catalog was never bootstrapped.
	listLabels    []string
	listLabelsErr error

	// Per-name response for CreateLabel. When a label name is
	// present in this map, createLabelErrFor[name] is returned
	// INSTEAD of the generic createLabelErr. Lets tests pin a
	// failure to a specific bootstrap step (e.g. "fail on the
	// second label, succeed on the first") to verify the
	// loop short-circuits mid-iteration.
	createLabelErrFor map[string]error

	// CreatePR response. createPRResp is the URL the fake
	// returns when createPRErr is nil. createPRErr wins when
	// non-nil (lets tests simulate failure modes).
	createPRResp string
	createPRErr  error

	// CreateIssue response. createIssueResp is returned when
	// createIssueErr is nil; createIssueErr wins when non-nil.
	createIssueResp *Issue
	createIssueErr  error
	createIssueFn   func(title, body string) (*Issue, error)

	// FindOpenPRForBranch response. findOpenPRResp is the PR
	// the fake returns when findOpenPRErr is nil. findOpenPRErr
	// wins when non-nil. Mirrors the prByHead / prErr split
	// (FindOpenPRForBranch and GetPR share the same shape, but
	// different error semantics — FindOpenPRForBranch is the
	// /gtw pr precheck where every error is surfaced).
	findOpenPRResp *PR
	findOpenPRErr  error

	// findOpenPRFn, when set, answers FindOpenPRForBranch per
	// head branch. It wins over findOpenPRResp / findOpenPRErr.
	// Lets a test give one branch an open PR and leave the
	// others without one.
	findOpenPRFn func(head string) (*PR, error)

	// GetPR response. prByHead[head] is returned when GetPR is
	// called with the matching head branch; prErr[head] wins
	// when set (overrides prByHead). Missing key returns
	// (nil, nil) so the footer render path treats it as "no
	// PR yet" — same fail-soft contract as the real providers.
	prByHead map[string]*PR
	prErr    map[string]error

	// FindPRForBranch response. prByBranch[head] is the PR the
	// fake reports for that head branch, whatever its state;
	// findPRByBranchErr[head] wins when set. Missing key returns
	// (nil, nil) — the branch never had a PR.
	//
	// findPRByBranchFn, when set, answers per head branch and
	// wins over both. It lets a test read the state of the world
	// at the moment of the lookup (e.g. "the branch is gone").
	prByBranch        map[string]*PR
	findPRByBranchErr map[string]error
	findPRByBranchFn  func(head string) (*PR, error)

	// PR label state. prLabels[number] is the label set the fake
	// reports for the PR with that number; removePRLabelErr is
	// returned by every RemovePRLabel call.
	prLabels         map[int][]string
	removePRLabelErr error

	// GetPRMergeState response. mergeStateByNumber[number] is
	// returned when GetPRMergeState is called with that number;
	// mergeStateErr[number] wins when set. mergeStateFn, when
	// set, answers per call and wins over both — it lets a test
	// make the platform compute the state on the second read.
	mergeStateByNumber map[int]*PRMergeState
	mergeStateErr      map[int]error
	mergeStateFn       func(number int) (*PRMergeState, error)

	// Recorded calls (chronological).
	calls []fakeProviderCall
}

// fakeProviderCall is a single recorded invocation. Fields are
// named after the interface method (one variant per interface
// method) so tests can pattern-match cleanly.
type fakeProviderCall struct {
	Method string // "GetIssue" / "ListIssues" / "ListBlockedBy" / "AddBlockedBy" / "AddIssueLabel" / "RemoveIssueLabel" / "AddPRLabel" / "CreatePR" / "GetPR" / "CreateLabel"
	Owner  string
	Repo   string
	ID     int
	Label  string // only set for AddIssueLabel / RemoveIssueLabel / AddPRLabel / CreateLabel
	Head   string // only set for CreatePR / GetPR

	// Blocker is only set for AddBlockedBy: the issue that
	// blocks the one named by ID.
	Blocker int

	// CreateLabel-only fields. Empty for the other methods.
	// Stored so tests can assert colour / description were
	// threaded through LabelMetaFor correctly.
	Color       string
	Description string

	// CreatePR-only fields. Empty for the other methods.
	Base    string
	PRTitle string
	PRBody  string
	PRURL   string // returned URL when CreatePRResp is set

	// Issue creation and update fields.
	IssueTitle string
	IssueBody  string
}

// newFakeGitProvider returns a minimal provider. Tests then
// seed issue maps / errors before driving /gtw fix.
func newFakeGitProvider(kind ProviderKind, host string) *fakeGitProvider {
	return &fakeGitProvider{
		kind:               kind,
		host:               host,
		version:            "v0.0.0-test",
		issueByID:          make(map[int]*Issue),
		issueErr:           make(map[int]error),
		prByHead:           make(map[string]*PR),
		prErr:              make(map[string]error),
		prByBranch:         make(map[string]*PR),
		findPRByBranchErr:  make(map[string]error),
		prLabels:           make(map[int][]string),
		mergeStateByNumber: make(map[int]*PRMergeState),
		mergeStateErr:      make(map[int]error),
		createLabelErrFor:  make(map[string]error),
		blockedBy:          make(map[int][]*Issue),
		blockedByErr:       make(map[int]error),
	}
}

// SetListIssues registers the response for ListIssues.
func (f *fakeGitProvider) SetListIssues(issues []*Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listIssues = issues
	f.listIssuesErr = nil
}

// SetListIssuesErr configures ListIssues to return err.
func (f *fakeGitProvider) SetListIssuesErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listIssuesErr = err
}

// SetListLabels registers the label catalog ListLabels reports.
func (f *fakeGitProvider) SetListLabels(labels []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listLabels = labels
	f.listLabelsErr = nil
}

// SetListLabelsErr configures ListLabels to return err. Wrap it to
// simulate a catalog read that cannot be completed (network, token
// scope, missing repo).
func (f *fakeGitProvider) SetListLabelsErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listLabelsErr = err
}

// SetBlockedBy registers the blockers of the issue with the given
// id. Pass nil to say "nothing blocks it".
func (f *fakeGitProvider) SetBlockedBy(id int, blockers []*Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockedBy[id] = blockers
	delete(f.blockedByErr, id)
}

// SetBlockedByErr configures ListBlockedBy(id) to return err.
// Wrap ErrRelationsUnsupported to simulate a platform without a
// relation graph.
func (f *fakeGitProvider) SetBlockedByErr(id int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockedByErr[id] = err
	delete(f.blockedBy, id)
}

// SetIssue registers `issue` as the response for GetIssue(id).
func (f *fakeGitProvider) SetIssue(id int, issue *Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueByID[id] = issue
	delete(f.issueErr, id)
}

// SetIssueAttachments patches the issue for `id` to include the
// given attachments. Convenience helper for tests that don't
// want to construct a full Issue literal just to add files.
func (f *fakeGitProvider) SetIssueAttachments(id int, atts []IssueAttachment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	iss, ok := f.issueByID[id]
	if !ok {
		iss = &Issue{ID: id}
		f.issueByID[id] = iss
	}
	cp := *iss
	cp.Attachments = atts
	f.issueByID[id] = &cp
}

// SetGetIssueErr registers `err` as the response for GetIssue(id).
// If `err` wraps ErrIssueNotFound (via fmt.Errorf("%w: ...", ...))
// the runFixRemote handler will surface "issue not found" to the
// user — that's the canonical way to simulate a 404.
func (f *fakeGitProvider) SetGetIssueErr(id int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueErr[id] = err
	delete(f.issueByID, id)
}

// SetAddIssueLabelErr configures the response for all AddIssueLabel
// calls. Used to simulate a label-API failure (network / 403 / etc.).
func (f *fakeGitProvider) SetAddIssueLabelErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addIssueLabelErr = err
}

// SetRemoveIssueLabelErr configures the response for all RemoveIssueLabel
// calls.
func (f *fakeGitProvider) SetRemoveIssueLabelErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeIssueLabelErr = err
}

// SetAddPRLabelErr configures the response for all AddPRLabel calls.
// Used to simulate a label-API failure on the pull request.
func (f *fakeGitProvider) SetAddPRLabelErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addPRLabelErr = err
}

// SetAddIssueLabelFunc makes AddIssueLabel answer through fn, so a
// test can fail one specific label (e.g. the restore of a removed
// label) and let the others through. fn wins over
// SetAddIssueLabelErr.
func (f *fakeGitProvider) SetAddIssueLabelFunc(fn func(id int, label string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addIssueLabelFn = fn
}

// SetCreateLabelErr configures the response for all CreateLabel
// calls. Used by the bootstrap-failure tests
// (TestFixRemote_CreateLabelFailure_RollsBack et al.) to
// simulate a label-create API failure.
func (f *fakeGitProvider) SetCreateLabelErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createLabelErr = err
}

// SetCreateLabelErrFor configures CreateLabel(name) to return
// `err`. Overrides the generic SetCreateLabelErr for the named
// label only. Use this to simulate a mid-loop bootstrap
// failure: previous labels in AllLabels succeed, the named
// one fails, and subsequent ones never run (loop short-
// circuits). Pass err=nil to remove the override.
func (f *fakeGitProvider) SetCreateLabelErrFor(name string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createLabelErrFor == nil {
		f.createLabelErrFor = map[string]error{}
	}
	if err == nil {
		delete(f.createLabelErrFor, name)
		return
	}
	f.createLabelErrFor[name] = err
}

// SetCreatePRResp configures the response for all CreatePR
// calls. The returned URL is what dispatchPR will echo in its
// ✅ card. Tests wrap the existing PR URL in ErrPRExists to
// simulate the "already exists" path; see SetCreatePRErr.
func (f *fakeGitProvider) SetCreatePRResp(url string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createPRResp = url
	f.createPRErr = nil
}

// SetCreatePRErr configures the error returned by CreatePR.
// Wrap ErrPRExists to simulate "PR already exists" so the
// dispatcher's branch can use errors.Is cleanly.
func (f *fakeGitProvider) SetCreatePRErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createPRErr = err
}

// SetCreateIssueResp configures the issue CreateIssue returns.
func (f *fakeGitProvider) SetCreateIssueResp(issue *Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createIssueResp = issue
	f.createIssueErr = nil
}

// SetCreateIssueErr configures the error CreateIssue returns.
func (f *fakeGitProvider) SetCreateIssueErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createIssueErr = err
}

// SetCreateIssueFunc makes CreateIssue answer through fn, so a test
// can vary the response per call. fn wins over Resp / Err.
func (f *fakeGitProvider) SetCreateIssueFunc(fn func(title, body string) (*Issue, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createIssueFn = fn
}

// SetFindOpenPRResp registers the response for FindOpenPRForBranch.
// Pass nil to simulate "no PR yet" (gate 2 pass); pass a
// non-nil PR to simulate "already open" (gate 2 fail).
func (f *fakeGitProvider) SetFindOpenPRResp(pr *PR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findOpenPRResp = pr
}

// SetFindOpenPRErr registers an error response for
// FindOpenPRForBranch — e.g. ErrCLINotInstalled or a wrapped
// unknown stderr. Wraps errors.Is-friendly sentinels so the
// dispatcher's switch can use errors.Is cleanly.
func (f *fakeGitProvider) SetFindOpenPRErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findOpenPRErr = err
}

// SetFindOpenPRFunc makes FindOpenPRForBranch answer through fn,
// so a test can vary the response per head branch. fn wins over
// Resp / Err.
func (f *fakeGitProvider) SetFindOpenPRFunc(fn func(head string) (*PR, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findOpenPRFn = fn
}

// SetPR registers `pr` as the response for GetPR(head). Tests
// use this to simulate a repository where the current head
// branch has an associated open PR / MR.
func (f *fakeGitProvider) SetPR(head string, pr *PR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prByHead[head] = pr
	delete(f.prErr, head)
}

// SetGetPRErr configures GetPR(head) to return err. Use this to
// simulate a provider-side failure (network down, auth expired,
// rate limit). No sentinel — the footer path treats any error
// as "no PR, omit Line 4".
func (f *fakeGitProvider) SetGetPRErr(head string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prErr[head] = err
	delete(f.prByHead, head)
}

// SetPRForBranch registers the PR FindPRForBranch reports for the
// given head branch — the lookup /gtw close uses, which sees the
// PRs of every state. Use it to seed a merged PR.
func (f *fakeGitProvider) SetPRForBranch(head string, pr *PR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prByBranch[head] = pr
	delete(f.findPRByBranchErr, head)
}

// SetFindPRForBranchErr configures FindPRForBranch(head) to return
// err.
func (f *fakeGitProvider) SetFindPRForBranchErr(head string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findPRByBranchErr[head] = err
	delete(f.prByBranch, head)
}

// SetFindPRForBranchFunc makes FindPRForBranch answer through fn,
// so a test can vary the answer per head branch — and read the
// state of the world at the moment of the lookup. fn wins over
// SetPRForBranch / SetFindPRForBranchErr.
func (f *fakeGitProvider) SetFindPRForBranchFunc(fn func(head string) (*PR, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findPRByBranchFn = fn
}

// SetPRLabels registers the labels the PR with the given number
// carries.
func (f *fakeGitProvider) SetPRLabels(number int, labels []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prLabels[number] = append([]string{}, labels...)
}

// SetRemovePRLabelErr configures the response for all
// RemovePRLabel calls.
func (f *fakeGitProvider) SetRemovePRLabelErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removePRLabelErr = err
}

// PRLabels returns the labels the fake holds for the PR with the
// given number. Lets a test assert what the PR carries after a
// close.
func (f *fakeGitProvider) PRLabels(number int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.prLabels[number]...)
}

// SetPRMergeState registers the merge state GetPRMergeState
// returns for the given pull request number.
func (f *fakeGitProvider) SetPRMergeState(number int, state *PRMergeState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergeStateByNumber[number] = state
	delete(f.mergeStateErr, number)
}

// SetPRMergeStateErr configures GetPRMergeState(number) to return
// err. Wrap ErrPRNotFound to simulate a pull request that does not
// exist.
func (f *fakeGitProvider) SetPRMergeStateErr(number int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergeStateErr[number] = err
	delete(f.mergeStateByNumber, number)
}

// SetPRMergeStateFunc makes GetPRMergeState answer through fn, so
// a test can vary the answer per read — the platform computing the
// merge state on its second read, for instance. fn wins over the
// per-number response and error.
func (f *fakeGitProvider) SetPRMergeStateFunc(fn func(number int) (*PRMergeState, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergeStateFn = fn
}

// Calls returns a snapshot of recorded calls (so the caller
// doesn't race the provider's mutex).
func (f *fakeGitProvider) Calls() []fakeProviderCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeProviderCall, len(f.calls))
	copy(out, f.calls)
	return out
}

// CallsByMethod filters Calls() by method name. Sugar for tests
// that only care about e.g. AddIssueLabel calls.
func (f *fakeGitProvider) CallsByMethod(method string) []fakeProviderCall {
	out := []fakeProviderCall{}
	for _, c := range f.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// IssueLabels returns the labels the fake holds for the issue with
// the given id. Lets a test assert what the issue carries after a
// fix claimed it.
func (f *fakeGitProvider) IssueLabels(id int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	iss, ok := f.issueByID[id]
	if !ok {
		return nil
	}
	return append([]string{}, iss.Labels...)
}

// --- GitProvider interface ---

func (f *fakeGitProvider) Kind() ProviderKind { return f.kind }
func (f *fakeGitProvider) Host() string       { return f.host }
func (f *fakeGitProvider) Version() string    { return f.version }

func (f *fakeGitProvider) GetIssue(_ context.Context, owner, repo string, id int) (*Issue, error) {
	f.mu.Lock()
	// Record first, then read response. Recording inside the
	// lock guarantees call order matches the order of method
	// invocations even when the test later reads Calls() under
	// its own lock.
	f.calls = append(f.calls, fakeProviderCall{
		Method: "GetIssue", Owner: owner, Repo: repo, ID: id,
	})
	if err, ok := f.issueErr[id]; ok {
		f.mu.Unlock()
		return nil, err
	}
	iss, ok := f.issueByID[id]
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: fake has no issue %d", ErrIssueNotFound, id)
	}
	// Defensive copy so the test's stored Issue can't be
	// mutated by downstream code.
	cp := *iss
	return &cp, nil
}

func (f *fakeGitProvider) ListIssues(_ context.Context, owner, repo string) ([]*Issue, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "ListIssues", Owner: owner, Repo: repo,
	})
	issues, err := f.listIssues, f.listIssuesErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]*Issue, len(issues))
	copy(out, issues)
	return out, nil
}

func (f *fakeGitProvider) ListBlockedBy(_ context.Context, owner, repo string, id int) ([]*Issue, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "ListBlockedBy", Owner: owner, Repo: repo, ID: id,
	})
	blockers, err := f.blockedBy[id], f.blockedByErr[id]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]*Issue, len(blockers))
	copy(out, blockers)
	return out, nil
}

// SetAddBlockedByErr configures the error returned by every
// AddBlockedBy call. Wrap ErrRelationsUnsupported to simulate a
// platform without a relation graph.
func (f *fakeGitProvider) SetAddBlockedByErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addBlockedByErr = err
}

// SetAddBlockedByFunc makes AddBlockedBy answer through fn, so a
// test can fail one relation and let the others through. fn wins
// over SetAddBlockedByErr.
func (f *fakeGitProvider) SetAddBlockedByFunc(fn func(id, blocker int) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addBlockedByFn = fn
}

func (f *fakeGitProvider) AddBlockedBy(_ context.Context, owner, repo string, id, blocker int) error {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "AddBlockedBy", Owner: owner, Repo: repo, ID: id, Blocker: blocker,
	})
	err, fn := f.addBlockedByErr, f.addBlockedByFn
	f.mu.Unlock()
	if fn != nil {
		return fn(id, blocker)
	}
	return err
}

func (f *fakeGitProvider) CreateIssue(_ context.Context, owner, repo, title, body string) (*Issue, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "CreateIssue", Owner: owner, Repo: repo, IssueTitle: title, IssueBody: body,
	})
	resp, err, fn := f.createIssueResp, f.createIssueErr, f.createIssueFn
	f.mu.Unlock()
	if fn != nil {
		return fn(title, body)
	}
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("fake has no CreateIssue response")
	}
	cp := *resp
	return &cp, nil
}

func (f *fakeGitProvider) UpdateIssue(_ context.Context, owner, repo string, id int, title, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "UpdateIssue", Owner: owner, Repo: repo, ID: id, IssueTitle: title, IssueBody: body,
	})
	if f.updateIssueErr != nil {
		return f.updateIssueErr
	}
	issue, ok := f.issueByID[id]
	if !ok {
		return ErrIssueNotFound
	}
	updated := *issue
	updated.Title, updated.Body = title, body
	f.issueByID[id] = &updated
	return nil
}

// CloseIssue records the call and closes the stored issue.
func (f *fakeGitProvider) CloseIssue(_ context.Context, owner, repo string, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "CloseIssue", Owner: owner, Repo: repo, ID: id,
	})
	if f.closeIssueErr != nil {
		return f.closeIssueErr
	}
	issue, ok := f.issueByID[id]
	if !ok {
		return ErrIssueNotFound
	}
	updated := *issue
	updated.State = "closed"
	f.issueByID[id] = &updated
	return nil
}

// AddIssueLabel records the call and updates the stored issue's
// label set, so a test can assert what the issue carries after a
// fix. gtw only ever adds a label: nothing here removes one.
func (f *fakeGitProvider) AddIssueLabel(_ context.Context, owner, repo string, id int, label string) error {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "AddIssueLabel", Owner: owner, Repo: repo, ID: id, Label: label,
	})
	err := f.addIssueLabelErr
	fn := f.addIssueLabelFn
	f.mu.Unlock()
	if fn != nil {
		err = fn(id, label)
	}
	if err == nil {
		f.mu.Lock()
		f.addLabelTo(id, label)
		f.mu.Unlock()
	}
	return err
}

// addLabelTo records `label` on the issue with the given id, in
// the per-issue map and in the list response alike — the tracker
// holds one issue, not two. Caller holds the mutex.
func (f *fakeGitProvider) addLabelTo(id int, label string) {
	withLabel := func(iss *Issue) *Issue {
		cp := *iss
		if !slices.Contains(cp.Labels, label) {
			cp.Labels = append(append([]string{}, iss.Labels...), label)
		}
		return &cp
	}
	if iss, ok := f.issueByID[id]; ok {
		f.issueByID[id] = withLabel(iss)
	}
	for i, iss := range f.listIssues {
		if iss != nil && iss.ID == id {
			f.listIssues[i] = withLabel(iss)
		}
	}
}

// RemoveIssueLabel records the call and drops the label from the
// stored issue, so a test can assert what the issue carries after a
// state transition.
func (f *fakeGitProvider) RemoveIssueLabel(_ context.Context, owner, repo string, id int, label string) error {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "RemoveIssueLabel", Owner: owner, Repo: repo, ID: id, Label: label,
	})
	err := f.removeIssueLabelErr
	if err == nil {
		f.removeLabelFrom(id, label)
	}
	f.mu.Unlock()
	return err
}

// removeLabelFrom drops `label` from the issue with the given id, in
// the per-issue map and in the list response alike. Caller holds the
// mutex.
func (f *fakeGitProvider) removeLabelFrom(id int, label string) {
	withoutLabel := func(iss *Issue) *Issue {
		cp := *iss
		kept := make([]string, 0, len(iss.Labels))
		for _, l := range iss.Labels {
			if !strings.EqualFold(l, label) {
				kept = append(kept, l)
			}
		}
		cp.Labels = kept
		return &cp
	}
	if iss, ok := f.issueByID[id]; ok {
		f.issueByID[id] = withoutLabel(iss)
	}
	for i, iss := range f.listIssues {
		if iss != nil && iss.ID == id {
			f.listIssues[i] = withoutLabel(iss)
		}
	}
}

// AddPRLabel records the call and returns addPRLabelErr (nil by
// default). The pull request number rides in ID, the label name in
// Label — the same fields the issue-side label calls use.
func (f *fakeGitProvider) AddPRLabel(_ context.Context, owner, repo string, number int, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "AddPRLabel", Owner: owner, Repo: repo, ID: number, Label: label,
	})
	return f.addPRLabelErr
}

// CreateLabel records the call and returns createLabelErr (nil
// by default). Per-name overrides via SetCreateLabelErrFor win
// over the generic createLabelErr — tests that simulate a
// mid-loop failure use the per-name API to pin the failing
// label; tests that simulate a blanket bootstrap failure use
// SetCreateLabelErr.
//
// Mirrors the AddIssueLabel / RemoveIssueLabel pattern so tests
// can assert chronological ordering (e.g. all 6 CreateLabels
// BEFORE AddIssueLabel) via CallsByMethod.
func (f *fakeGitProvider) CreateLabel(_ context.Context, owner, repo, name, color, description string) error {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method:      "CreateLabel",
		Owner:       owner,
		Repo:        repo,
		Label:       name,
		Color:       color,
		Description: description,
	})
	err := f.createLabelErr
	if specific, ok := f.createLabelErrFor[name]; ok {
		err = specific
	}
	f.mu.Unlock()
	return err
}

func (f *fakeGitProvider) ListLabels(_ context.Context, owner, repo string) ([]string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "ListLabels", Owner: owner, Repo: repo,
	})
	labels, err := f.listLabels, f.listLabelsErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]string, len(labels))
	copy(out, labels)
	return out, nil
}

func (f *fakeGitProvider) CreatePR(_ context.Context, owner, repo, base, head, title, body string) (string, error) {
	f.mu.Lock()
	url := f.createPRResp
	err := f.createPRErr
	f.calls = append(f.calls, fakeProviderCall{
		Method:  "CreatePR",
		Owner:   owner,
		Repo:    repo,
		Base:    base,
		Head:    head,
		PRTitle: title,
		PRBody:  body,
		PRURL:   url,
	})
	f.mu.Unlock()
	return url, err
}

// FindOpenPRForBranch is the fake implementation of
// GitProvider.FindOpenPRForBranch. Like the real providers, it
// returns (nil, nil) when no PR is set — that means "no PR
// yet", which is gate 2's pass condition.
//
// Unlike GetPR, FindOpenPRForBranch errors propagate verbatim:
// dispatchPR surfaces them with a `❌ check existing PR: <err>`
// prefix, so the test must wrap any non-nil error in a way that
// errors.Is can resolve (or that stringifies to a useful
// diagnostic). See SetFindOpenPRErr.
func (f *fakeGitProvider) FindOpenPRForBranch(_ context.Context, owner, repo, head string) (*PR, error) {
	f.mu.Lock()
	pr := f.findOpenPRResp
	err := f.findOpenPRErr
	fn := f.findOpenPRFn
	f.calls = append(f.calls, fakeProviderCall{
		Method: "FindOpenPRForBranch",
		Owner:  owner,
		Repo:   repo,
		Head:   head,
	})
	f.mu.Unlock()
	if fn != nil {
		return fn(head)
	}
	if err != nil {
		return nil, err
	}
	if pr == nil {
		return nil, nil
	}
	cp := *pr
	return &cp, nil
}

func (f *fakeGitProvider) GetPR(_ context.Context, owner, repo, head string) (*PR, error) {
	f.mu.Lock()
	// Record first, then read response. Recording inside the
	// lock guarantees call order matches invocation order
	// even when a test later reads Calls() under its own lock.
	f.calls = append(f.calls, fakeProviderCall{
		Method: "GetPR", Owner: owner, Repo: repo, Head: head,
	})
	if err, ok := f.prErr[head]; ok {
		f.mu.Unlock()
		return nil, err
	}
	pr, ok := f.prByHead[head]
	f.mu.Unlock()
	if !ok {
		// "no PR for this head" — same fail-soft contract as
		// the real providers. Caller (footer render path) treats
		// (nil, nil) as "omit Line 4".
		return nil, nil
	}
	cp := *pr
	return &cp, nil
}

// FindPRForBranch is the fake implementation of
// GitProvider.FindPRForBranch — the lookup that sees the PRs of
// every state. It answers from the per-branch response, or through
// the per-call function when one is set.
func (f *fakeGitProvider) FindPRForBranch(_ context.Context, owner, repo, head string) (*PR, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "FindPRForBranch", Owner: owner, Repo: repo, Head: head,
	})
	pr, err, fn := f.prByBranch[head], f.findPRByBranchErr[head], f.findPRByBranchFn
	f.mu.Unlock()
	if fn != nil {
		return fn(head)
	}
	if err != nil {
		return nil, err
	}
	if pr == nil {
		return nil, nil
	}
	cp := *pr
	return &cp, nil
}

// ListPRLabels is the fake implementation of
// GitProvider.ListPRLabels. It reports the label set the test
// seeded for that PR number.
func (f *fakeGitProvider) ListPRLabels(_ context.Context, owner, repo string, number int) ([]string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "ListPRLabels", Owner: owner, Repo: repo, ID: number,
	})
	labels := f.prLabels[number]
	f.mu.Unlock()
	out := make([]string, len(labels))
	copy(out, labels)
	return out, nil
}

// RemovePRLabel is the fake implementation of
// GitProvider.RemovePRLabel. It records the call and drops the label
// from the PR's label set, so a test can assert what the PR carries
// after the close.
func (f *fakeGitProvider) RemovePRLabel(_ context.Context, owner, repo string, number int, label string) error {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "RemovePRLabel", Owner: owner, Repo: repo, ID: number, Label: label,
	})
	err := f.removePRLabelErr
	if err == nil {
		kept := make([]string, 0, len(f.prLabels[number]))
		for _, l := range f.prLabels[number] {
			if !strings.EqualFold(l, label) {
				kept = append(kept, l)
			}
		}
		f.prLabels[number] = kept
	}
	f.mu.Unlock()
	return err
}

// GetPRMergeState is the fake implementation of
// GitProvider.GetPRMergeState. It answers from the per-number
// response, or through the per-call function when one is set.
func (f *fakeGitProvider) GetPRMergeState(_ context.Context, owner, repo string, number int) (*PRMergeState, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeProviderCall{
		Method: "GetPRMergeState", Owner: owner, Repo: repo, ID: number,
	})
	state, err, fn := f.mergeStateByNumber[number], f.mergeStateErr[number], f.mergeStateFn
	f.mu.Unlock()
	if fn != nil {
		return fn(number)
	}
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, fmt.Errorf("%w: fake has no merge state for PR %d", ErrPRNotFound, number)
	}
	cp := *state
	return &cp, nil
}

// --- dependency-injection shim ---

// fakeDetect is the deps.Detect replacement that always returns
// the given provider. Tests install this via:
//
//	deps.Detect = func(_ context.Context, _ string, _ HTTPProber, _ string) (GitProvider, error) {
//	    return prov, nil
//	}
//
// The remoteURL / prober / worktree arguments are ignored — the
// fake has no notion of "URL hint" or "API probe" semantics. We
// rely on the test seeding the issue map directly via SetIssue /
// SetGetIssueErr.
//
// Kept as a constructor rather than a free function so tests
// don't accidentally share a provider across cases — each test
// gets its own.
func fakeDetect(prov GitProvider) func(context.Context, string, HTTPProber, string) (GitProvider, error) {
	return func(_ context.Context, _ string, _ HTTPProber, _ string) (GitProvider, error) {
		return prov, nil
	}
}

// Compile-time assertion: fakeGitProvider must implement
// GitProvider. If a future interface change breaks this, the
// test binary won't compile — exactly what we want.
var _ GitProvider = (*fakeGitProvider)(nil)
