package gtw

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cnlangzi/nightme/internal/pathutil"
)

type closeWorktreeBackup struct {
	dir, worktree, gitDir string
	registration          os.FileInfo
	missingBefore         string
}

func removeCloseWorktree(ctx context.Context, c Context, git GitRunner) (restored bool, err error) {
	if runtime.GOOS != "windows" {
		return false, WorktreeRemove(ctx, c.RepoRoot, c.Worktree, false, git)
	}

	backup, err := saveCloseWorktree(ctx, c.Worktree, git)
	if err != nil {
		return false, fmt.Errorf("could not back up worktree state; removal not attempted: %w", err)
	}
	err = worktreeRemove(ctx, c.RepoRoot, c.Worktree, false, git, closeGitArgs()...)
	if backup == nil {
		return false, err
	}
	if err != nil {
		var restoreErr error
		restored, restoreErr = backup.restore(context.WithoutCancel(ctx), git)
		if restoreErr != nil {
			return false, errors.Join(err, fmt.Errorf("could not fully restore the worktree: %w; recovery files kept at %s", restoreErr, backup.dir))
		}
	}
	backup.discard()
	return restored, err
}

// Git may remove the checkout's state files and registration even if it
// cannot delete the directory. Store the snapshot outside Git's worktrees dir.
func saveCloseWorktree(ctx context.Context, worktree string, git GitRunner) (*closeWorktreeBackup, error) {
	gitLink, err := os.ReadFile(filepath.Join(worktree, ".git"))
	if errors.Is(err, fs.ErrNotExist) {
		// With no gitfile there is no linked-checkout state to back up.
		// Git still validates the target before removing it.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out, stderr, err := git.Run(ctx, worktree,
		closeGitArgs("rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")...)
	if err != nil {
		return nil, gitErr("locate worktree registration", err, stderr)
	}
	gitDir, commonDir, _ := strings.Cut(out, "\n")
	gitDir, commonDir = strings.TrimSpace(gitDir), strings.TrimSpace(commonDir)
	if !filepath.IsAbs(gitDir) || !filepath.IsAbs(commonDir) ||
		!pathutil.Equal(filepath.Dir(gitDir), filepath.Join(commonDir, "worktrees")) {
		return nil, fmt.Errorf("%s is not a linked Git worktree", worktree)
	}
	registration, err := os.Lstat(gitDir)
	if err != nil {
		return nil, err
	}
	if !registration.IsDir() {
		return nil, fmt.Errorf("registration at %s is not a directory", gitDir)
	}
	state, err := os.ReadFile(gtwYmlPath(worktree))
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(commonDir, "nightme-close-")
	if err != nil {
		return nil, err
	}
	backup := &closeWorktreeBackup{dir: dir, worktree: worktree, gitDir: gitDir, registration: registration}
	if err := backup.save(gitLink, state); err != nil {
		backup.discard()
		return nil, err
	}
	// A clean status can hide missing files marked assume-unchanged.
	backup.missingBefore, err = listMissingWorktreeFiles(ctx, worktree, git)
	if err != nil {
		backup.discard()
		return nil, err
	}
	return backup, nil
}

func (b *closeWorktreeBackup) save(gitLink, state []byte) error {
	if err := os.CopyFS(filepath.Join(b.dir, "registration"), os.DirFS(b.gitDir)); err != nil {
		return err
	}
	tree := filepath.Join(b.dir, "checkout")
	statePath := gtwYmlPath(tree)
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tree, ".git"), gitLink, 0o600); err != nil {
		return err
	}
	return os.WriteFile(statePath, state, 0o600)
}

func (b *closeWorktreeBackup) discard() {
	if err := os.RemoveAll(b.dir); err != nil {
		slog.Warn("gtw close: could not remove recovery backup", "path", b.dir, "err", err)
	}
}

