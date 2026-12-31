package gtw

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cnlangzi/nightme/internal/messages"
)

// listIssuesPerPage is the page size both platforms' issue list
// endpoints are asked for. The automatic pick sees no further than
// this many open issues.
const listIssuesPerPage = 100

// listLabelsPerPage is the page size both platforms' label list
// endpoints are asked for. A repository with more labels than that
// is reported partially — see ListLabels.
const listLabelsPerPage = 100

// gitlabLinkBlocks is GitLab's type for "the source blocks the
// target". It is the type a relation is written with: the issue the
// request names blocks the target. A linked issue listed with it is
// one the listed-for issue blocks.
const gitlabLinkBlocks = "blocks"

// gitlabLinkIsBlockedBy is GitLab's type for "the source is blocked
// by the target". A linked issue listed with it blocks the issue the
// links were listed for — those are that issue's blockers.
const gitlabLinkIsBlockedBy = "is_blocked_by"

// ProviderKind names a supported git hosting platform. v1 supports
// GitHub + GitLab via the user's local `gh` / `glab` CLI; other hosts
// (Gitea, Bitbucket, self-hosted non-GitHub-Enterprise) return
// ErrUnsupportedProvider. The supported hosts are the ProviderKind
// constants below.
type ProviderKind string

const (
	ProviderGitHub ProviderKind = "github"
	ProviderGitLab ProviderKind = "gitlab"
)

// Issue is the minimal issue shape we need to render a /gtw fix
// confirmation card. Title is the only required field; the
// remaining fields are best-effort (zero when the platform omits
// them).
type Issue struct {
	ID     int
	Title  string
	Body   string
	State  string // "open" / "closed"
	Labels []string
	URL    string

	// CreatedAt is when the platform created the issue. The
	// automatic pick orders the queue by it (oldest first), so
	// ListIssues fills it in; a single-issue fetch leaves it zero.
	CreatedAt time.Time

	// Attachments are downloadable artifacts attached to the
	// issue. Each provider populates this from its private
	// attachmentsFromBody method inside GetIssue — per-provider
	// strategy lives on the provider type, not as a free
	// function next to it:
	//   - GitHub: image (`![](url)`) and plain link (`[](url)`)
	//     URLs parsed from the body. GitHub has no first-class
	//     "attachments" API; user uploads inline in the body.
	//   - GitLab: same body parser v1. Future migration to
	//     native `glab api … attachment_links` is a TODO in
	//     (*GitLabProvider).attachmentsFromBody.
	//
	// /gtw fix downloads each attachment into the worktree
	// before dispatching the issue to the agent — the agent
	// then sees them as ContentFile blocks alongside the text
	// dispatch. Empty slice / nil means "no attachment URLs
	// found in the body".
	Attachments []IssueAttachment
}

// IssueAttachment is one downloadable artifact attached to an
// issue. URL is required (it's where we GET from). Filename
// is best-effort: when the provider can extract a sensible
// filename from the URL or content-disposition header, it
// sets it; when not, downloadAttachments picks a numbered
// fallback. MIMEType is advisory — empty when the provider
// can't determine it.
type IssueAttachment struct {
	URL      string
	Filename string
	MIMEType string
}

// githubIssueJSON is the wire shape of a GitHub issue as `gh api`
// returns it. The same shape comes back from the issue list and
// from the dependencies endpoints, so one decoder serves both.
type githubIssueJSON struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	URL       string `json:"url"`
	CreatedAt string `json:"created_at"`

	// PullRequest is present only on pull-request entries — the
	// issues endpoint returns both kinds.
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request"`
}

// toIssue converts the wire shape into the domain type.
func (r githubIssueJSON) toIssue() *Issue {
	labels := make([]string, 0, len(r.Labels))
	for _, l := range r.Labels {
		labels = append(labels, l.Name)
	}
	return &Issue{
		ID:        r.Number,
		Title:     r.Title,
		Body:      r.Body,
		State:     strings.ToLower(r.State),
		Labels:    labels,
		URL:       r.URL,
		CreatedAt: parsePlatformTime(r.CreatedAt),
	}
}

// gitlabIssueJSON is the wire shape of a GitLab issue as `glab api`
// returns it. GitLab calls the body "description" and the
// identifier "iid"; the domain type keeps the GitHub spelling.
type gitlabIssueJSON struct {
	IID       int      `json:"iid"`
	Title     string   `json:"title"`
	Body      string   `json:"description"`
	State     string   `json:"state"`
	Labels    []string `json:"labels"`
	WebURL    string   `json:"web_url"`
	CreatedAt string   `json:"created_at"`

	// LinkType is only present in the issue-links response, where
	// every entry says how it relates to the issue the links were
	// listed for. It stays empty in the plain issue list.
	LinkType string `json:"link_type"`
}

// toIssue converts the wire shape into the domain type.
func (r gitlabIssueJSON) toIssue() *Issue {
	return &Issue{
		ID:        r.IID,
		Title:     r.Title,
		Body:      r.Body,
		State:     strings.ToLower(r.State),
		Labels:    r.Labels,
		URL:       r.WebURL,
		CreatedAt: parsePlatformTime(r.CreatedAt),
	}
}

// parsePlatformTime parses an RFC3339 timestamp from a platform
// response. An unparsable value yields the zero time instead of an
// error: the timestamp only orders the queue, so a missing one
// degrades to "unknown age" rather than failing the whole listing.
func parsePlatformTime(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

// hasHTTPStatus reports whether a CLI's stderr carries the given
// HTTP status code as a status — never as a number that merely
// appears in the text.
//
// gh prints "gh: Not Found (HTTP 404)"; glab echoes GitLab's
// error body ("{\"message\":\"404 Project Not Found\"}") or logs
// "GET <url>: 404 Not Found". A bare digit search would fire on
// any number in the message — the issue id in the request URL,
// for one — and turn a real 500 into "not found".
func hasHTTPStatus(stderr string, code int) bool {
	s := strconv.Itoa(code)
	for _, pat := range []string{
		"(HTTP " + s + ")", // gh
		`"message":"` + s,  // glab: GitLab's error body
		`"error":"` + s,    // glab: GitLab's error body (older shape)
	} {
		if strings.Contains(stderr, pat) {
			return true
		}
	}
	// glab's status line: "400 Bad Request", "404 Not Found". The
	// reason phrase starts with a capital, which keeps a number in
	// the message ("42 issues") from reading as a status.
	for i := 0; i+len(s)+1 < len(stderr); i++ {
		if !strings.HasPrefix(stderr[i:], s+" ") {
			continue
		}
		if c := stderr[i+len(s)+1]; c >= 'A' && c <= 'Z' {
			return true
		}
	}
	// glab's request log line: "GET <url>: 404 Not Found". The
	// digits must end there — ": 4042" is a port, not a status.
	for i := 0; i+len(s) <= len(stderr); i++ {
		if !strings.HasPrefix(stderr[i:], ": "+s) {
			continue
		}
		if i+len(s) < len(stderr) && stderr[i+len(s)] >= '0' && stderr[i+len(s)] <= '9' {
			continue
		}
		return true
	}
	return false
}

// PR (alias for messages.PR) is the abstract cross-platform
// handle for a single Pull Request / Merge Request. See
// internal/messages/footer.go for full field semantics.
//
// The canonical definition lives in internal/messages so the
// wire types package does not need to import the gtw package
// (avoids a gtw → messages → chatsession → gtw cycle). Existing
// gtw callers keep working via this alias.
type PR = messages.PR

// PRMergeVerdict is the platform-neutral judgement of a pull
// request's merge state. The platforms name the same facts
// differently — GitHub says "CONFLICTING" / "DIRTY" / "BEHIND",
// GitLab says "conflicts" / "need_rebase" — so the provider
// normalises them into these five words and the command layer
// never learns a platform field name.
type PRMergeVerdict string

const (
	// PRMergeMergeable: the platform says the PR can be merged.
	PRMergeMergeable PRMergeVerdict = "mergeable"
	// PRMergeConflicting: the PR conflicts with its base.
	PRMergeConflicting PRMergeVerdict = "conflicting"
	// PRMergeBehind: the PR's head is behind its base.
	PRMergeBehind PRMergeVerdict = "behind"
	// PRMergeUnknown: the platform has not computed the state yet.
	PRMergeUnknown PRMergeVerdict = "unknown"
	// PRMergeBlocked: the platform refuses the merge for a reason
	// of its own (draft, unapproved, checks that must pass).
	PRMergeBlocked PRMergeVerdict = "blocked"
)

// PRMergeState is a pull request's merge state, in the vocabulary
// both platforms agree on.
type PRMergeState struct {
	// Number is the pull request's number in its repository.
	Number int
	// URL is the pull request's page on the platform.
	URL string
	// Head is the branch the pull request proposes to merge.
	Head string
	// Base is the branch the pull request merges into.
	Base string
	// State is the pull request's own state: open / closed / merged.
	State string
	// Verdict is the platform-neutral merge judgement.
	Verdict PRMergeVerdict
	// Raw is the platform's own word for the merge state
	// (GitHub's "DIRTY", GitLab's "need_rebase"). It rides on the
	// card only — the Data keys carry the normalised verdict.
	Raw string
}

// normalizePRState maps a platform's pull request state word to the
// cross-platform vocabulary: open / closed / merged. GitLab says
// "opened" where GitHub says "open", and "locked" while a merge
// train merges the request — a locked request is still live, so it
// counts as open.
func normalizePRState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "open", "opened", "locked":
		return "open"
	case "merged":
		return "merged"
	case "closed":
		return "closed"
	}
	return strings.ToLower(strings.TrimSpace(state))
}

// prStateOrOpen normalises a platform's pull request state and
// falls back to "open" when the platform named none — the same
// default the pull request lookups use.
func prStateOrOpen(state string) string {
	if normalized := normalizePRState(state); normalized != "" {
		return normalized
	}
	return "open"
}

// GitProvider is the abstract /gtw interface to a git hosting
// platform's issue tracker. Production has two implementations
// (GitHubProvider / GitLabProvider wrapping the user's local `gh`
// / `glab` CLI); tests inject fakes. Future hosts (Gitea,
// Bitbucket) plug in by satisfying this interface — no caller
// change needed.
//
// The GitProvider interface is the seam the /gtw commands use; the
// concrete implementations live in this package.
type GitProvider interface {
	// Kind returns ProviderGitHub or ProviderGitLab.
	Kind() ProviderKind

	// Host returns the server host this provider is bound to
	// (e.g. "github.com" / "gitlab.acme.internal"). Set by
	// Detect from the parsed remote URL.
	Host() string

	// Version returns the server-reported version string
	// (e.g. "16.5.0" for GitLab), or "" if the probe failed or
	// the provider has no version endpoint (e.g. github.com
	// and most GitHub Enterprise installations). Cached on
	// the provider instance after Detect probes once.
	Version() string

	// GetIssue fetches the issue with the given id. Returns
	// ErrIssueNotFound when the platform responds 404.
	GetIssue(ctx context.Context, owner, repo string, id int) (*Issue, error)

	// UpdateIssue changes only the title and body of the existing issue.
	UpdateIssue(ctx context.Context, owner, repo string, id int, title, body string) error

	// CloseIssue closes the existing issue.
	CloseIssue(ctx context.Context, owner, repo string, id int) error

	// ListIssues returns the repository's open issues, oldest
	// first.
	//
	// The window is the oldest open issues the platform returns
	// in one page (100 on both platforms). Issues outside it are
	// not considered.
	ListIssues(ctx context.Context, owner, repo string) ([]*Issue, error)

	// ListBlockedBy returns the issues that block the given issue
	// — its prerequisites, in the platform's own relation graph.
	//
	// A platform that does not expose relations returns
	// ErrRelationsUnsupported, so the caller can say "this
	// platform does not tell us" instead of pretending there are
	// no dependencies.
	ListBlockedBy(ctx context.Context, owner, repo string, id int) ([]*Issue, error)

	// AddBlockedBy makes the issue `id` blocked by `blocker` —
	// the platform's own dependency graph: the dependent's work
	// cannot land before the blocker has.
	//
	// A platform that does not expose relations returns
	// ErrRelationsUnsupported, so the caller can say "this
	// platform does not tell us" instead of pretending there are
	// no dependencies.
	AddBlockedBy(ctx context.Context, owner, repo string, id, blocker int) error

	// CreateIssue opens a new issue and returns it with ID and URL
	// populated. The body is handed to the CLI through a temp
	// file rather than argv: a full requirement document can
	// exceed the Windows command-line limit (32 767 chars).
	CreateIssue(ctx context.Context, owner, repo, title, body string) (*Issue, error)

	// AddIssueLabel attaches `label` to the issue. Requires the label
	// to already exist in the repository's label catalog — callers
	// uncertain about catalog state must run the catalog check
	// (ensureRepoLabels) first.
	// Idempotent: re-adding an already-attached label is a no-op.
	AddIssueLabel(ctx context.Context, owner, repo string, id int, label string) error

	// AddPRLabel attaches `label` to the pull request (GitHub) or
	// merge request (GitLab) carrying the given number.
	//
	// The pull request is the review unit, so a state label that
	// says "this work can be reviewed" belongs on it as well as on
	// the linked issue. The label catalog is shared between issues
	// and pull requests, so the pull request takes the same label
	// name the issue side uses.
	//
	// Idempotent: re-adding an already-attached label is a no-op.
	AddPRLabel(ctx context.Context, owner, repo string, number int, label string) error

	// CreateLabel creates `label` in the repository's label catalog
	// with the given color (6-char hex, no leading '#') and
	// description. Idempotent: when the label already exists, the
	// call is a no-op — color and description are NOT propagated,
	// so humans who hand-tuned a label don't get silently
	// overwritten on every /gtw fix.
	// Color is 6-char hex WITH a leading '#' (e.g. "#fbca04").
	// Passed through verbatim to the underlying CLI.
	//
	// On failure (network / token scope / API rate-limit), the
	// raw provider stderr is preserved so callers can surface the
	// cause verbatim. The label set is small (see AllLabels in
	// types.go); call sites loop over AllLabels and treat the
	// first error as fatal.
	//
	// See docs/feat/F-59-gtw-label-bootstrap.md for the bootstrap
	// rationale: without CreateLabel, `gh issue edit --add-label`
	// on a freshly-cloned repo errors out with "'nightme/wip'
	// not found" and the /gtw fix flow has no way to recover.
	CreateLabel(ctx context.Context, owner, repo, name, color, description string) error

	// ListLabels returns the names of the labels the repository's
	// label catalog holds.
	//
	// A label that is not in the catalog cannot be attached to an
	// issue, so a caller that attaches labels reads the catalog
	// first and creates what is missing (see ensureRepoLabels).
	// Names are reported as the platform reports them; the
	// comparison against a wanted label is exact.
	//
	// The catalog of a repository with more labels than one page
	// holds is reported partially. That is harmless for the
	// caller: CreateLabel is idempotent, so a label reported as
	// missing but actually present is created as a no-op.
	ListLabels(ctx context.Context, owner, repo string) ([]string, error)

	// RemoveIssueLabel removes `label` from the issue. Idempotent:
	// removing an already-absent label is a no-op.
	//
	// The three places gtw removes a label: the state transition of
	// `/gtw pr --ready`, which moves the linked issue from the claim
	// to "waiting for review", the finalization of `/gtw close`,
	// which takes the state labels off the finished issue, and
	// `/gtw assign --remove`, which takes the queue marker off an
	// issue the user dequeued. The automatic flows never remove the
	// queue marker.
	RemoveIssueLabel(ctx context.Context, owner, repo string, id int, label string) error

	// CreatePR opens a pull request (GitHub) or merge request
	// (GitLab). We keep the method name uniform across
	// providers because the user-facing /gtw pr UX is identical
	// on both platforms — same command, same card, different
	// backing CLI. This mirrors the "issue / MR is the same
	// concept" convention /gtw fix already uses.
	//
	// Returns the PR/MR URL on success. Errors should preserve
	// the underlying CLI's stderr so /gtw pr can echo it to the
	// IM (the underlying gh/glab messages are often the most
	// actionable error for the user, e.g. "head ref doesn't
	// exist" or "401 Unauthorized").
	CreatePR(ctx context.Context, owner, repo, base, head, title, body string) (string, error)

	// FindOpenPRForBranch returns the single open pull request
	// (GitHub) or merge request (GitLab) whose head branch
	// matches `head`, or (nil, nil) when no open PR exists.
	//
	// Distinct from GetPR: FindOpenPRForBranch is used by
	// /gtw pr's precheck (the "already open?" gate), where
	// every error must be surfaced to the user verbatim. GetPR
	// is used by the footer render path, where "no PR" and
	// "API failed" collapse into the same fail-soft response.
	// Errors returned here follow the known-error / unknown-
	// pass-through contract — see wrapListPRError.
	FindOpenPRForBranch(ctx context.Context, owner, repo, head string) (*PR, error)

	// GetPR returns the open pull request (GitHub) or merge
	// request (GitLab) whose head branch matches `head`, or
	// (nil, nil) when no open PR currently exists for that
	// branch.
	//
	// "Open" is a v1 simplification: merged / closed / draft
	// are not surfaced here. The PR type keeps a State field
	// so a future variant can flip the platform filter without
	// touching the interface shape.
	//
	// Nil-vs-error semantics mirror GetIssue on the surface but
	// differ in spirit: GetIssue returning ErrIssueNotFound is
	// unusual (the user asked for a specific id, and 404 means
	// the id is wrong), whereas GetPR returning nil is the
	// common case — most chat sessions don't have a PR open
	// yet, and forcing the footer caller to discriminate
	// "network failed" from "no PR exists" every stamp would be
	// the wrong trade-off. The footer just omits the PR tail
	// segment in both cases; the only thing that surfaces PR
	// lookup failures is the warn-level log the runtime emits
	// when applicable.
	GetPR(ctx context.Context, owner, repo, head string) (*PR, error)

	// FindPRForBranch returns the pull request (GitHub) or merge
	// request (GitLab) whose head branch matches `head`, in ANY
	// state, or (nil, nil) when the branch never had one.
	//
	// Distinct from FindOpenPRForBranch / GetPR, which only see
	// the open ones: /gtw close finalizes the pull request after
	// the merge, and a merged pull request is not open anymore.
	//
	// When the branch carries more than one pull request, the
	// freshest one wins — the platforms list them newest-first.
	FindPRForBranch(ctx context.Context, owner, repo, head string) (*PR, error)

	// ListPRLabels returns the names of the labels attached to the
	// pull request (GitHub) or merge request (GitLab) with the
	// given number.
	//
	// The names are the platform's own, so a label the repository's
	// catalog does not list still comes back — the caller decides
	// what to do with it.
	ListPRLabels(ctx context.Context, owner, repo string, number int) ([]string, error)

	// RemovePRLabel removes `label` from the pull request (GitHub)
	// or merge request (GitLab) with the given number. Idempotent:
	// removing an already-absent label is a no-op.
	//
	// The PR counterpart of RemoveIssueLabel: /gtw close takes the
	// `nightme/*` state labels off the pull request the branch
	// opened.
	RemovePRLabel(ctx context.Context, owner, repo string, number int, label string) error

	// GetPRMergeState reads the merge state the platform computed
	// for the pull request (GitHub) / merge request (GitLab) with
	// the given number.
	//
	// The platform computes the state asynchronously: GitHub's
	// `mergeable` reads UNKNOWN until its background job is done,
	// GitLab's `detailed_merge_status` reads "checking" for the
	// same window. The caller sees that as PRMergeUnknown and
	// decides whether to wait.
	//
	// Returns ErrPRNotFound when the platform says no pull request
	// carries that number.
	GetPRMergeState(ctx context.Context, owner, repo string, number int) (*PRMergeState, error)
}

