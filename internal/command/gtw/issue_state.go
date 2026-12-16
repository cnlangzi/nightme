package gtw

// issue_state.go — the chat's issue state on disk.
//
// Two files carry the state of one chat, both keyed by the same hash
// of the chat id:
//
//	~/.nightme/issue-drafts/issue-<hash>/     the drafts the agent writes
//	~/.nightme/issue-edits/issue-<hash>.json  the issue a revision targets
//
// The key is derived from the chat id, so every lookup finds the same
// pair: there is no registry to keep in sync and no state in memory
// that a daemon restart would lose. The marker names the issue
// /gtw update -y writes to; it is written by /gtw plan -i and deleted
// when the revision is published or when a new plan replaces it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cnlangzi/nightme/internal/nightmedir"
	"github.com/cnlangzi/nightme/internal/pathutil"
)

// issueEditDirName is the per-user directory under $HOME/.nightme
// where the revision marker of a chat lives. It sits beside the
// draft directory, not inside it: the drafts are the agent's to
// write, the marker is nightme's own bookkeeping.
const issueEditDirName = "issue-edits"

// ErrNoIssueSelected is returned when a chat has no revision target
// — no /gtw plan -i has run for it.
var ErrNoIssueSelected = errors.New("gtw: no issue selected")

// issueStateKey is the per-chat key of the draft directory and of
// the revision marker. Chat IDs are hashed because channel IDs may
// contain characters that are not safe in file names.
func issueStateKey(chatID string) string {
	sum := sha256.Sum256([]byte(chatID))
	return hex.EncodeToString(sum[:8])
}

// issueEditMarkerPath is where the revision marker of a chat lives.
func issueEditMarkerPath(chatID string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home: %w", err)
	}
	name := "issue-" + issueStateKey(chatID) + ".json"
	return pathutil.Join(home, nightmedir.DirName, issueEditDirName, name), nil
}

// issueRepo names the repository an issue lives in.
type issueRepo struct {
	Kind  ProviderKind `json:"kind"`
	Host  string       `json:"host"`
	Owner string       `json:"owner"`
	Name  string       `json:"name"`
}

func (r issueRepo) issueRef(id int) string {
	return fmt.Sprintf("%s/%s/%s#%d", r.Host, r.Owner, r.Name, id)
}

// matches reports whether other names the same repository. The host
// is compared case-insensitively; the owner and the name are not, so
// a GitLab group and a GitHub user of the same name stay apart.
func (r issueRepo) matches(other issueRepo) bool {
	if r.Kind != other.Kind || !strings.EqualFold(r.Host, other.Host) {
		return false
	}
	if r.Kind == ProviderGitHub {
		return strings.EqualFold(r.Owner, other.Owner) && strings.EqualFold(r.Name, other.Name)
	}
	return r.Owner == other.Owner && r.Name == other.Name
}

// issueProvider resolves the git host of the chat's workspace: the
// provider and the repository it speaks for.
func issueProvider(ctx context.Context, cwd string, deps HandlerDeps) (GitProvider, issueRepo, error) {
	root, err := RepoRoot(ctx, cwd, deps.Git)
	if err != nil {
		return nil, issueRepo{}, errors.New("not in a git repository; run /cwd <inside a repo> first")
	}
	provider, owner, repo, err := resolveProvider(ctx, Context{RepoRoot: root, Worktree: cwd}, deps, cwd)
	if err != nil {
		return nil, issueRepo{}, err
	}
	return provider, issueRepo{
		Kind:  provider.Kind(),
		Host:  provider.Host(),
		Owner: owner,
		Name:  repo,
	}, nil
}

// markIssueDrafts records what the chat's current draft set is: a
// revision of the marked issue, or drafts for new issues. The target
// itself survives either way.
func markIssueDrafts(chatID string, drafts string) error {
	marker, err := readIssueEditMarker(chatID)
	if err != nil {
		return err
	}
	marker.Drafts = drafts
	return writeIssueEditMarker(chatID, marker)
}

// issueEditMarker is the revision target of a chat: the issue
// /gtw update -y writes to, the repository it lives in, and the
// agent session the discussion happened in.
//
// The marker carries no copy of the issue's title or body. The
// revision is written over whatever the issue holds when the user
// confirms it, so a stale marker cannot make the write land on the
// wrong issue — the repository is named here, and the number is
// checked against the repository the chat sits in.
type issueEditMarker struct {
	Repo issueRepo `json:"repo"`
	ID   int       `json:"id"`
	// ASID is the agent session the discussion ran in. The revision
	// is drafted by that same session, so the drafts the user
	// reviews come from the conversation that produced them.
	ASID string `json:"as_id"`
	// Drafts says what the chat's current draft set is. It is
	// "revision" when /gtw update drafted them for this issue, and
	// empty when they are drafts for new issues: the target
	// survives a new draft, but drafts of new issues must not
	// overwrite the issue the marker names.
	Drafts string `json:"drafts,omitempty"`
}

// DraftsRevision is the value the marker carries when the chat's
// drafts revise the issue it names.
const DraftsRevision = "revision"

// readIssueEditMarker reads the revision marker of a chat.
// ErrNoIssueSelected when the chat has none.
func readIssueEditMarker(chatID string) (*issueEditMarker, error) {
	path, err := issueEditMarkerPath(chatID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoIssueSelected
	}
	if err != nil {
		return nil, err
	}
	var m issueEditMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("read the issue marker: %w", err)
	}
	if m.ID <= 0 {
		return nil, fmt.Errorf("read the issue marker: it names no issue")
	}
	return &m, nil
}

// writeIssueEditMarker writes the revision marker of a chat. It
// replaces an earlier marker: a new plan supersedes the target the
// old one named.
func writeIssueEditMarker(chatID string, m *issueEditMarker) error {
	path, err := issueEditMarkerPath(chatID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// deleteIssueEditMarker removes the revision marker of a chat. A
// chat without a marker is not an error: the marker is gone either
// way.
func deleteIssueEditMarker(chatID string) error {
	path, err := issueEditMarkerPath(chatID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