func (b *closeWorktreeBackup) restore(ctx context.Context, git GitRunner) (bool, error) {
	tree := filepath.Join(b.dir, "checkout")
	link, err := os.ReadFile(filepath.Join(b.worktree, ".git"))
	if err == nil {
		saved, err := os.ReadFile(filepath.Join(tree, ".git"))
		if err != nil {
			return false, err
		}
		if !bytes.Equal(saved, link) {
			return false, fmt.Errorf("Git link at %s changed during removal", b.worktree)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	registration := filepath.Join(b.dir, "registration")
	var restored bool
	info, err := os.Lstat(b.gitDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(b.gitDir), 0o755); err != nil {
			return false, err
		}
		if err := os.Rename(registration, b.gitDir); err != nil {
			return false, err
		}
		restored = true
	case err != nil:
		return false, err
	case !os.SameFile(b.registration, info):
		return false, fmt.Errorf("registration at %s changed during removal", b.gitDir)
	default:
		var err error
		restored, err = restoreMissingCloseFiles(b.gitDir, registration)
		if err != nil {
			return false, err
		}
	}
	if err := os.MkdirAll(b.worktree, 0o755); err != nil {
		return false, err
	}
	checkoutRestored, err := restoreMissingCloseFiles(b.worktree, tree)
	if err != nil {
		return false, err
	}
	filesRestored, err := restoreDeletedWorktreeFiles(ctx, b.worktree, b.missingBefore, git)
	return restored || checkoutRestored || filesRestored, err
}

func restoreMissingCloseFiles(dst, src string) (bool, error) {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return false, err
	}
	defer root.Close()
	restored := false
	source := os.DirFS(src)
	err = fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		target := filepath.FromSlash(name)
		if entry.IsDir() {
			return root.MkdirAll(target, 0o755)
		}
		if _, err := root.Lstat(target); err == nil {
			return nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			link, err := os.Readlink(filepath.Join(src, target))
			if err != nil {
				return err
			}
			err = root.Symlink(link, target)
			restored = restored || err == nil
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		in, err := source.Open(name)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		if err := errors.Join(copyErr, out.Close()); err != nil {
			return errors.Join(err, root.Remove(target))
		}
		restored = true
		return nil
	})
	return restored, err
}

func listMissingWorktreeFiles(ctx context.Context, worktree string, git GitRunner) (string, error) {
	out, stderr, err := git.Run(ctx, worktree, closeGitArgs("ls-files", "--deleted", "-z")...)
	if err != nil {
		return "", gitErr("list missing tracked files", err, stderr)
	}
	return out, nil
}

func restoreDeletedWorktreeFiles(ctx context.Context, worktree, missingBefore string, git GitRunner) (bool, error) {
	missingAfter, err := listMissingWorktreeFiles(ctx, worktree, git)
	if err != nil || missingAfter == missingBefore {
		return false, err
	}
	var alreadyMissing map[string]bool
	if missingBefore != "" && missingAfter != "" {
		alreadyMissing = make(map[string]bool)
		for path := range strings.SplitSeq(missingBefore, "\x00") {
			alreadyMissing[path] = true
		}
	}
	args := closeGitArgs("checkout-index", "--")
	prefixLen := len(args)
	checkout := func() error {
		_, stderr, err := git.Run(ctx, worktree, args...)
		if err != nil {
			return gitErr("restore missing tracked files", err, stderr)
		}
		return nil
	}
	// Keep batches below the Windows command-line limit. checkout-index
	// refuses to overwrite files that reappear between the two commands.
	size := 0
	for path := range strings.SplitSeq(missingAfter, "\x00") {
		if path == "" || alreadyMissing[path] {
			continue
		}
		if size > 0 && size+len(path)+3 > 12*1024 {
			if err := checkout(); err != nil {
				return false, err
			}
			args, size = args[:prefixLen], 0
		}
		args = append(args, path)
		size += len(path) + 3
	}
	if len(args) > prefixLen {
		return true, checkout()
	}
	return false, nil
}