// ErrIssueNotFound is returned by GetIssue when the platform
// responds with 404 (or the glab/gh equivalent). Surfaces to the
// user as "issue #N not found in <repo>".
var ErrIssueNotFound = errors.New("gtw: issue not found")

// ErrPRNotFound is returned by GetPRMergeState when the platform
// says no pull request carries the requested number. Distinct from
// ErrIssueNotFound: the number names a pull request, not an issue.
var ErrPRNotFound = errors.New("gtw: no such pull request")

// ErrRelationsUnsupported is returned by ListBlockedBy and
// AddBlockedBy when the platform does not expose an issue relation
// graph — GitHub without the dependencies feature, GitLab Free /
// CE without blocking relations.
//
// It is deliberately not "no blockers" and not "the write failed":
// silently treating a platform that cannot answer as one with an
// empty graph would let the automatic pick start work whose
// prerequisite has not landed. The pick downgrades it to "order by
// age alone" and says so; a relation write turns it into a warning
// that names the relation it could not create.
var ErrRelationsUnsupported = errors.New("gtw: issue relations are not supported by this platform")

// ErrUnsupportedProvider is returned by Detect when the host
// answered but is neither GitHub nor GitLab: the URL hint
// (github.com / gitlab.com substring) missed, and at least one of
// the API endpoint probes (/api/v4/version for GitLab, /api/v3/meta
// for GitHub Enterprise) returned a body that no fingerprint
// matched. A host that never answered at all is
// ErrProviderUnreachable instead.
var ErrUnsupportedProvider = errors.New("gtw: unsupported git provider")

// ErrInvalidRemoteURL is returned by parseRemoteURL when the input
// is empty, has an unrecognised scheme, or otherwise cannot be
// lexed into a host segment. Kept separate from ErrUnsupportedProvider
// so the user-facing message can distinguish "URL is malformed"
// (user error) from "host not on github/gitlab" (no provider
// implementation yet — D3 split).
var ErrInvalidRemoteURL = errors.New("gtw: invalid remote URL")

// ErrProviderUnreachable is returned by Detect when BOTH Stage B
// probes failed at the transport layer, so the daemon's machine
// could not talk to the git host at all. The distinction from
// ErrUnsupportedProvider is the whole point of the sentinel:
// a user who cannot reach their GitLab needs a network
// diagnosis, not "this platform isn't supported" — the two used
// to share one message and sent users hunting for a platform
// adapter that was never missing.
//
// The wrapped error carries the transport cause (dial timeout,
// connection refused, proxy CONNECT refusal, …) so the reply can
// name the actual failure. Reachability of the daemon's own
// network is out of scope here — we only report what happened.
var ErrProviderUnreachable = errors.New("gtw: git host unreachable")

// ErrPRExists is returned by CreatePR when the platform says a
// pull/merge request already exists for the same head→base.
// GitHub prints "a pull request already exists for this branch"
// in its stderr; GitLab's glab prints "already exists" or "MR
// already exists". The caller (dispatchPR) maps this to a
// friendly "PR already exists" message with the existing URL
// when available.
var ErrPRExists = errors.New("gtw: PR already exists")

// ErrCLINotInstalled is returned by GitHub/GitLab providers when
// the underlying `gh` / `glab` binary is missing on PATH. Wrapping
// `ErrCLINotInstalled` lets dispatchPR surface a single friendly
// "install via brew install gh" hint that covers both platforms
// instead of leaking the raw exec.LookPath error.
//
// Detection lives in isExecutableNotFound (below) — the wrapper
// preserves the provider name so the hint can be platform-specific.
var ErrCLINotInstalled = errors.New("gtw: provider CLI not installed")

// ErrCLICannotStart is returned when the provider CLI is installed
// but the process cannot be started: the directory it was bound to
// is gone, or its interpreter is missing.
//
// Distinct from ErrCLINotInstalled on purpose. The binary IS on the
// machine, so the "brew install gh" hint sends the user after the
// wrong thing — and the spawn failure it hides reads as a missing
// file, because it is an ENOENT about a path that exists: the
// working directory the CLI was bound to.
var ErrCLICannotStart = errors.New("gtw: provider CLI cannot start")

// ErrStaleUpstream is returned by GitHub/GitLab providers when
// the platform rejects CreatePR because the head branch is
// missing on the origin (or the cached SHA is stale). It is the
// race-window safety net for /gtw pr's precheck: the dispatch
// already verified `git ls-remote --heads origin <branch>`
// succeeded, but the branch may have been deleted (or the cached
// SHA replaced) between probe and CreatePR.
//
// Detection lives in each provider's classifyCreatePRError
// method (see GitHubProvider / GitLabProvider below). Unknown
// stderr is propagated verbatim, NOT translated into
// ErrStaleUpstream.
var ErrStaleUpstream = errors.New("gtw: head branch missing on origin")

// ErrNoCommitsBetween is returned by GitHub when CreatePR
// fails after the head ref was found to exist on origin, because
// the platform refuses when base and head resolve to the same
// commit, so there is no diff to PR. This is DIFFERENT from
// ErrStaleUpstream: the branch is fine, the user just has
// nothing to PR.
//
// GitHub's GraphQL validator surfaces it as "No commits
// between <base> and <head>". Previously this was lumped into
// ghStaleUpstreamSubstrings and surfaced to the user as
// "origin/<head> no longer exists — /gtw push first to
// republish", which is misleading (push did nothing wrong; the
// branch is just empty relative to base). The fix routes it
// through this dedicated sentinel so the user gets the right
// next-step hint.
//
// GitLab coverage: glab generally accepts empty diffs and
// surfaces the problem pre-merge, so the GitLab provider does
// not classify this case today. If GitLab ever surfaces an
// analogous error, add the substring to the GitLab provider's
// classifyCreatePRError — not here.
var ErrNoCommitsBetween = errors.New("gtw: no commits between base and head")

// isExecutableNotFound reports whether err originates from
// os/exec failing to find the binary on PATH (the common case
// when `gh` / `glab` isn't installed). That is exec.ErrNotFound —
// the sentinel os/exec.LookPath returns.
//
// A spawn failure is NOT this: it surfaces as a *fs.PathError,
// which names a path that exists (the working directory the CLI
// was bound to, or the binary's interpreter). Reporting it as
// "not installed" sends the user to install a binary they
// already have — see isCLIStartFailure.
//
// We deliberately do NOT match generic "command not found"
// substrings inside stderr — the stderr-based detection is
// unreliable across shells / i18n. The exec.Error unwrap is the
// only stable signal.
func isExecutableNotFound(err error) bool {
	if err == nil {
		return false
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) && errors.Is(execErr.Err, exec.ErrNotFound) {
		return true
	}
	return false
}

// isCLIStartFailure reports whether err is a spawn failure: the
// process never started. The working directory the CLI was bound
// to is gone, the binary's interpreter is missing, the platform
// refused to create the process.
//
// The errno behind it differs per platform and per Go version
// (ENOENT on Unix, ERROR_PATH_NOT_FOUND on Windows), so the
// signal is the *fs.PathError itself. A binary that is not on
// PATH never reaches the spawn — os/exec reports that as
// exec.ErrNotFound instead — so the two cases do not overlap.
func isCLIStartFailure(err error) bool {
	if err == nil {
		return false
	}
	var pathErr *fs.PathError
	return errors.As(err, &pathErr)
}

// wrapCLINotInstalled translates a missing provider binary into
// ErrCLINotInstalled with the install hint.
//
// It returns nil when the error is not about a missing binary, so
// the caller falls through to its own wrapping. Every provider call
// goes through it: one missing binary must read the same way
// everywhere, whether the command asked for a pull request list, a
// pull request view, or a new pull request.
func wrapCLINotInstalled(err error, providerName string) error {
	if !isExecutableNotFound(err) {
		return nil
	}
	return fmt.Errorf("%w: %s — install via `brew install %s` or visit https://%s (%w)",
		ErrCLINotInstalled, providerName, providerName,
		providerCLIInstallURL(providerName), err)
}

// wrapCreatePRError is the SHARED, provider-agnostic fallback
// for CreatePR error mapping. Provider-specific detection
// (gh's "No commits between" / GraphQL validator messages,
// glab's "Source branch does not exist" / 404, etc.) lives in
// the provider's own classifyCreatePRError method and runs
// BEFORE this helper — by the time an error reaches here it
// is either "no provider-specific pattern matched" or it has
// already been wrapped with a typed sentinel.
//
// What stays at this layer:
//
//   - ErrCLINotInstalled: about the binary being missing from
//     PATH (provider-agnostic — *exec.Error / fs.PathError).
//     The providerName argument drives the install hint.
//   - ErrPRExists via generic "already exists" substring: a
//     reasonable cross-platform fallback. If a platform's
//     wording changes, the provider's classifyCreatePRError
//     should match the new wording and return ErrPRExists
//     directly with the original stderr preserved.
//   - Generic wrap with stderr preserved verbatim.
//
// What moved out (lives in the provider now): the gh/glab
// substring tables that used to live here. The shared helper
// no longer knows what gh or glab's stderr looks like.
func wrapCreatePRError(err error, stderr, providerName string) error {
	if err == nil {
		return nil
	}
	if wrapped := wrapCLINotInstalled(err, providerName); wrapped != nil {
		return wrapped
	}
	trimmed := strings.TrimSpace(stderr)
	// Generic cross-platform "already exists" fallback. Both gh
	// ("a pull request for branch ... into ... already exists")
	// and glab ("Another open merge request already exists")
	// surface this phrase; if a future platform does not, the
	// provider's classifyCreatePRError should handle it.
	if strings.Contains(trimmed, "already exists") {
		return fmt.Errorf("%w: %s", ErrPRExists, trimmed)
	}
	if trimmed != "" {
		return fmt.Errorf("%s pr/mr create: %v: %s", providerName, err, trimmed)
	}
	return fmt.Errorf("%s pr/mr create: %w", providerName, err)
}

// wrapListPRError is the FindOpenPRForBranch / GetPR shared
// error-mapping helper. Only ErrCLINotInstalled is translated;
// stale-upstream / already-exists don't apply to a list call.
// Unknown stderr is wrapped verbatim.
func wrapListPRError(err error, stderr, providerName string) error {
	if err == nil {
		return nil
	}
	if wrapped := wrapCLINotInstalled(err, providerName); wrapped != nil {
		return wrapped
	}
	trimmed := strings.TrimSpace(stderr)
	if trimmed != "" {
		return fmt.Errorf("%s pr/mr list: %v: %s", providerName, err, trimmed)
	}
	return fmt.Errorf("%s pr/mr list: %w", providerName, err)
}

// wrapPRMergeStateError is the GetPRMergeState error-mapping
// helper. A missing binary becomes ErrCLINotInstalled with the
// install hint; every other failure keeps the CLI's stderr.
func wrapPRMergeStateError(err error, stderr, providerName string) error {
	if err == nil {
		return nil
	}
	if wrapped := wrapCLINotInstalled(err, providerName); wrapped != nil {
		return wrapped
	}
	trimmed := strings.TrimSpace(stderr)
	if trimmed != "" {
		return fmt.Errorf("%s pr/mr view: %v: %s", providerName, err, trimmed)
	}
	return fmt.Errorf("%s pr/mr view: %w", providerName, err)
}

// wrapCreateIssueError maps CreateIssue failures: a missing CLI
// becomes ErrCLINotInstalled with the install hint; everything
// else keeps the CLI's stderr verbatim.
func wrapCreateIssueError(err error, stderr, providerName string) error {
	if wrapped := wrapCLINotInstalled(err, providerName); wrapped != nil {
		return wrapped
	}
	if trimmed := strings.TrimSpace(stderr); trimmed != "" {
		return fmt.Errorf("%s issue create: %v: %s", providerName, err, trimmed)
	}
	return fmt.Errorf("%s issue create: %w", providerName, err)
}

// writeIssueBodyFile stores body in a temp file for the CLI to
// read. The caller removes the returned path.
func writeIssueBodyFile(body string) (string, error) {
	f, err := os.CreateTemp("", "nightme-issue-*.md")
	if err != nil {
		return "", fmt.Errorf("create issue body file: %w", err)
	}
	if _, err := f.WriteString(body); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", fmt.Errorf("write issue body file: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("write issue body file: %w", err)
	}
	return f.Name(), nil
}

// githubIssueFields is the JSON body of a GitHub issue update.
type githubIssueFields struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// gitlabIssueFields is the JSON body of a GitLab issue update. The
// body travels under the platform's own key.
type gitlabIssueFields struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

func updateIssueFields(ctx context.Context, runner CLIRunner, cli, host, method, path string, data []byte) error {
	// Keep the body off argv and pass literal strings, including an empty body.
	payload, err := writeIssueBodyFile(string(data))
	if err != nil {
		return err
	}
	defer os.Remove(payload)
	args := []string{"api", "--method", method, path, "--input", payload}
	if host != "" {
		args = append(args, "--hostname", host)
	}
	stdout, stderr, err := runner.Run(ctx, cli, args...)
	// gh does not follow a redirect when the body comes from --input,
	// and a transferred repository answers that PATCH with 307.
	if err != nil {
		if next := movedAPIURL(stdout, stderr, cli, host); next != "" && next != path {
			args[3] = next
			stdout, stderr, err = runner.Run(ctx, cli, args...)
		}
	}
	if err == nil {
		return nil
	}
	if wrapped := wrapCLINotInstalled(err, cli); wrapped != nil {
		return wrapped
	}
	if hasHTTPStatus(stderr, http.StatusNotFound) {
		return fmt.Errorf("%w: %s api update issue: %s", ErrIssueNotFound, cli, strings.TrimSpace(stderr))
	}
	return fmt.Errorf("%s api update issue: %w: %s", cli, err, strings.TrimSpace(stderr))
}

// movedAPIURL returns the same-host API URL a CLI refused to follow.
// gh prints the redirect body on stdout and "gh: HTTP 307" on stderr.
func movedAPIURL(stdout, stderr, cli, host string) string {
	if !cliMoved(stderr) {
		return ""
	}
	var body struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(stdout), &body); err != nil || body.URL == "" {
		return ""
	}
	if !sameAPIHost(body.URL, cli, host) {
		return ""
	}
	return body.URL
}

func cliMoved(stderr string) bool {
	for _, code := range []string{"301", "302", "307", "308"} {
		if strings.Contains(stderr, "HTTP "+code) {
			return true
		}
	}
	return false
}

func sameAPIHost(raw, cli, host string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return false
	}
	if host == "" {
		if cli == "glab" {
			host = "gitlab.com"
		} else {
			host = "github.com"
		}
	}
	got := strings.ToLower(u.Hostname())
	want := strings.ToLower(host)
	return got == want || got == "api."+want
}

// issueIDFromURL extracts the trailing issue number from an
// issue URL such as https://github.com/o/r/issues/42. Returns 0
// when the URL does not end in a number.
func issueIDFromURL(u string) int {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	i := strings.LastIndex(u, "/")
	if i < 0 {
		return 0
	}
	id, err := strconv.Atoi(u[i+1:])
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// providerCLIInstallURL returns the install page for the named
// provider CLI (gh / glab). Empty string is returned for
// unknown names — wrapCreatePRError / wrapListPRError fall back
// to the brew hint only.
func providerCLIInstallURL(name string) string {
	switch name {
	case "gh":
		return "cli.github.com"
	case "glab":
		return "gitlab.com/gitlab-org/cli"
	}
	return ""
}

// ParseRepoOwner splits a "<owner>/<repo>" string into its two
// components. The git CLI prints "origin\thttps://github.com/foo/bar"
// or "origin\tgit@github.com:foo/bar.git"; we standardise to
// "<owner>/<repo>" here.
func ParseRepoOwner(remoteURL string) (owner, repo string, err error) {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return "", "", errors.New("gtw: empty remote URL")
	}
	// Strip protocol.
	remoteURL = strings.TrimPrefix(remoteURL, "https://")
	remoteURL = strings.TrimPrefix(remoteURL, "http://")
	remoteURL = strings.TrimPrefix(remoteURL, "ssh://")
	// git@github.com:foo/bar.git → github.com:foo/bar.git
	remoteURL = strings.TrimPrefix(remoteURL, "git@")
	// Drop ".git" suffix.
	remoteURL = strings.TrimSuffix(remoteURL, ".git")
	// Now we have "github.com/owner/repo" or "github.com:owner/repo"
	// or "gitlab.com/sub/owner/repo" (self-hosted under groups).
	remoteURL = strings.Replace(remoteURL, ":", "/", 1)
	// Drop the host segment.
	parts := strings.Split(remoteURL, "/")
	if len(parts) < 3 {
		return "", "", fmt.Errorf("gtw: cannot parse repo path from %q", remoteURL)
	}
	// parts[0] = host; parts[1..] = owner/repo (possibly deeper
	// for self-hosted group/subgroup paths).
	owner = strings.Join(parts[1:len(parts)-1], "/")
	repo = parts[len(parts)-1]
	if owner == "" || repo == "" {
		return "", "", fmt.Errorf("gtw: empty owner/repo from %q", remoteURL)
	}
	return owner, repo, nil
}

// parseRemoteHost extracts just the host segment from a remote URL.
// Handles every git URL shape in the wild:
//
//	https://host/path.git                     → host
//	http://host/path.git                      → host
//	ssh://git@host/path.git                   → host  (ssh://)
//	ssh://user@host:port/path.git             → host:port (ssh:// with userinfo+port)
//	git@host:path.git                         → host  (scp-style — legacy SSH form)
//	git@host:port:path.git                    → host:port (scp-style with explicit port — git supports this; see git-clone docs)
//	git://host/path.git                       → host  (rare but valid Git protocol)
//	https://user:token@host/path.git          → host  (userinfo stripped; common with gh / glab auth helper)
//	https://host/path.git?ref=main#frag       → host  (query + fragment stripped)
//
// Host extraction is purely lexical — the result is what we feed
// into the Stage B probe (`GET <host>/api/v4/version`). We do NOT
// validate that the host is resolvable; Detect treats probe failures
// as "host doesn't respond" and falls through.
//
// Returns ErrInvalidRemoteURL when the input is empty or unparsable;
// callers (Detect) translate that into a separate user-facing hint
// from "host not supported" (see D3 split).
func parseRemoteHost(remoteURL string) (host string, err error) {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return "", ErrInvalidRemoteURL
	}
	u := remoteURL

	// 1. Strip protocol prefix (one of: https / http / ssh / git).
	switch {
	case strings.HasPrefix(u, "https://"):
		u = strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		u = strings.TrimPrefix(u, "http://")
	case strings.HasPrefix(u, "ssh://"):
		u = strings.TrimPrefix(u, "ssh://")
	case strings.HasPrefix(u, "git://"):
		u = strings.TrimPrefix(u, "git://")
	case strings.HasPrefix(u, "git@"):
		// scp-style legacy SSH form: "git@host:path". The
		// separator between host and path is ":" (not "/"),
		// so the colon→slash step below would clobber a real
		// port number. Strip the prefix, mark the form, and
		// handle the colon→slash specially below.
		u = strings.TrimPrefix(u, "git@")
		// Fall through to colon-handling.
	default:
		// Unknown protocol / plain hostname. Reject — we
		// don't want to feed "example.com" into Stage B and
		// silently probe it.
		return "", fmt.Errorf("%w: unknown scheme in %q", ErrInvalidRemoteURL, remoteURL)
	}

	// 2. Strip userinfo: "user@" or "user:token@" up to the next "/".
	//    We must do this BEFORE the colon→slash transform, because
	//    user:token contains a colon that would otherwise be clobbered.
	if i := strings.Index(u, "@"); i >= 0 {
		slash := strings.Index(u, "/")
		if slash < 0 || i < slash {
			u = u[i+1:]
		}
	}

	// 3. Strip query / fragment.
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}

	// 4. Strip trailing ".git" suffix.
	u = strings.TrimSuffix(u, ".git")

	// 5. Three-way colon disambiguation:
	//
	//      URL-style with port:    https://host:NNNN/path
	//        → first colon is the port separator, keep it; the
	//          split below extracts host:NNNN as one piece.
	//
	//      SCP-style with port:    git@host:NNNN:path
	//        → first colon is port separator, second is path
	//          separator. Convert the second colon to "/" so the
	//          split below extracts host:NNNN cleanly. This is the
	//          case that breaks without isSCPStylePort — see
	//          TestParseRemoteHost_SCPWithPort.
	//
	//      SCP-style without port: git@host:path
	//        → first colon is the path separator, convert to "/".
	//
	//    Heuristic: URL-style port → digits + ("/" | "?" | "#" |
	//    end-of-string). SCP-style port → digits + ":" + path.
	//    Otherwise treat the colon as a path separator.
	if i := strings.Index(u, ":"); i >= 0 {
		rest := u[i+1:]
		switch {
		case isPort(rest):
			// URL-style port — keep as-is.
		case isSCPStylePort(rest):
			// SCP-style port: keep "host:NNNN", convert the
			// SECOND colon (after the digits) to "/".
			second := strings.Index(rest, ":")
			u = u[:i+1+second] + "/" + rest[second+1:]
		default:
			// SCP-style path colon — convert to "/".
			u = u[:i] + "/" + rest
		}
	}

	// 6. Split off the host (first segment).
	parts := strings.SplitN(u, "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		return "", fmt.Errorf("%w: cannot parse host from %q", ErrInvalidRemoteURL, remoteURL)
	}
	return parts[0], nil
}

// isPort reports whether s looks like a TCP port spec ("8080",
// "8080/path", "8080?x=y") — the part that follows the host:colon
// in URL-style URLs (https://host:port/...). Used to keep ports
// attached to the host during parseRemoteHost's scp-vs-URL
// disambiguation.
func isPort(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	if i == len(s) {
		return true
	}
	switch s[i] {
	case '/', '?', '#':
		return true
	}
	return false
}

// isSCPStylePort reports whether s looks like the SCP-style
// "port:path" fragment — digits followed by a colon and a path.
// This is the `git@host:NNNN:path.git` form where the colon
// between the port number and the path is the same character
// that separates host from port. Distinct from isPort: URL-style
// ports are digits-followed-by-slash, scp-style ports are
// digits-followed-by-colon.
//
// Without this helper, parseRemoteHost sees the second `:` in
// `host:NNNN:path` and treats the first `:` as the scp-style
// host/path separator, swallowing the port and breaking the
// self-hosted GitLab-on-non-default-port case.
func isSCPStylePort(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return false // no leading digits
	}
	if i >= len(s) {
		return false // bare digits with nothing after — degenerate
	}
	return s[i] == ':'
}

// redactForDisplay returns a credential-free version of remoteURL
// safe to echo in user-facing IM replies. Strips:
//   - protocol prefix (https / http / ssh / git / git@)
//   - userinfo ("user@" / "user:token@") → replaced with "<redacted>@"
//   - query string / fragment
//   - caps output to 256 runes to bound message size
//
// Returns "" when the input is empty / pure whitespace / fully
// unparseable. Callers should fall back to a generic hint in that
// case (no URL echo) rather than risk leaking partial data.
//
// Test coverage: `TestRedactForDisplay` in gtw_test.go.
func redactForDisplay(remoteURL string) string {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return ""
	}
	u := remoteURL
	// Strip protocol prefix.
	for _, p := range []string{"https://", "http://", "ssh://", "git://"} {
		if strings.HasPrefix(u, p) {
			u = u[len(p):]
			break
		}
	}
	// Strip scp-style "git@" prefix.
	u = strings.TrimPrefix(u, "git@")
	// Strip userinfo: "@" before any "/". Replace with "<redacted>@".
	if at := strings.Index(u, "@"); at >= 0 {
		slash := strings.Index(u, "/")
		if slash < 0 || at < slash {
			u = "<redacted>@" + u[at+1:]
		}
	}
	// Strip query / fragment.
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	// Cap length to bound reply size (URLs can be arbitrarily long
	// when self-hosted paths nest deeply).
	const maxRunes = 256
	runes := []rune(u)
	if len(runes) > maxRunes {
		u = string(runes[:maxRunes]) + "…"
	}
	return u
}

// Detect identifies the git provider for the given remote URL via
// two-stage detection.
//
//	Stage A · URL hint (zero network)
//	  - substring "github.com"  → GitHubProvider{host: <host>}
//	  - substring "gitlab"      → GitLabProvider{host: <host>}
//	  - otherwise                → fall through to Stage B
//
//	Stage B · Live API probe (only when Stage A is ambiguous)
//	  - GET <host>/api/v4/version → GitLabProvider{host, version}
//	                                 (response: {"version": "16.x.x"})
//	  - GET <host>/api/v3/meta    → GitHubProvider{host}
//	                                 (response: instance metadata
//	                                  containing verifiable_password_authentication)
//
// Stage A wins whenever it matches — even if Stage B would also
// recognise the host, because URL hint has zero latency and no
// failure modes (no DNS, no TLS, no 5xx).
//
// Stage B failures are classified, not collapsed:
//
//   - both endpoints failed at the transport layer →
//     ErrProviderUnreachable, carrying the transport cause (the host
//     never answered)
//   - at least one endpoint came back — a body with no matching
//     fingerprint, or a 5xx, which is a response and therefore not
//     silence → ErrUnsupportedProvider (the host answered, it just
//     isn't GitHub / GitLab)
//
// `prober` may be nil; production uses ExecHTTPProber{} with a
// defaultProbeTimeout budget per scheme attempt. Tests inject a fake
// that returns canned JSON.
func Detect(ctx context.Context, remoteURL string, prober HTTPProber, dir string) (GitProvider, error) {
	prov, _, err := detect(ctx, remoteURL, prober, dir)
	return prov, err
}

// detect is Detect plus one extra fact the caller cannot otherwise
// get: whether the answer came from the live probe. Stage A's URL
// hint is a function of the whole raw remote URL — a path segment or
// credential containing "gitlab" decides it — so it is not a property
// of the host and must not be memoised host-wide. Only Stage B
// answers, which is what ProviderCache stores.
func detect(ctx context.Context, remoteURL string, prober HTTPProber, dir string) (GitProvider, bool, error) {
	if prober == nil {
		prober = &ExecHTTPProber{}
	}
	host, err := parseRemoteHost(remoteURL)
	if err != nil {
		// URL itself is malformed (empty / unknown scheme / no
		// host segment). Don't wrap with ErrUnsupportedProvider
		// — D3 split: this is "URL error", not "provider
		// unsupported". Callers can errors.Is(err, ErrInvalidRemoteURL).
		return nil, false, err
	}

	// Stage A · URL hint (zero network).
	lower := strings.ToLower(remoteURL)
	switch {
	case strings.Contains(lower, "github.com"):
		return &GitHubProvider{host: host, CLIDir: dir}, false, nil
	case strings.Contains(lower, "gitlab"):
		return &GitLabProvider{host: host, CLIDir: dir}, false, nil
	}

	// Stage B · Live API probe (only when Stage A was ambiguous).
	// Order: GitLab first (cheaper, more deterministic), then
	// GitHub. Single-probe failure is not fatal; we move on, but we
	// keep the error — whether the host answered at all is what
	// separates "not GitHub/GitLab" from "not reachable".
	var probeErrs []error
	if body, err := prober.Probe(ctx, host, "/api/v4/version"); err == nil {
		// Strong fingerprint: GitLab's version object.
		var v struct {
			Version  string `json:"version"`
			Revision string `json:"revision"`
		}
		if json.Unmarshal(body, &v) == nil && (v.Version != "" || v.Revision != "") {
			return &GitLabProvider{host: host, version: v.Version, CLIDir: dir}, true, nil
		}
		// Soft fingerprint: GitLab's auth/permission error envelope.
		// /api/v4 is GitLab-only — GitHub Enterprise uses /api/v3, so
		// a response with the GitLab envelope ({"message":"401
		// Unauthorized"} etc.) at this path is GitLab-shaped. This
		// catches auth-protected self-hosted GitLab reachable only
		// via plain HTTP (corporate proxy blocks :443), where
		// /api/v4/version answers 401 instead of 200.
		var env struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &env) == nil && env.Message != "" {
			return &GitLabProvider{host: host, CLIDir: dir}, true, nil
		}
	} else {
		probeErrs = append(probeErrs, err)
	}
	if body, err := prober.Probe(ctx, host, "/api/v3/meta"); err == nil {
		var meta map[string]json.RawMessage
		if json.Unmarshal(body, &meta) == nil {
			// GitHub Enterprise's /api/v3/meta returns
			// {"verifiable_password_authentication":..., ...}.
			// We deliberately do NOT loosen this branch to
			// "any JSON body" the way the /api/v4 probe is:
			// GitLab answers 404 with a JSON envelope on
			// /api/v3/meta, which would misclassify as GitHub.
			if _, hasGH := meta["verifiable_password_authentication"]; hasGH {
				return &GitHubProvider{host: host, CLIDir: dir}, true, nil
			}
		}
	} else {
		probeErrs = append(probeErrs, err)
	}
	if len(probeErrs) == 2 && !anyResponded(probeErrs) {
		return nil, false, &unreachableError{errs: probeErrs}
	}
	return nil, false, fmt.Errorf("%w: %s", ErrUnsupportedProvider, host)
}

// anyResponded reports whether any probe error carries errProbeStatus
// — that is, whether the host was actually reached and answered with
// a 5xx. ErrProviderUnreachable means "nothing came back"; a 5xx
// means something did, so it classifies as ErrUnsupportedProvider
// (host answered, no fingerprint matched) instead of sending the user
// after their network.
func anyResponded(errs []error) bool {
	for _, err := range errs {
		if errors.Is(err, errProbeStatus) {
			return true
		}
	}
	return false
}

// unreachableError is the Detect result for "neither endpoint
// answered". Its message is the probe text alone — the reply
// templates supply their own lead-in, and each `*url.Error` already
// names its own URL, so restating host and path here would repeat
// them a third and fourth time in a reply that has to fit an IM
// message.
//
// Unwrap exposes ErrProviderUnreachable alongside the underlying
// probe errors, so callers can classify with errors.Is and the
// transport cause stays in the chain.
type unreachableError struct {
	errs []error
}

func (e *unreachableError) Error() string {
	parts := make([]string, 0, len(e.errs))
	for _, err := range e.errs {
		parts = append(parts, err.Error())
	}
	// One line per endpoint: this string is rendered verbatim under a
	// "  → " lead-in in the chat reply, and a single-line wall of four
	// dial errors is unreadable.
	return strings.Join(parts, "\n")
}

func (e *unreachableError) Unwrap() []error {
	return append([]error{ErrProviderUnreachable}, e.errs...)
}

// NewProvider is the kind+host convenience constructor. Production
// callers should prefer Detect, which performs two-stage detection
// and binds host + version in one call. Use NewProvider only when
// the caller has already identified the kind (e.g. tests, or a
// future "force provider" override flag).
func NewProvider(kind ProviderKind, host, dir string) (GitProvider, error) {
	switch kind {
	case ProviderGitHub:
		return &GitHubProvider{host: host, CLIDir: dir}, nil
	case ProviderGitLab:
		return &GitLabProvider{host: host, CLIDir: dir}, nil
	default:
		return nil, ErrUnsupportedProvider
	}
}

// HTTPProber abstracts the HTTP client used to probe provider
// version / meta endpoints. Same pattern as CLIRunner / GitRunner:
// production uses ExecHTTPProber; tests inject a fake that returns
// canned JSON for fixture-driven unit tests.
type HTTPProber interface {
	// Probe issues a GET <host><path> and returns the response
	// body on 2xx/3xx/4xx. Any non-5xx response counts as
	// "this endpoint actually responded" — including 401 auth-
	// required, which Detect fingerprints via the GitLab /
	// GitHub Enterprise error envelope. Transport failure and
	// 5xx return an error so callers (Detect) can move on.
	//
	// Implementations may apply scheme fallback (HTTPS raced
	// against plain HTTP) — see ExecHTTPProber for the production
	// behaviour.
	Probe(ctx context.Context, host, path string) ([]byte, error)
}

// defaultProbeTimeout is the per-scheme budget ExecHTTPProber.Probe
// uses when Timeout is zero. 5s is sized for a self-hosted GitLab /
// GitHub Enterprise reached over a corporate link or VPN, where the
// API round-trip plus a cold TLS handshake routinely runs past the
// 3s that felt adequate against a datacenter instance.
//
// Detect probes two endpoints and the two schemes race, so a host
// that answers nothing costs about 2× this. That cost is paid once
// per REACHABLE host per daemon lifetime, because successful
// detections are memoised by ProviderCache. A host that fails is
// re-probed on every call — the cache deliberately stores successes
// only, so a proxy that gets fixed takes effect on the next command
// — so the 2× figure is the repeated cost for an unreachable host,
// paid on every /gtw dispatch and every stamp-path CollectPR.
const defaultProbeTimeout = 5 * time.Second

// ExecHTTPProber is the production HTTPProber.
type ExecHTTPProber struct {
	// Timeout bounds EACH scheme attempt. Zero defaults to
	// defaultProbeTimeout (5s) — long enough for a healthy GitLab /
	// GitHub Enterprise response, short enough that stalled servers
	// don't block the /gtw message path. The schemes race on
	// independent budgets, so the loser costs nothing; see Probe.
	Timeout time.Duration

	// InsecureSkipVerify disables TLS verification. Defaults to
	// false. Self-hosted GitHub Enterprise / GitLab with self-
	// signed certs require this; users set it via the prober at
	// construction (cfg wiring is F-50 §8 backlog).
	InsecureSkipVerify bool
}

// Probe implements HTTPProber.
//
// Scheme fallback: races HTTPS against plain HTTP on the same path,
// each with its own Timeout, and returns the first body either one
// produces. The fallback is essential for internal self-hosted
// GitLab / GitHub Enterprise — many of those instances run on bare
// IPs behind a corporate HTTP proxy that refuses CONNECT to :443, or
// behind a firewall that drops it outright, but expose the API on
// plain HTTP. HTTPS alone would fail with "502 CONNECT tunnel
// failed" (or hang until the budget expired) and report the host as
// unrecognised or unreachable to /gtw pr.
//
// Returns the response body on 2xx/3xx/4xx (any status that proves
// the endpoint actually responded — including 401 auth-required,
// which Detect fingerprints as a GitLab / GitHub Enterprise error
// envelope). 5xx and transport failure of BOTH schemes return an
// error that names both schemes' underlying failures — Detect
// forwards it to the user, and "dial tcp: i/o timeout" is the only
// thing that tells them which network problem to go fix.
//
// Total wall-clock is bounded by Timeout, not 2×Timeout: the two
// schemes race, so the call costs at most one budget. Detect probes
// two endpoints, so a fully unreachable host still surfaces in
// roughly 2×Timeout. The budget is per attempt rather than split
// between them — splitting would cap a slow-but-working HTTPS
// attempt at half, turning a healthy remote instance into a false
// ErrProviderUnreachable. The caller's own ctx deadline still caps
// the whole call, so a caller with a tighter budget keeps it.
func (p *ExecHTTPProber) Probe(ctx context.Context, host, path string) ([]byte, error) {
	if p == nil {
		p = &ExecHTTPProber{}
	}
	timeout := p.Timeout
	if timeout == 0 {
		timeout = defaultProbeTimeout
	}

	var transport http.RoundTripper = http.DefaultTransport
	if p.InsecureSkipVerify {
		transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
	}
	cli := &http.Client{Transport: transport}

	// Both schemes race on their own budget, derived from the
	// caller's ctx. Two serial defects forced this shape:
	//
	//   - Sharing one context across the schemes meant a host whose
	//     :443 is silently dropped (firewall DROP, not REJECT — no
	//     RST, no fast failure) spent the entire budget on HTTPS and
	//     handed the HTTP fallback an already-expired context. A
	//     self-hosted GitLab answering /api/v4/version in 30ms over
	//     plain HTTP was reported as unreachable.
	//   - Even with independent budgets, running them one after the
	//     other made the caller pay for the dead scheme before the
	//     live one got its turn.
	//
	// The race does NOT mean "first answer wins" — HTTPS keeps a
	// guaranteed first look. A host can serve different content per
	// port: a captive portal or login redirect on :80 in front of a
	// perfectly healthy GitLab on :443. Letting the fast HTTP
	// response win there returns `<html>…</html>`, fingerprints
	// nothing, and reports a reachable GitLab as an unsupported
	// platform — the same misdiagnosis this whole path exists to
	// remove. So an HTTP result is held until HTTPS has reported,
	// and HTTPS is returned whenever it produced anything usable.
	//
	// The cost of that guarantee is the one the race was meant to
	// avoid: when :443 is dropped, the caller waits out the HTTPS
	// budget before the HTTP body is returned. That is one wait per
	// host per daemon lifetime, because successful detections are
	// memoised by ProviderCache.
	//
	// Cost the other way: every Stage B probe now issues two
	// requests per endpoint and always includes one plaintext GET to
	// :80, even when HTTPS would have answered. On an
	// HTTPS-only instance that is one extra request the access log
	// will show.
	//
	// Deriving each attempt from ctx keeps the caller's deadline as
	// the outer bound; cancelling it on return aborts the loser.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type attempt struct {
		scheme string
		body   []byte
		// err is nil exactly when probeOnce returned a usable body.
		err error
	}
	// Buffered so the losing goroutine can always report, even
	// after the winner has returned and cancelled it.
	done := make(chan attempt, 2)
	for _, scheme := range []string{"https", "http"} {
		schemeCtx, cancelScheme := context.WithTimeout(ctx, timeout)
		go func() {
			defer cancelScheme()
			body, err := probeOnce(schemeCtx, cli, scheme+"://"+host+path)
			done <- attempt{scheme: scheme, body: body, err: err}
		}()
	}

	// Collected per scheme rather than in arrival order so the error
	// text stays byte-identical regardless of which attempt failed
	// first.
	var https, http attempt
	for range 2 {
		r := <-done
		if r.scheme == "https" {
			https = r
			if r.err == nil {
				return r.body, nil
			}
		} else {
			http = r
		}
	}
	if http.err == nil {
		return http.body, nil
	}
	// No host/path prefix here: each `*url.Error` already spells out
	// the URL it failed on, and the reply templates that render this
	// string have already named the remote. Both causes are wrapped
	// rather than formatted, so errors.Is / errors.As keep reaching
	// the per-scheme *url.Error underneath — unreachableError's
	// contract says the transport cause stays in the chain, and the
	// log-oriented callers need it there even when the chat reply
	// only shows the text.
	return nil, fmt.Errorf("both https and http failed: %w; %w",
		https.err, http.err)
}

// errProbeStatus marks a probe that reached the host and got an HTTP
// response, one Detect should still treat as a failure: 5xx means the
// request landed but the answer is not a platform API response, so the
// scheme fallback moves on. Detect needs the distinction because a
// server answering "502 Bad Gateway" (corporate proxy, deploy window,
// broken reverse proxy) has demonstrably NOT gone silent — reporting
// that as ErrProviderUnreachable would send the user to debug their
// network instead of their server.
var errProbeStatus = errors.New("probe: endpoint returned 5xx")

// probeOnce issues a single GET against url. Returns the body on
// 2xx/3xx/4xx and a non-nil error on transport failure or 5xx so the
// caller can try the next scheme and still report why this one didn't
// work. A 5xx error wraps errProbeStatus; a transport error does not,
// which is how Detect separates "unreachable" from "answered, badly".
func probeOnce(ctx context.Context, cli *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "nightme-git-provider-detect/1.0")
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: GET %s: %s", errProbeStatus, url, resp.Status)
	}
	return body, nil
}

// CLIRunner abstracts gh / glab. Same pattern as GitRunner: tests
// inject a fake; production delegates to runCmd (see exec.go).
//
// Note: this interface does NOT take a dir argument. Callers that
// know the directory the CLI belongs in should bind it via a wrapper
// (see resolveProvider) so ExecCLIRunner.Dir is non-empty when
// invoked — otherwise gh will inherit the daemon CWD, which can be
// stale.
type CLIRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// ExecCLIRunner is the production CLIRunner. Dir, when set, is
// passed to runCmd so the spawned gh/glab process runs in that
// directory instead of inheriting the daemon CWD (see exec.go).
type ExecCLIRunner struct {
	Dir string
}

// Run implements CLIRunner by delegating to runCmd. Dir flows
// through transparently — empty means "inherit parent CWD", which
// preserves the pre-refactor behavior for callers that have no
// known workspace yet.
//
// A CLI that cannot start is reported as ErrCLICannotStart, naming
// the directory it was bound to. The spawn failure it wraps is an
// ENOENT about a path that exists — Go 1.20 and later name the
// directory ("chdir /gone: no such file or directory"), older
// toolchains named the binary ("fork/exec /usr/bin/gh: no such file
// or directory"), which is what read as a missing installation.
func (e ExecCLIRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	stdout, stderr, err := runCmd(ctx, e.Dir, name, args...)
	if err == nil || !isCLIStartFailure(err) {
		return stdout, stderr, err
	}
	if e.Dir == "" {
		return stdout, stderr, fmt.Errorf("%w: %s: %w", ErrCLICannotStart, name, err)
	}
	return stdout, stderr, fmt.Errorf("%w: %s (in %s): %w", ErrCLICannotStart, name, e.Dir, err)
}

// GitHubProvider wraps the `gh` CLI. Auth is delegated to
// `gh auth status` — the user is expected to have run `gh auth
// login` once. nightme never persists its own token (F-50 §4.3).
//
// host is set by Detect / NewProvider. Version() always returns ""
// because GitHub has no public version endpoint (neither github.com
// nor GitHub Enterprise exposes one via /api/v3/meta).
type GitHubProvider struct {
	Runner CLIRunner

	// CLIDir is the working directory spawned gh/glab processes
	// should run in. The caller of resolveProvider decides it: the
	// worktree for the commands that run inside one, the repository
	// root for the ones that outlive it (/gtw close finalizes the
	// pull request after the worktree is gone). Binding it keeps gh
	// from falling back to the daemon CWD (which may have been
	// stale'd since startup — see exec.go for the full rationale).
	// Empty means "inherit parent CWD", matching the pre-fix
	// behavior for callers that haven't yet discovered their
	// workspace.
	CLIDir string

	host string

	// globalIDs memoises the global id of an issue number for the
	// lifetime of this provider. Writing a relation needs the
	// blocker's id, and one draft set names the same blocker from
	// several dependents.
	globalIDsMu sync.RWMutex
	globalIDs   map[int]int
}

// Kind implements GitProvider.
func (c *GitHubProvider) Kind() ProviderKind { return ProviderGitHub }

// Host implements GitProvider.
func (c *GitHubProvider) Host() string { return c.host }

// Version implements GitProvider. Always "" for GitHub.
func (c *GitHubProvider) Version() string { return "" }

func (c *GitHubProvider) runner() CLIRunner {
	if c.Runner != nil {
		return c.Runner
	}
	return ExecCLIRunner{Dir: c.CLIDir}
}

// GetIssue runs `gh issue view <id> --repo <owner>/<repo> --json ...`
// and decodes the result. The --json flag was added in gh 2.8; if
// the user's gh is older the command fails with a clear message.
func (c *GitHubProvider) GetIssue(ctx context.Context, owner, repo string, id int) (*Issue, error) {
	repoRef := owner + "/" + repo
	if c.host != "" {
		repoRef = c.host + "/" + repoRef
	}
	args := []string{
		"issue", "view", fmt.Sprintf("%d", id),
		"--repo", repoRef,
		"--json", "number,title,body,state,labels,url",
	}
	stdout, stderr, err := c.runner().Run(ctx, "gh", args...)
	if err != nil {
		if strings.Contains(stderr, "Could not resolve to an Issue") ||
			strings.Contains(stderr, "404 Not Found") {
			return nil, fmt.Errorf("%w: %s", ErrIssueNotFound, stderr)
		}
		return nil, fmt.Errorf("gh issue view: %v: %s", err, stderr)
	}
	var raw struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("gh issue view: decode json: %w", err)
	}
	labels := make([]string, 0, len(raw.Labels))
	for _, l := range raw.Labels {
		labels = append(labels, l.Name)
	}
	return &Issue{
		ID:          raw.Number,
		Title:       raw.Title,
		Body:        raw.Body,
		State:       strings.ToLower(raw.State),
		Labels:      labels,
		URL:         raw.URL,
		Attachments: c.attachmentsFromBody(raw.Body),
	}, nil
}

func (c *GitHubProvider) UpdateIssue(ctx context.Context, owner, repo string, id int, title, body string) error {
	path := fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, id)
	data, err := json.Marshal(githubIssueFields{Title: title, Body: body})
	if err != nil {
		return err
	}
	return updateIssueFields(ctx, c.runner(), "gh", c.host, "PATCH", path, data)
}

// ListIssues runs `gh api "repos/<owner>/<repo>/issues?state=open&per_page=100&sort=created&direction=asc"`
// and decodes the open issues, oldest first.
//
// GitHub's issue endpoint returns pull requests as well as issues;
// every entry that carries a `pull_request` marker is dropped — a
// pull request is not something /gtw can work on.
//
// The page is the oldest 100 open issues. Anything older than that
// is outside the window and is not considered.
func (c *GitHubProvider) ListIssues(ctx context.Context, owner, repo string) ([]*Issue, error) {
	path := fmt.Sprintf("repos/%s/%s/issues?state=open&per_page=%d&sort=created&direction=asc",
		owner, repo, listIssuesPerPage)
	stdout, stderr, err := c.runner().Run(ctx, "gh", "api", path)
	if err != nil {
		return nil, fmt.Errorf("gh api issues: %v: %s", err, stderr)
	}
	var raw []githubIssueJSON
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("gh api issues: decode json: %w", err)
	}
	out := make([]*Issue, 0, len(raw))
	for _, r := range raw {
		if r.PullRequest != nil {
			continue
		}
		out = append(out, r.toIssue())
	}
	return out, nil
}

// ListBlockedBy runs `gh api "repos/<owner>/<repo>/issues/<id>/dependencies/blocked_by"`
// and decodes the issues that block the given one.
//
// GitHub's issue dependencies are a preview feature: a repository
// without it answers 404. That is reported as
// ErrRelationsUnsupported so the caller can say "this platform
// does not tell us" instead of pretending the issue has no
// prerequisites.
//
// Every entry is kept, pull requests included: a prerequisite that
// is an open pull request has not landed, and dropping it would
// read as "no blocker" — the one direction that lets work start
// on an unmet dependency. The state decides: an open entry blocks,
// a closed one has landed.
func (c *GitHubProvider) ListBlockedBy(ctx context.Context, owner, repo string, id int) ([]*Issue, error) {
	path := fmt.Sprintf("repos/%s/%s/issues/%d/dependencies/blocked_by", owner, repo, id)
	stdout, stderr, err := c.runner().Run(ctx, "gh", "api", path)
	if err != nil {
		if hasHTTPStatus(stderr, http.StatusNotFound) {
			return nil, fmt.Errorf("%w: gh api %s: %s", ErrRelationsUnsupported, path, strings.TrimSpace(stderr))
		}
		return nil, fmt.Errorf("gh api dependencies: %v: %s", err, stderr)
	}
	var raw []githubIssueJSON
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("gh api dependencies: decode json: %w", err)
	}
	out := make([]*Issue, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.toIssue())
	}
	return out, nil
}

// AddBlockedBy makes the issue `id` blocked by `blocker`.
//
// GitHub names the blocker by its global id, not by its issue
// number, so the id is read first:
//
//	gh api repos/<owner>/<repo>/issues/<blocker>
//	gh api --method POST repos/<owner>/<repo>/issues/<id>/dependencies/blocked_by -F issue_id=<global id>
//
// `-F` sends the id as a JSON integer; `-f` would send a string,
// which the platform rejects.
//
// A repository without the dependencies feature answers 404 —
// ErrRelationsUnsupported, the same answer ListBlockedBy gives for
// it.
func (c *GitHubProvider) AddBlockedBy(ctx context.Context, owner, repo string, id, blocker int) error {
	blockerID, err := c.issueGlobalID(ctx, owner, repo, blocker)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("repos/%s/%s/issues/%d/dependencies/blocked_by", owner, repo, id)
	_, stderr, err := c.runner().Run(ctx, "gh", "api", "--method", "POST", path,
		"-F", fmt.Sprintf("issue_id=%d", blockerID))
	if err != nil {
		if hasHTTPStatus(stderr, http.StatusNotFound) {
			return fmt.Errorf("%w: gh api %s: %s", ErrRelationsUnsupported, path, strings.TrimSpace(stderr))
		}
		return fmt.Errorf("gh api dependencies: %v: %s", err, stderr)
	}
	return nil
}

// issueGlobalID reads the global id of an issue — the `id` field
// of GitHub's issue JSON, which is not the issue number.
//
// The answer is memoised: one draft set names the same blocker
// from several dependents, and a global id never changes.
func (c *GitHubProvider) issueGlobalID(ctx context.Context, owner, repo string, number int) (int, error) {
	c.globalIDsMu.RLock()
	id, ok := c.globalIDs[number]
	c.globalIDsMu.RUnlock()
	if ok {
		return id, nil
	}
	path := fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, number)
	stdout, stderr, err := c.runner().Run(ctx, "gh", "api", path)
	if err != nil {
		return 0, fmt.Errorf("gh api %s: %v: %s", path, err, stderr)
	}
	var raw struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return 0, fmt.Errorf("gh api %s: decode json: %w", path, err)
	}
	if raw.ID <= 0 {
		return 0, fmt.Errorf("gh api %s: response has no id: %s", path, strings.TrimSpace(stdout))
	}
	c.globalIDsMu.Lock()
	if c.globalIDs == nil {
		c.globalIDs = make(map[int]int)
	}
	c.globalIDs[number] = raw.ID
	c.globalIDsMu.Unlock()
	return raw.ID, nil
}

// CreateIssue runs `gh issue create --repo <owner>/<repo> --title
// <title> --body-file <tmp>`. gh prints the new issue URL on
// stdout; the issue number is its last path segment.
func (c *GitHubProvider) CreateIssue(ctx context.Context, owner, repo, title, body string) (*Issue, error) {
	bodyFile, err := writeIssueBodyFile(body)
	if err != nil {
		return nil, err
	}
	defer os.Remove(bodyFile)

	stdout, stderr, err := c.runner().Run(ctx, "gh",
		"issue", "create",
		"--repo", owner+"/"+repo,
		"--title", title,
		"--body-file", bodyFile,
	)
	if err != nil {
		return nil, wrapCreateIssueError(err, stderr, "gh")
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	issueURL := strings.TrimSpace(lines[len(lines)-1])
	id := issueIDFromURL(issueURL)
	if id == 0 {
		return nil, fmt.Errorf("gh issue create: cannot parse issue URL from output %q", strings.TrimSpace(stdout))
	}
	return &Issue{ID: id, Title: title, Body: body, State: "open", URL: issueURL}, nil
}

// attachmentsFromBody extracts download candidates from the
// GitHub issue body. GitHub doesn't have a first-class issue
// attachments API — user uploads (screenshots, logs, dumps)
// inline as `![](url)` or `[](url)` in the body markdown.
// parseMarkdownAttachmentLinks pulls every link candidate;
// attachmentsFromHints resolves each to an IssueAttachment
// (filename + MIME hint). Both helpers are shared with the
// GitLab provider — the body convention is identical, so the
// per-provider method is a thin seam rather than a parallel
// parser.
//
// v1 accepts any http(s) URL regardless of host; non-upload
// hosts may include redirects that downloadAttachments has to
// handle. Returns nil when the body has no link candidates.
//
// Method is named on the provider (not a free function) so the
// strategy is discoverable from the GitHubProvider type —
// future Gitea / Bitbucket providers each get their own
// attachmentsFromBody with their own parser rules.
func (c *GitHubProvider) attachmentsFromBody(body string) []IssueAttachment {
	return attachmentsFromMarkdownBody(body)
}

// AddIssueLabel runs `gh issue edit <id> --add-label <label> --repo ...`.
// The label must already exist in the repository's catalog; use
// CreateLabel first if uncertain. gh does not auto-create labels
// here (would fail with '"<label>" not found' on a fresh repo).
func (c *GitHubProvider) AddIssueLabel(ctx context.Context, owner, repo string, id int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "gh",
		"issue", "edit", fmt.Sprintf("%d", id),
		"--repo", owner+"/"+repo,
		"--add-label", label,
	)
	if err != nil {
		return fmt.Errorf("gh issue edit --add-label: %v: %s", err, stderr)
	}
	return nil
}

// RemoveIssueLabel runs `gh issue edit <id> --remove-label <label> --repo ...`.
func (c *GitHubProvider) RemoveIssueLabel(ctx context.Context, owner, repo string, id int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "gh",
		"issue", "edit", fmt.Sprintf("%d", id),
		"--repo", owner+"/"+repo,
		"--remove-label", label,
	)
	if err != nil {
		return fmt.Errorf("gh issue edit --remove-label: %v: %s", err, stderr)
	}
	return nil
}

// AddPRLabel runs `gh pr edit <number> --add-label <label> --repo ...`.
// The label must already exist in the repository's catalog — the
// catalog is shared with issues, so ensureRepoLabels covers it.
func (c *GitHubProvider) AddPRLabel(ctx context.Context, owner, repo string, number int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "gh",
		"pr", "edit", strconv.Itoa(number),
		"--add-label", label,
		"--repo", owner+"/"+repo,
	)
	if err != nil {
		return fmt.Errorf("gh pr edit --add-label: %v: %s", err, stderr)
	}
	return nil
}

// CreateLabel runs `gh label create <name> --color <color>
// --description <description> --repo <owner>/<repo>`. Idempotent:
// gh creates the label if missing. When the label already exists,
// gh exits 1 with stderr
//
//	label with name "<name>" already exists; use `--force` to update
//	its color and description
//
// We deliberately DO NOT pass --force: --force would update the
// existing label's color / description, which contradicts the
// GitProvider.CreateLabel contract ("existing labels are no-ops;
// color / description are NOT propagated"). Humans who hand-tuned
// a label's color or description must not have their changes
// silently overwritten on every /gtw fix.
//
// The "already exists" stderr substring is sniffed as success —
// mirroring the GitLab implementation, which also lacks an
// explicit idempotency flag. gh's stderr wording has been stable
// since gh 2.0 (when `gh label create` shipped); the substring
// match is case-sensitive to avoid false positives on unrelated
// errors like "label name contains invalid characters" or 403
// permission denied.
func (c *GitHubProvider) CreateLabel(ctx context.Context, owner, repo, name, color, description string) error {
	args := []string{
		"label", "create", name,
		"--repo", owner + "/" + repo,
		"--color", color,
		"--description", description,
	}
	_, stderr, err := c.runner().Run(ctx, "gh", args...)
	if err == nil {
		return nil
	}
	// gh stderr for an existing label: 'label with name "<name>"
	// already exists; use `--force` to update its color and
	// description'. Match the substring exactly; the surrounding
	// text is not relied on.
	if strings.Contains(stderr, "already exists") {
		return nil
	}
	return fmt.Errorf("gh label create: %v: %s", err, strings.TrimSpace(stderr))
}

// ListLabels runs `gh api "repos/<owner>/<repo>/labels?per_page=100"`
// and returns the label names the repository's catalog holds.
//
// The page carries the first 100 labels of the catalog. A
// repository with more labels than that reports a label as missing
// even when it is present — the caller creates it, and
// CreateLabel treats "already exists" as success, so the catalog
// still ends up right.
func (c *GitHubProvider) ListLabels(ctx context.Context, owner, repo string) ([]string, error) {
	path := fmt.Sprintf("repos/%s/%s/labels?per_page=%d", owner, repo, listLabelsPerPage)
	stdout, stderr, err := c.runner().Run(ctx, "gh", "api", path)
	if err != nil {
		return nil, fmt.Errorf("gh api labels: %v: %s", err, stderr)
	}
	return decodeLabelNames("gh", stdout)
}

// decodeLabelNames turns a platform's label-list response into the
// label names it carries. Both platforms answer with a flat array
// of label objects, so the decoding is shared — only the CLI they
// were read through differs.
//
// platform names the CLI in the decode error ("gh" / "glab"), so a
// failure still says which platform's response could not be parsed.
func decodeLabelNames(platform, stdout string) ([]string, error) {
	var raw []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("%s api labels: decode json: %w", platform, err)
	}
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.Name)
	}
	return out, nil
}

// CreatePR runs `gh pr create --base <base> --head <head> --title
// <title> --body <body> --repo <owner>/<repo>`. The head branch must
// already be pushed to origin (dispatchPR's first readiness gate
// enforces this via `git ls-remote --heads origin <branch>` —
// see pr.go's gate 1); if not, gh prints a "head ref" GraphQL
// validator error and wrapCreatePRError translates it to
// ErrStaleUpstream.
//
// gh exits 0 with the PR URL on stdout when the PR is created;
// non-zero + stderr "already exists" → ErrPRExists; any other
// non-zero → wrapped error with stderr preserved.
func (c *GitHubProvider) CreatePR(ctx context.Context, owner, repo, base, head, title, body string) (string, error) {
	args := []string{
		"pr", "create",
		"--base", base,
		"--head", head,
		"--title", title,
		"--body", body,
		"--repo", owner + "/" + repo,
	}
	stdout, stderr, err := c.runner().Run(ctx, "gh", args...)
	if err != nil {
		if classified := c.classifyCreatePRError(stderr); classified != nil {
			return "", classified
		}
		return "", wrapCreatePRError(err, stderr, "gh")
	}
	return strings.TrimSpace(stdout), nil
}

// ghStaleUpstreamSubstrings are the GitHub GraphQL validator
// messages createPullRequest surfaces for "head ref is bad /
// branch missing on origin". These are the literals GitHub's
// GraphQL validator returns; see F-237 for the original bug.
//
// Lives next to GitHubProvider (not in the shared layer) so
// adding a third provider (Gitea, Bitbucket) does not require
// editing this file's substring table — each provider owns its
// own detection.
var ghStaleUpstreamSubstrings = []string{
	"Head ref must be a branch",
	"Head sha can't be blank",
	"Base sha can't be blank",
}

// classifyCreatePRError translates known gh CreatePR stderr
// fragments into typed sentinel errors. Returns nil for stderr
// that does not match any known pattern — the caller falls
// back to wrapCreatePRError (the provider-agnostic helper).
//
// Detection order matters: ErrNoCommitsBetween is checked
// before ErrStaleUpstream because the two classes are distinct
// (branch-exists-but-empty vs branch-missing-on-origin) but
// can superficially look similar in failure logs. The dispatch
// layer surfaces each with a different user-facing hint, so
// getting the classification wrong directly misleads the user.
func (c *GitHubProvider) classifyCreatePRError(stderr string) error {
	trimmed := strings.TrimSpace(stderr)
	if strings.Contains(trimmed, "No commits between") {
		return fmt.Errorf("%w: %s", ErrNoCommitsBetween, trimmed)
	}
	for _, s := range ghStaleUpstreamSubstrings {
		if strings.Contains(trimmed, s) {
			return fmt.Errorf("%w: %s", ErrStaleUpstream, trimmed)
		}
	}
	return nil
}

// FindOpenPRForBranch runs `gh pr list --head <head> --state
// open --json number,url,state,headRefOid,baseRefName --repo
// <owner>/<repo>` and returns the freshest matching open PR.
// Returns (nil, nil) on empty list — the common case when the
// branch has never had a PR opened.
//
// Error contract: known failure modes (CLI not installed) are
// translated to ErrCLINotInstalled; everything else is wrapped
// verbatim. Stale-upstream doesn't apply to a list call (gh
// returns empty list, not an error, when the head doesn't exist
// on origin), so it has no special handling here.
func (c *GitHubProvider) FindOpenPRForBranch(ctx context.Context, owner, repo, head string) (*PR, error) {
	stdout, stderr, err := c.listPRsForBranch(ctx, owner, repo, head, "open")
	if err != nil {
		return nil, wrapListPRError(err, stderr, "gh")
	}
	return decodeGitHubPRList(stdout)
}

// GetPR runs `gh pr list --head <head> --state open --json
// number,url,state --repo <owner>/<repo>` and returns the first
// matching PR.
//
// gh emits an empty JSON array `[]` when no open PR exists for
// the head branch; we surface that as (nil, nil) so callers
// don't have to special-case "no PR yet". A non-zero exit with
// stderr (auth failure, network down, rate-limited) wraps the
// underlying error verbatim.
func (c *GitHubProvider) GetPR(ctx context.Context, owner, repo, head string) (*PR, error) {
	stdout, stderr, err := c.listPRsForBranch(ctx, owner, repo, head, "open")
	if err != nil {
		return nil, fmt.Errorf("gh pr list --head %s: %w: %s", head, err, strings.TrimSpace(stderr))
	}
	return decodeGitHubPRList(stdout)
}

// FindPRForBranch runs `gh pr list --head <head> --state all
// --json number,url,state,headRefOid,baseRefName --repo
// <owner>/<repo>` and returns the freshest PR of the branch,
// whatever its state.
//
// The state filter is "all" on purpose: /gtw close finalizes the
// pull request after the merge, and a merged pull request is not
// open anymore. gh answers an empty JSON array when the branch
// never had a PR — that is (nil, nil), not an error.
func (c *GitHubProvider) FindPRForBranch(ctx context.Context, owner, repo, head string) (*PR, error) {
	stdout, stderr, err := c.listPRsForBranch(ctx, owner, repo, head, "all")
	if err != nil {
		return nil, wrapListPRError(err, stderr, "gh")
	}
	return decodeGitHubPRList(stdout)
}

// listPRsForBranch runs `gh pr list --head <head> --state <state>
// --json number,url,state,headRefOid,baseRefName --repo
// <owner>/<repo>` and returns the CLI's stdout and stderr.
//
// The three lookups differ only in the state filter: two want the
// open pull requests, one wants every state. The error wrapping
// stays with the callers — they do not agree on it.
//
// headRefOid + baseRefName ride along because a caller that tears
// local state down after a merge has to prove two things the number
// and the state cannot: that the pull request merged INTO the
// default branch, and that the local branch tip is the very commit
// the platform merged.
func (c *GitHubProvider) listPRsForBranch(ctx context.Context, owner, repo, head, state string) (string, string, error) {
	args := []string{
		"pr", "list",
		"--head", head,
		"--state", state,
		"--json", "number,url,state,headRefOid,baseRefName",
		"--repo", owner + "/" + repo,
	}
	stdout, stderr, err := c.runner().Run(ctx, "gh", args...)
	return stdout, stderr, err
}

// ListPRLabels runs `gh pr view <number> --json labels --repo
// <owner>/<repo>` and returns the names of the labels the pull
// request carries.
func (c *GitHubProvider) ListPRLabels(ctx context.Context, owner, repo string, number int) ([]string, error) {
	args := []string{
		"pr", "view", strconv.Itoa(number),
		"--json", "labels",
		"--repo", owner + "/" + repo,
	}
	stdout, stderr, err := c.runner().Run(ctx, "gh", args...)
	if err != nil {
		return nil, fmt.Errorf("gh pr view --json labels: %w: %s", err, strings.TrimSpace(stderr))
	}
	var raw struct {
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("gh pr view --json labels: decode json: %w", err)
	}
	labels := make([]string, 0, len(raw.Labels))
	for _, l := range raw.Labels {
		labels = append(labels, l.Name)
	}
	return labels, nil
}

// RemovePRLabel runs `gh pr edit <number> --remove-label <label>
// --repo <owner>/<repo>`.
func (c *GitHubProvider) RemovePRLabel(ctx context.Context, owner, repo string, number int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "gh",
		"pr", "edit", fmt.Sprintf("%d", number),
		"--repo", owner+"/"+repo,
		"--remove-label", label,
	)
	if err != nil {
		return fmt.Errorf("gh pr edit --remove-label: %w: %s", err, stderr)
	}
	return nil
}

// decodeGitHubPRList decodes the JSON array `gh pr list --json
// number,url,state,headRefOid,baseRefName` returns and picks the
// freshest PR in it.
//
// gh lists the PRs of a head branch newest-first, so the first
// entry is the one a caller wants when the branch carries more than
// one PR. Returns (nil, nil) for an empty array — the common case
// when the branch has no PR in the queried state.
func decodeGitHubPRList(stdout string) (*PR, error) {
	out := strings.TrimSpace(stdout)
	if out == "" || out == "[]" {
		return nil, nil
	}
	var rows []struct {
		Number      int    `json:"number"`
		URL         string `json:"url"`
		State       string `json:"state"`
		HeadRefOid  string `json:"headRefOid"`
		BaseRefName string `json:"baseRefName"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, fmt.Errorf("gh pr list: decode json: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	state := strings.ToLower(row.State)
	if state == "" {
		state = "open"
	}
	return &PR{
		Number:  row.Number,
		URL:     row.URL,
		State:   state,
		HeadSHA: row.HeadRefOid,
		Base:    row.BaseRefName,
	}, nil
}

// GetPRMergeState runs `gh pr view <number> --json
// number,url,state,mergeable,mergeStateStatus,baseRefName,headRefName
// --repo <owner>/<repo>` and reads the merge state GitHub computed
// for the pull request.
//
// gh asks GitHub's GraphQL API for the mergeability; the answer
// arrives asynchronously, so a pull request whose state was never
// computed reads mergeable=UNKNOWN / mergeStateStatus=UNKNOWN. That
// is reported as PRMergeUnknown — the caller waits, the provider
// does not.
func (c *GitHubProvider) GetPRMergeState(ctx context.Context, owner, repo string, number int) (*PRMergeState, error) {
	args := []string{
		"pr", "view", strconv.Itoa(number),
		"--json", "number,url,state,mergeable,mergeStateStatus,baseRefName,headRefName",
		"--repo", owner + "/" + repo,
	}
	stdout, stderr, err := c.runner().Run(ctx, "gh", args...)
	if err != nil {
		if isGHPRNotFound(stderr) {
			return nil, fmt.Errorf("%w: PR #%d in %s/%s", ErrPRNotFound, number, owner, repo)
		}
		return nil, wrapPRMergeStateError(err, stderr, "gh")
	}
	var raw struct {
		Number           int    `json:"number"`
		URL              string `json:"url"`
		State            string `json:"state"`
		Mergeable        string `json:"mergeable"`
		MergeStateStatus string `json:"mergeStateStatus"`
		BaseRefName      string `json:"baseRefName"`
		HeadRefName      string `json:"headRefName"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("gh pr view %d: decode json: %w", number, err)
	}
	// The card shows the platform's own word. GitHub splits the
	// judgement over two fields, so the state status is the word
	// that names it; the mergeability is the fallback for a pull
	// request whose state status GitHub left empty.
	word := strings.TrimSpace(raw.MergeStateStatus)
	if word == "" {
		word = strings.TrimSpace(raw.Mergeable)
	}
	// The number the caller asked for is the authoritative one: a
	// response that leaves it out still describes the pull request
	// that was asked about.
	if raw.Number == 0 {
		raw.Number = number
	}
	return &PRMergeState{
		Number:  raw.Number,
		URL:     raw.URL,
		Head:    raw.HeadRefName,
		Base:    raw.BaseRefName,
		State:   prStateOrOpen(raw.State),
		Verdict: ghMergeVerdict(raw.Mergeable, raw.MergeStateStatus),
		Raw:     word,
	}, nil
}

// ghMergeVerdict maps GitHub's own merge words to the
// platform-neutral verdict.
//
// The order matters: a pull request that is both dirty and behind
// reports the conflict (that is what blocks the merge), and one the
// platform has not computed yet reports unknown (that is what the
// caller waits for) before either.
//
// UNSTABLE and HAS_HOOKS are mergeable, not blocked: GitHub reports
// them next to mergeable=MERGEABLE, and both name a condition that
// does not gate the merge — a check that did not pass, a workflow
// still running on the head branch. A pull request the platform
// itself refuses carries mergeable=CONFLICTING or a state status of
// BLOCKED, and lands in the blocked branch below.
func ghMergeVerdict(mergeable, mergeStateStatus string) PRMergeVerdict {
	m := strings.ToUpper(strings.TrimSpace(mergeable))
	s := strings.ToUpper(strings.TrimSpace(mergeStateStatus))
	switch {
	case m == "CONFLICTING" || s == "DIRTY":
		return PRMergeConflicting
	case m == "UNKNOWN" || s == "UNKNOWN":
		return PRMergeUnknown
	case s == "BEHIND":
		return PRMergeBehind
	case m == "MERGEABLE" && (s == "CLEAN" || s == "UNSTABLE" || s == "HAS_HOOKS" || s == ""):
		return PRMergeMergeable
	default:
		// BLOCKED, DRAFT — and any word this build
		// does not know: the platform stands in the way, and an
		// unknown word is no reason to call the pull request
		// mergeable.
		return PRMergeBlocked
	}
}

// isGHPRNotFound reports whether gh's stderr says the pull request
// does not exist. gh reports a missing pull request as a GraphQL
// resolution failure; a 404 shows up on GitHub Enterprise hosts
// that answer the REST route instead.
func isGHPRNotFound(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, s := range []string{
		"could not resolve to a pullrequest",
		"no pull requests found",
	} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return hasHTTPStatus(stderr, http.StatusNotFound)
}

// GitLabProvider wraps the `glab` CLI. Same auth delegation as gh.
// host is set by Detect / NewProvider; version is populated from
// /api/v4/version probe when Detect's Stage B succeeds.
type GitLabProvider struct {
	Runner CLIRunner

	// CLIDir is the working directory spawned gh/glab processes
	// should run in. See GitHubProvider.CLIDir for the rationale.
	CLIDir string

	host    string
	version string
}

// FindOpenPRForBranch runs `glab mr list --source-branch <head>
// --output json --repo <owner>/<repo>` and returns the first
// matching MR. Returns (nil, nil) on empty list — the common
// case when the branch has never had an MR opened.
//
// glab mr list's default state is "open" (regression: prior
// versions of this code passed `--state opened`, which started
// erroring with "Unknown flag: --state" on glab 1.36+ — the
// `--state` flag was removed from glab mr list in favour of
// dedicated boolean flags --closed/--merged/--draft; the default
// behaviour is exactly what we want, so we omit the flag
// entirely. See https://docs.gitlab.com/cli/mr/list/).
//
// Error contract: known failure modes (CLI not installed) are
// translated to ErrCLINotInstalled; everything else is wrapped
// verbatim. Stale-upstream doesn't apply to a list call (glab
// returns empty list, not an error, when the source branch
// doesn't exist), so it has no special handling here.
func (c *GitLabProvider) FindOpenPRForBranch(ctx context.Context, owner, repo, head string) (*PR, error) {
	args := []string{
		"mr", "list",
		"--source-branch", head,
		"--output", "json",
		"--repo", owner + "/" + repo,
	}
	stdout, stderr, err := c.runner().Run(ctx, "glab", args...)
	if err != nil {
		return nil, wrapListPRError(err, stderr, "glab")
	}
	return decodeGitLabMRList(stdout)
}

// GetPR runs `glab mr list --source-branch <head> --output json
// --repo <owner>/<repo>` and returns the first matching MR.
//
// glab's --output json shape: array of objects with `iid`,
// `web_url`, `state` (lowercase: "opened" / "closed" / "merged").
// "opened" is GitLab's term for the equivalent of GitHub's "open".
//
// Regression: prior versions passed `--state opened` here too.
// glab 1.36+ removed `--state` from `mr list` (default is open;
// dedicated flags --closed/--merged/--draft cover the others) and
// returned `Unknown flag: --state`. The fix is the same as
// FindOpenPRForBranch: drop the flag entirely.
//
// Returns (nil, nil) when no MR matches the head branch — same
// fail-soft contract as GitHubProvider.GetPR.
func (c *GitLabProvider) GetPR(ctx context.Context, owner, repo, head string) (*PR, error) {
	args := []string{
		"mr", "list",
		"--source-branch", head,
		"--output", "json",
		"--repo", owner + "/" + repo,
	}
	stdout, stderr, err := c.runner().Run(ctx, "glab", args...)
	if err != nil {
		return nil, fmt.Errorf("glab mr list --source-branch %s: %w: %s", head, err, strings.TrimSpace(stderr))
	}
	return decodeGitLabMRList(stdout)
}

// FindPRForBranch runs `glab api "projects/<owner%2Frepo>/
// merge_requests?source_branch=<branch>&state=all"` and returns
// the freshest MR of the branch, whatever its state.
//
// The API is used instead of `glab mr list` because the CLI lost
// its `--state` flag in 1.36 and the replacement flags
// (--closed / --merged / --draft) do not spell "every state". The
// REST endpoint has always taken `state=all`.
//
// The branch is query-escaped: a branch name carries a slash
// ("fix/42-test"), which would otherwise split the query string.
//
// The API answers an empty JSON array when the branch never had an
// MR — that is (nil, nil), not an error.
func (c *GitLabProvider) FindPRForBranch(ctx context.Context, owner, repo, head string) (*PR, error) {
	projectPath := url.PathEscape(owner + "/" + repo)
	path := fmt.Sprintf("projects/%s/merge_requests?source_branch=%s&state=all",
		projectPath, url.QueryEscape(head))
	stdout, stderr, err := c.runner().Run(ctx, "glab", "api", path)
	if err != nil {
		return nil, fmt.Errorf("glab api merge requests: %v: %s", err, strings.TrimSpace(stderr))
	}
	return decodeGitLabMRList(stdout)
}

// ListPRLabels runs `glab api "projects/<owner%2Frepo>/
// merge_requests/<iid>"` and returns the names of the labels the
// merge request carries.
func (c *GitLabProvider) ListPRLabels(ctx context.Context, owner, repo string, number int) ([]string, error) {
	projectPath := url.PathEscape(owner + "/" + repo)
	path := fmt.Sprintf("projects/%s/merge_requests/%d", projectPath, number)
	stdout, stderr, err := c.runner().Run(ctx, "glab", "api", path)
	if err != nil {
		return nil, fmt.Errorf("glab api merge request %d: %w: %s", number, err, strings.TrimSpace(stderr))
	}
	var raw struct {
		Labels []string `json:"labels"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("glab api merge request %d: decode json: %w", number, err)
	}
	return raw.Labels, nil
}

// RemovePRLabel runs `glab mr update <number> --unlabel <label>
// --repo <owner>/<repo>`.
func (c *GitLabProvider) RemovePRLabel(ctx context.Context, owner, repo string, number int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "glab",
		"mr", "update", fmt.Sprintf("%d", number),
		"--repo", owner+"/"+repo,
		"--unlabel", label,
	)
	if err != nil {
		return fmt.Errorf("glab mr update --unlabel: %w: %s", err, stderr)
	}
	return nil
}

// decodeGitLabMRList decodes the JSON array of merge requests
// `glab` reports and picks the freshest one in it.
//
// GitLab lists the merge requests of a branch newest-first, so the
// first entry is the one a caller wants when the branch carries
// more than one MR. Returns (nil, nil) for an empty array — the
// common case when the branch has no MR in the queried state.
//
// `sha` is the merge request's head commit and `target_branch` the
// branch it merges into — both REST fields, so a caller can prove
// a merge landed in the default branch and that the local tip is
// the commit the platform merged. `glab mr list --output json` is
// the same decoder's other caller and may omit them; empty fields
// simply mean "the platform answer did not carry one".
func decodeGitLabMRList(stdout string) (*PR, error) {
	out := strings.TrimSpace(stdout)
	if out == "" || out == "[]" {
		return nil, nil
	}
	var rows []struct {
		IID          int    `json:"iid"`
		WebURL       string `json:"web_url"`
		State        string `json:"state"`
		SHA          string `json:"sha"`
		TargetBranch string `json:"target_branch"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, fmt.Errorf("glab merge requests: decode json: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	state := strings.ToLower(row.State)
	if state == "" {
		state = "open"
	}
	// glab reports "opened" not "open" — normalise to the
	// convention the PR.State comment documents ("open") so
	// downstream consumers don't have to know the platform.
	if state == "opened" {
		state = "open"
	}
	return &PR{
		Number:  row.IID,
		URL:     row.WebURL,
		State:   state,
		HeadSHA: row.SHA,
		Base:    row.TargetBranch,
	}, nil
}

// GetPRMergeState runs `glab api
// "projects/<owner%2Frepo>/merge_requests/<iid>"` and reads the merge
// state GitLab computed for the merge request.
//
// GitLab reports the judgement in `detailed_merge_status` since
// 15.6; older instances only have the legacy `merge_status`. The
// legacy word is read as the fallback, never as a second opinion:
// a detailed status that is present wins.
//
// GitLab computes the state asynchronously too — the window before
// the computation finishes reads "checking", which is reported as
// PRMergeUnknown.
func (c *GitLabProvider) GetPRMergeState(ctx context.Context, owner, repo string, number int) (*PRMergeState, error) {
	projectPath := url.PathEscape(owner + "/" + repo)
	path := fmt.Sprintf("projects/%s/merge_requests/%d", projectPath, number)
	stdout, stderr, err := c.runner().Run(ctx, "glab", "api", path)
	if err != nil {
		if hasHTTPStatus(stderr, http.StatusNotFound) {
			return nil, fmt.Errorf("%w: PR #%d in %s/%s", ErrPRNotFound, number, owner, repo)
		}
		return nil, wrapPRMergeStateError(err, stderr, "glab")
	}
	var raw struct {
		IID                 int    `json:"iid"`
		WebURL              string `json:"web_url"`
		State               string `json:"state"`
		SourceBranch        string `json:"source_branch"`
		TargetBranch        string `json:"target_branch"`
		MergeStatus         string `json:"merge_status"`
		DetailedMergeStatus string `json:"detailed_merge_status"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("glab api %s: decode json: %w", path, err)
	}
	word := strings.TrimSpace(raw.DetailedMergeStatus)
	if word == "" {
		word = strings.TrimSpace(raw.MergeStatus)
	}
	// The number the caller asked for is the authoritative one: a
	// response that leaves it out still describes the merge request
	// that was asked about.
	if raw.IID == 0 {
		raw.IID = number
	}
	return &PRMergeState{
		Number:  raw.IID,
		URL:     raw.WebURL,
		Head:    raw.SourceBranch,
		Base:    raw.TargetBranch,
		State:   prStateOrOpen(raw.State),
		Verdict: gitlabMergeVerdict(raw.DetailedMergeStatus, raw.MergeStatus),
		Raw:     word,
	}, nil
}

// gitlabMergeVerdict maps GitLab's own merge words to the
// platform-neutral verdict.
//
// The detailed status wins over the legacy one; the legacy word is
// the fallback for an instance that predates the detailed status.
// Both vocabularies land in the same table:
//
//	conflicts / cannot_be_merged          → conflicting
//	checking / unchecked / cannot_be_merged_recheck → unknown
//	need_rebase / diverged_commits         → behind
//	mergeable / can_be_merged / ci_still_running → mergeable
//	not_approved / ci_must_pass / draft_status / unknown word → blocked
//
// ci_still_running names a pipeline that is still running. GitLab
// reports ci_must_pass when a required pipeline holds the merge
// back, so a running pipeline is not what blocks it.
func gitlabMergeVerdict(detailed, legacy string) PRMergeVerdict {
	word := strings.ToLower(strings.TrimSpace(detailed))
	if word == "" {
		word = strings.ToLower(strings.TrimSpace(legacy))
	}
	switch word {
	case "conflicts", "cannot_be_merged":
		return PRMergeConflicting
	case "checking", "unchecked", "cannot_be_merged_recheck":
		return PRMergeUnknown
	case "need_rebase", "diverged_commits":
		return PRMergeBehind
	case "mergeable", "can_be_merged", "ci_still_running":
		return PRMergeMergeable
	default:
		// not_approved, ci_must_pass, draft_status — and any word
		// this build does not know: GitLab stands in the way, and
		// an unknown word is no reason to call the merge request
		// mergeable.
		return PRMergeBlocked
	}
}

// Kind implements GitProvider.
func (c *GitLabProvider) Kind() ProviderKind { return ProviderGitLab }

// Host implements GitProvider.
func (c *GitLabProvider) Host() string { return c.host }

// Version implements GitProvider. Returns the server-reported
// version (e.g. "16.5.0") when Detect's Stage B probe succeeded;
// "" when Stage A short-circuited (github.com / gitlab.com) or
// when the probe failed.
func (c *GitLabProvider) Version() string { return c.version }

func (c *GitLabProvider) runner() CLIRunner {
	if c.Runner != nil {
		return c.Runner
	}
	return ExecCLIRunner{Dir: c.CLIDir}
}

// GetIssue runs `glab issue view <id> --output json`. Older glab
// versions emit a different shape; we accept either.
func (c *GitLabProvider) GetIssue(ctx context.Context, owner, repo string, id int) (*Issue, error) {
	repoRef := owner + "/" + repo
	if c.host != "" {
		repoRef = "https://" + c.host + "/" + repoRef
	}
	args := []string{
		"issue", "view", fmt.Sprintf("%d", id),
		"--repo", repoRef,
		"--output", "json",
	}
	stdout, stderr, err := c.runner().Run(ctx, "glab", args...)
	if err != nil {
		if strings.Contains(stderr, "404 Not Found") ||
			strings.Contains(stderr, "not found") {
			return nil, fmt.Errorf("%w: %s", ErrIssueNotFound, stderr)
		}
		return nil, fmt.Errorf("glab issue view: %v: %s", err, stderr)
	}
	var raw struct {
		IID    int      `json:"iid"`
		Title  string   `json:"title"`
		Body   string   `json:"description"`
		State  string   `json:"state"`
		Labels []string `json:"labels"`
		WebURL string   `json:"web_url"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("glab issue view: decode json: %w", err)
	}
	return &Issue{
		ID:          raw.IID,
		Title:       raw.Title,
		Body:        raw.Body,
		State:       strings.ToLower(raw.State),
		Labels:      raw.Labels,
		URL:         raw.WebURL,
		Attachments: c.attachmentsFromBody(raw.Body),
	}, nil
}

func (c *GitLabProvider) UpdateIssue(ctx context.Context, owner, repo string, id int, title, body string) error {
	if err := validateGitLabIssueBody(body); err != nil {
		return err
	}
	path := fmt.Sprintf("projects/%s/issues/%d", url.PathEscape(owner+"/"+repo), id)
	data, err := json.Marshal(gitlabIssueFields{Title: title, Description: body})
	if err != nil {
		return err
	}
	return updateIssueFields(ctx, c.runner(), "glab", c.host, "PUT", path, data)
}

// gitLabQuickActionLine matches a line that GitLab would read as a
// quick action — a slash command at the start of a line.
var gitLabQuickActionLine = regexp.MustCompile(`(?m)^/[A-Za-z][A-Za-z0-9_-]*(?:[ \t]|$)`)

// validateGitLabIssueBody refuses a body the platform would act on
// instead of display. GitLab runs the slash commands in a
// description, so a body that starts a line with one would trigger
// it. Code blocks are exempt: a command shown in a block is not a
// command.
func validateGitLabIssueBody(body string) error {
	if gitLabQuickActionLine.MatchString(stripFencedCode(body)) {
		return errors.New("GitLab description contains a possible quick action; put literal slash commands in a code block")
	}
	return nil
}

// stripFencedCode removes the fenced code blocks of a Markdown
// body, so a command shown in one is not read as a command.
func stripFencedCode(body string) string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	inFence := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// CloseIssue closes the issue.
//
// GitHub records the close without a reason: what the issue was
// replaced by is recorded by the relation between the issues and by
// the body of the issue that replaces it.
func (c *GitHubProvider) CloseIssue(ctx context.Context, owner, repo string, id int) error {
	path := fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, id)
	args := []string{"api", "--method", "PATCH", path, "-f", "state=closed"}
	if c.host != "" {
		args = append(args, "--hostname", c.host)
	}
	_, stderr, err := c.runner().Run(ctx, "gh", args...)
	if err != nil {
		if hasHTTPStatus(stderr, http.StatusNotFound) {
			return fmt.Errorf("%w: gh api %s: %s", ErrIssueNotFound, path, strings.TrimSpace(stderr))
		}
		return fmt.Errorf("gh api close issue: %v: %s", err, stderr)
	}
	return nil
}

// CloseIssue closes the issue.
func (c *GitLabProvider) CloseIssue(ctx context.Context, owner, repo string, id int) error {
	path := fmt.Sprintf("projects/%s/issues/%d", url.PathEscape(owner+"/"+repo), id)
	args := []string{"api", "--method", "PUT", path, "-f", "state_event=close"}
	if c.host != "" {
		args = append(args, "--hostname", c.host)
	}
	_, stderr, err := c.runner().Run(ctx, "glab", args...)
	if err != nil {
		if hasHTTPStatus(stderr, http.StatusNotFound) {
			return fmt.Errorf("%w: glab api %s: %s", ErrIssueNotFound, path, strings.TrimSpace(stderr))
		}
		return fmt.Errorf("glab api close issue: %v: %s", err, stderr)
	}
	return nil
}

// ListIssues runs `glab api "projects/<owner%2Frepo>/issues?state=opened&per_page=100&order_by=created_at&sort=asc"`
// and decodes the open issues, oldest first.
//
// GitLab names the ordering field `created_at` — `created` is
// rejected with "order_by does not have a valid value".
//
// The page is the oldest 100 open issues. Anything older than that
// is outside the window and is not considered.
func (c *GitLabProvider) ListIssues(ctx context.Context, owner, repo string) ([]*Issue, error) {
	projectPath := url.PathEscape(owner + "/" + repo)
	path := fmt.Sprintf("projects/%s/issues?state=opened&per_page=%d&order_by=created_at&sort=asc",
		projectPath, listIssuesPerPage)
	stdout, stderr, err := c.runner().Run(ctx, "glab", "api", path)
	if err != nil {
		return nil, fmt.Errorf("glab api issues: %v: %s", err, stderr)
	}
	var raw []gitlabIssueJSON
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("glab api issues: decode json: %w", err)
	}
	out := make([]*Issue, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.toIssue())
	}
	return out, nil
}

// ListBlockedBy runs `glab api "projects/<owner%2Frepo>/issues/<iid>/links"`
// and decodes the issues that block the given one.
//
// GitLab's issue-links API is the only REST route to an issue's
// relations: there is no `issues/:iid/blocked_by` endpoint. The
// list carries every linked issue in both directions, each with
// the link type that says how it relates to the requested issue.
//
// Blocking relations need Premium: on Free and CE no blocking
// link can exist, so the list holds none and the platform has no
// dependency to honour. When the endpoint itself is unavailable
// the call reports ErrRelationsUnsupported.
func (c *GitLabProvider) ListBlockedBy(ctx context.Context, owner, repo string, id int) ([]*Issue, error) {
	projectPath := url.PathEscape(owner + "/" + repo)
	path := fmt.Sprintf("projects/%s/issues/%d/links", projectPath, id)
	stdout, stderr, err := c.runner().Run(ctx, "glab", "api", path)
	if err != nil {
		if hasHTTPStatus(stderr, http.StatusForbidden) || hasHTTPStatus(stderr, http.StatusNotFound) {
			return nil, fmt.Errorf("%w: glab api %s: %s", ErrRelationsUnsupported, path, strings.TrimSpace(stderr))
		}
		return nil, fmt.Errorf("glab api links: %v: %s", err, stderr)
	}
	return decodeGitLabBlockers(stdout)
}

// AddBlockedBy makes the issue `id` blocked by `blocker`.
//
// GitLab records a link from the source issue's side: the issue
// the request path names is the source, and `link_type=blocks` says
// the source blocks the target. So the request goes to the
// blocker's links endpoint and names the dependent as the target.
//
//	glab api --method POST projects/<owner%2Frepo>/issues/<blocker>/links
//	    -f target_project_id=<owner>/<repo> -f target_issue_iid=<dependent> -f link_type=blocks
//
// Blocking links are a Premium feature: Free / CE answer 403, and
// an older platform that does not know the relation type answers
// 400 — both mean "this platform has no issue relations", not
// "the write failed".
func (c *GitLabProvider) AddBlockedBy(ctx context.Context, owner, repo string, id, blocker int) error {
	path := fmt.Sprintf("projects/%s/issues/%d/links", url.PathEscape(owner+"/"+repo), blocker)
	_, stderr, err := c.runner().Run(ctx, "glab", "api", "--method", "POST", path,
		"-f", "target_project_id="+owner+"/"+repo,
		"-f", fmt.Sprintf("target_issue_iid=%d", id),
		"-f", "link_type="+gitlabLinkBlocks,
	)
	if err != nil {
		if gitlabRelationsUnsupported(stderr) {
			return fmt.Errorf("%w: glab api %s: %s", ErrRelationsUnsupported, path, strings.TrimSpace(stderr))
		}
		return fmt.Errorf("glab api links: %v: %s", err, stderr)
	}
	return nil
}

// gitlabRelationsUnsupported reports whether GitLab's answer to a
// link write means "this platform has no issue relations" rather
// than "the write failed".
//
// A 403 is the license gate on blocking links — unless it says the
// user may not link the two issues, which is a permission problem:
// the platform has relations, this account may not use them. A 400
// that names `link_type` is the platform refusing the relation type
// — the same thing said differently.
//
// The message is what tells the two 403s apart; if GitLab words it
// differently, the 403 falls back to "unsupported", which is what
// it was before.
func gitlabRelationsUnsupported(stderr string) bool {
	if strings.Contains(stderr, "must be a member of the project") {
		return false
	}
	if hasHTTPStatus(stderr, http.StatusForbidden) {
		return true
	}
	return hasHTTPStatus(stderr, http.StatusBadRequest) && strings.Contains(stderr, "link_type")
}

// decodeGitLabBlockers turns the issue-links response into the
// blockers of the requested issue.
//
// The response is a flat array of the linked issues — each one
// carries its own fields plus the `link_type` that says how it
// relates to the requested issue. GitLab reports that type from
// the requested issue's point of view: "is_blocked_by" means the
// linked issue blocks the requested one, "blocks" means the
// requested one blocks it. The blockers are therefore the entries
// whose type is "is_blocked_by".
func decodeGitLabBlockers(stdout string) ([]*Issue, error) {
	var links []gitlabIssueJSON
	if err := json.Unmarshal([]byte(stdout), &links); err != nil {
		return nil, fmt.Errorf("glab api links: decode json: %w", err)
	}
	out := make([]*Issue, 0, len(links))
	for _, l := range links {
		if l.LinkType != gitlabLinkIsBlockedBy {
			continue
		}
		out = append(out, l.toIssue())
	}
	return out, nil
}

// CreateIssue runs `glab api --method POST projects/<owner/repo>/issues
// -f title=<title> -F description=@<tmp>`. `glab issue create` has
// no body-from-file flag, while `glab api` reads `@<path>` field
// values from disk and returns the created issue as JSON.
func (c *GitLabProvider) CreateIssue(ctx context.Context, owner, repo, title, body string) (*Issue, error) {
	if err := validateGitLabIssueBody(body); err != nil {
		return nil, err
	}
	bodyFile, err := writeIssueBodyFile(body)
	if err != nil {
		return nil, err
	}
	defer os.Remove(bodyFile)

	stdout, stderr, err := c.runner().Run(ctx, "glab",
		"api",
		"--method", "POST",
		"projects/"+url.PathEscape(owner+"/"+repo)+"/issues",
		"-f", "title="+title,
		"-F", "description=@"+bodyFile,
	)
	if err != nil {
		return nil, wrapCreateIssueError(err, stderr, "glab")
	}
	var raw struct {
		IID    int    `json:"iid"`
		WebURL string `json:"web_url"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return nil, fmt.Errorf("glab api create issue: decode json: %w", err)
	}
	if raw.IID <= 0 {
		return nil, fmt.Errorf("glab api create issue: response has no iid: %s", strings.TrimSpace(stdout))
	}
	state := strings.ToLower(raw.State)
	if state == "" || state == "opened" {
		state = "open"
	}
	return &Issue{ID: raw.IID, Title: title, Body: body, State: state, URL: raw.WebURL}, nil
}

// attachmentsFromBody extracts download candidates from the
// GitLab issue body.
//
// TODO: switch to native `glab api /projects/:id/issues/:iid`
// attachment_links once the API response shape is confirmed. The
// native path would return richer metadata (uploaded-at, uploader,
// byte size, content-type from GitLab's own MIME sniffing) that
// body parsing can't reconstruct; the body-parsing v1 is here so
// GitLab users get attachment support immediately without waiting
// for the API probe + response-shape work.
//
// v1 reuses the same attachmentsFromMarkdownBody helper as the
// GitHub provider — body markdown is the same convention. Per-
// provider divergence (URL allowlist for `/uploads/...` host,
// filename sanitization rules) lives here when it lands; until
// then this is a thin seam.
//
// Returns nil when the body has no link candidates.
func (c *GitLabProvider) attachmentsFromBody(body string) []IssueAttachment {
	return attachmentsFromMarkdownBody(body)
}

// AddIssueLabel runs `glab issue update <id> --label <label> --repo ...`.
// The label must already exist in the repository's catalog; use
// CreateLabel first if uncertain.
func (c *GitLabProvider) AddIssueLabel(ctx context.Context, owner, repo string, id int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "glab",
		"issue", "update", fmt.Sprintf("%d", id),
		"--repo", owner+"/"+repo,
		"--label", label,
	)
	if err != nil {
		return fmt.Errorf("glab issue update --label: %v: %s", err, stderr)
	}
	return nil
}

// RemoveIssueLabel runs `glab issue update <id> --unlabel <label> --repo ...`.
func (c *GitLabProvider) RemoveIssueLabel(ctx context.Context, owner, repo string, id int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "glab",
		"issue", "update", fmt.Sprintf("%d", id),
		"--repo", owner+"/"+repo,
		"--unlabel", label,
	)
	if err != nil {
		return fmt.Errorf("glab issue update --unlabel: %v: %s", err, stderr)
	}
	return nil
}

// AddPRLabel runs `glab mr update <number> --label <label> --repo ...`.
// The label must already exist in the project catalog — the catalog
// is shared with issues, so ensureRepoLabels covers it.
func (c *GitLabProvider) AddPRLabel(ctx context.Context, owner, repo string, number int, label string) error {
	_, stderr, err := c.runner().Run(ctx, "glab",
		"mr", "update", strconv.Itoa(number),
		"--label", label,
		"--repo", owner+"/"+repo,
	)
	if err != nil {
		return fmt.Errorf("glab mr update --label: %v: %s", err, stderr)
	}
	return nil
}

// CreateLabel runs `glab api --method POST projects/<owner/repo>/labels
// -f name=<name> -f color=<color> -f description=<description>`
// (color passed through verbatim, including the leading '#').
// Uses `glab api` rather than `glab label create` because the
// latter strips the leading '#' from --color before posting;
// GitLab's REST API rejects the bare hex with 400 "must be a
// valid color code". `glab api` is a generic caller that
// preserves the field value verbatim.
//
// `glab api` echoes the GitLab response body to stderr on a
// 4xx/5xx. A duplicate label produces the 409 envelope
// `{"message":"Label already exists"}`, which contains the
// substring "already exists" — the call returns nil. Other
// stderr is wrapped verbatim with a "glab api create label:"
// prefix.
func (c *GitLabProvider) CreateLabel(ctx context.Context, owner, repo, name, color, description string) error {
	projectPath := url.PathEscape(owner + "/" + repo)
	args := []string{
		"api",
		"--method", "POST",
		"projects/" + projectPath + "/labels",
		"-f", "name=" + name,
		"-f", "color=" + color,
		"-f", "description=" + description,
	}
	_, stderr, err := c.runner().Run(ctx, "glab", args...)
	if err == nil {
		return nil
	}
	if strings.Contains(stderr, "already exists") {
		return nil
	}
	return fmt.Errorf("glab api create label: %v: %s", err, strings.TrimSpace(stderr))
}

// ListLabels runs `glab api "projects/<owner%2Frepo>/labels?per_page=100"`
// and returns the label names the project's label catalog holds.
//
// The page carries the first 100 labels of the catalog. A project
// with more labels than that reports a label as missing even when
// it is present — the caller creates it, and CreateLabel treats
// "already exists" as success, so the catalog still ends up right.
func (c *GitLabProvider) ListLabels(ctx context.Context, owner, repo string) ([]string, error) {
	projectPath := url.PathEscape(owner + "/" + repo)
	path := fmt.Sprintf("projects/%s/labels?per_page=%d", projectPath, listLabelsPerPage)
	stdout, stderr, err := c.runner().Run(ctx, "glab", "api", path)
	if err != nil {
		return nil, fmt.Errorf("glab api labels: %v: %s", err, stderr)
	}
	return decodeLabelNames("glab", stdout)
}

// CreatePR runs `glab mr create --target-branch <base> --source-branch
// <head> --title <title> --description <body> --repo <owner>/<repo>`.
// (GitLab's term is "merge request", but the GitProvider method is
// named CreatePR for cross-platform UX consistency — see the
// interface doc.)
//
// glab ≥ 1.11 is required for the --repo flag with "owner/repo"
// form. Older versions use --target-project with the numeric
// project id; we don't try to bridge that gap in v1 (callers
// with older glab get a clear stderr from glab itself).
//
// glab prints the MR URL on stdout on success.
func (c *GitLabProvider) CreatePR(ctx context.Context, owner, repo, base, head, title, body string) (string, error) {
	args := []string{
		"mr", "create",
		"--target-branch", base,
		"--source-branch", head,
		"--title", title,
		"--description", body,
		"--repo", owner + "/" + repo,
	}
	stdout, stderr, err := c.runner().Run(ctx, "glab", args...)
	if err != nil {
		if classified := c.classifyCreatePRError(stderr); classified != nil {
			return "", classified
		}
		return "", wrapCreatePRError(err, stderr, "glab")
	}
	return strings.TrimSpace(stdout), nil
}

// glStaleUpstreamSubstrings are the glab-side fragments that
// mean "source branch missing on origin". glab's HTTP layer
// surfaces these directly in stderr / error message; substring
// match on stderr is the same stable channel used by the
// GitHub side.
//
// "Branch not found" matches glab's API 404 message; "Source
// branch does not exist" matches the validation error;
// "404 Not Found" matches the raw HTTP layer. The list is
// deliberately narrow — unknown stderr is propagated verbatim,
// NOT translated into ErrStaleUpstream.
//
// Lives next to GitLabProvider (not in the shared layer) so
// adding a third provider does not require editing this table.
var glStaleUpstreamSubstrings = []string{
	"Source branch does not exist",
	"Branch not found",
	"404 Not Found",
}

// classifyCreatePRError translates known glab CreatePR stderr
// fragments into typed sentinel errors. Returns nil for stderr
// that does not match any known pattern — the caller falls
// back to wrapCreatePRError.
//
// GitLab does not currently surface a "base == head" error
// (glab generally accepts empty diffs and lets the user fix
// it pre-merge). The ErrNoCommitsBetween path is GitHub-only;
// add a glNoCommitsBetweenSubstrings slice here if GitLab ever
// surfaces an analogous message.
func (c *GitLabProvider) classifyCreatePRError(stderr string) error {
	trimmed := strings.TrimSpace(stderr)
	for _, s := range glStaleUpstreamSubstrings {
		if strings.Contains(trimmed, s) {
			return fmt.Errorf("%w: %s", ErrStaleUpstream, trimmed)
		}
	}
	return nil
}
