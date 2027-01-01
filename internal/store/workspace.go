// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lariscus/dricket/internal/trace"
)

// Workspace is a user-owned ticket checkout. Unlike the private store, it
// can contain unique uncommitted work and is never cleaned implicitly.
type Workspace struct {
	dir                   string
	probe                 *Probe // repository facts shared with discovery
	beforeFinalResetCheck func() // deterministic race injection for adoption tests
}

// OpenWorkspace finds the enclosing Git working tree.
func OpenWorkspace(ctx context.Context, dir string) (*Workspace, error) {
	return OpenWorkspaceWith(ctx, NewProbe(), dir)
}

// OpenWorkspaceWith is OpenWorkspace that shares what it learns with the
// discovery of the same call through probe.
func OpenWorkspaceWith(ctx context.Context, probe *Probe, dir string) (*Workspace, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	top, _, err := probe.inspect(ctx, abs)
	if err != nil || top == "" {
		return nil, errors.New("not inside a git working tree")
	}
	return &Workspace{dir: filepath.Clean(top), probe: probe}, nil
}

// Dir returns the checkout root.
func (w *Workspace) Dir() string { return w.dir }

// RemoteBranch returns the checkout origin (or local directory) and branch.
func (w *Workspace) RemoteBranch(ctx context.Context) (string, string, error) {
	branch, err := w.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", "", errors.New("workspace is not on a local branch")
	}
	remote := w.dir
	if origin := w.probe.origin(ctx, w.dir); origin != "" {
		remote = origin
	}
	return remote, strings.TrimSpace(branch), nil
}

func (w *Workspace) git(ctx context.Context, args ...string) (string, error) {
	out, err := trace.CombinedOutput(w.command(ctx, args...))
	return string(out), err
}

func (w *Workspace) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.longpaths=true"}, args...)...) // #nosec G204 -- fixed executable, argument list, validated paths
	cmd.Dir = w.dir
	return cmd
}

// Sync fast-forwards a clean checkout and returns its branch; local stores
// already share the ref.
func (w *Workspace) Sync(ctx context.Context) (string, error) {
	paths, branch, err := w.status(ctx)
	if err != nil {
		return "", err
	}
	if len(paths) != 0 {
		return "", fmt.Errorf("ticket checkout has local changes (%s); commit or restore them first", strings.Join(paths, ", "))
	}
	if branch == "" {
		return "", errors.New("workspace is not on a local branch")
	}
	if err := checkRefName(ctx, branch); err != nil {
		return "", err
	}
	if w.probe.origin(ctx, w.dir) == "" {
		return branch, nil // local stores already share the ticket ref with the workspace
	}
	if _, err := w.git(ctx, "fetch", "--quiet", "origin", "refs/heads/"+branch); err != nil {
		return "", fmt.Errorf("fetch ticket branch: %w", err)
	}
	if _, err := w.git(ctx, "merge", "--ff-only", "--quiet", "FETCH_HEAD"); err != nil {
		return "", errors.New("ticket checkout cannot be fast-forwarded; local history was left unchanged")
	}
	return branch, nil
}

// Restore discards local working-tree changes to one path without fetching.
func (w *Workspace) Restore(ctx context.Context, path string) error {
	clean, err := safePath(path)
	if err != nil {
		return err
	}
	if _, err := w.git(ctx, "restore", "--worktree", "--", clean); err != nil {
		return fmt.Errorf("restore %s: %w", clean, err)
	}
	return nil
}

// ReadPair returns the committed base and current working-tree content.
func (w *Workspace) ReadPair(ctx context.Context, path string) (base, edited string, err error) {
	clean, err := safePath(path)
	if err != nil {
		return "", "", err
	}
	base, err = w.git(ctx, "show", "HEAD:"+clean)
	if err != nil {
		return "", "", fmt.Errorf("read committed ticket: %w", err)
	}
	content, err := os.ReadFile(filepath.Join(w.dir, filepath.FromSlash(clean))) // #nosec G304 -- validated in-repo path
	if err != nil {
		return "", "", err
	}
	return base, string(content), nil
}

// Adopt moves a checkout to an accepted commit after proving that the exact
// published file is still its only dirty path.
func (w *Workspace) Adopt(ctx context.Context, commit, path, expected string) error {
	clean, err := safePath(path)
	if err != nil {
		return err
	}
	content, err := os.ReadFile(filepath.Join(w.dir, filepath.FromSlash(clean))) // #nosec G304 -- validated in-repo path
	if err != nil {
		return err
	}
	if string(content) != expected {
		return errors.New("edited file changed while the commit was running")
	}
	branch, err := w.requireOnly(ctx, clean)
	if err != nil {
		return err
	}
	if branch == "" {
		return errors.New("workspace is not on a local branch")
	}
	historyRef := "refs/heads/" + branch
	local := w.probe.origin(ctx, w.dir) == ""
	if !local {
		if _, err := w.git(ctx, "fetch", "--quiet", "origin", historyRef); err != nil {
			return fmt.Errorf("fetch accepted commit: %w", err)
		}
		historyRef = "FETCH_HEAD"
	} else {
		release, busy, lockErr := lockGitRepository(ctx, w.dir)
		if lockErr != nil {
			return lockErr
		}
		if busy {
			return errors.New("local adoption is busy with another publication")
		}
		defer release()
	}
	if _, err := w.git(ctx, "merge-base", "--is-ancestor", commit, historyRef); err != nil {
		// A commit that is missing fails this check too; ask which it was.
		if _, err := w.git(ctx, "cat-file", "-e", commit+"^{commit}"); err != nil {
			return errors.New("accepted commit is not available in the store")
		}
		return errors.New("accepted commit is not in the ticket history")
	}
	if _, err := w.git(ctx, "merge-base", "--is-ancestor", "HEAD", commit); err != nil {
		return errors.New("ticket checkout has unpushed or divergent commits; local history was left unchanged")
	}
	if w.beforeFinalResetCheck != nil {
		w.beforeFinalResetCheck()
	}
	if local {
		if _, err := w.git(ctx, "merge-base", "--is-ancestor", commit, historyRef); err != nil {
			return errors.New("accepted commit is no longer in the ticket history")
		}
		head, err := w.git(ctx, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if strings.TrimSpace(head) != commit {
			return errors.New("a later local commit was accepted; checkout was left unchanged")
		}
	}
	content, err = os.ReadFile(filepath.Join(w.dir, filepath.FromSlash(clean))) // #nosec G304 -- validated in-repo path
	if err != nil {
		return err
	}
	if string(content) != expected {
		return errors.New("edited file changed while the commit was running")
	}
	if _, err := w.requireOnly(ctx, clean); err != nil {
		return err
	}
	if _, err := w.git(ctx, "reset", "--hard", "--quiet", commit); err != nil {
		return fmt.Errorf("adopt accepted commit: %w", err)
	}
	return nil
}

// requireOnly proves that allowed is the only dirty path and returns the
// branch of the checkout.
func (w *Workspace) requireOnly(ctx context.Context, allowed string) (string, error) {
	paths, branch, err := w.status(ctx)
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		if path != allowed {
			return "", errors.New("ticket checkout has changes outside the committed ticket")
		}
	}
	return branch, nil
}

func (w *Workspace) dirtyPaths(ctx context.Context) ([]string, error) {
	paths, _, err := w.status(ctx)
	return paths, err
}

// status returns the dirty paths and the local branch HEAD is on, "" when it
// is on none, from one look at the checkout.
func (w *Workspace) status(ctx context.Context) ([]string, string, error) {
	cmd := w.command(ctx, "status", "--porcelain=v2", "--branch", "--no-ahead-behind", "-z", "--untracked-files=all")
	var out, warning bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &warning
	if err := trace.Run(cmd); err != nil {
		return nil, "", err
	}
	paths, branch, err := parseStatus(out.String())
	if err != nil {
		return nil, "", err
	}
	if text := firstLine(warning.String()); text != "" {
		// Git could not look everywhere (an unreadable folder, say): that
		// checkout does not pass as clean.
		paths = append(paths, text)
	}
	if branch == "(detached)" {
		// Git prints this for a detached HEAD, and a branch may be called so.
		short, err := w.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil {
			return paths, "", nil
		}
		return paths, strings.TrimSpace(short), nil
	}
	return paths, branch, nil
}

// parseStatus reads `git status --porcelain=v2 --branch -z`: tracked paths in
// order, then untracked ones.
func parseStatus(out string) (paths []string, branch string, err error) {
	// Fields before the path, by kind of entry (git-status, "Porcelain v2").
	before := map[byte]int{'1': 8, '2': 9, 'u': 10, '?': 1}
	var untracked []string
	parts := strings.Split(out, "\x00")
	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if entry == "" {
			continue
		}
		if entry[0] == '#' {
			if name, ok := strings.CutPrefix(entry, "# branch.head "); ok {
				branch = name
			}
			continue
		}
		n := before[entry[0]]
		f := strings.SplitN(entry, " ", n+1)
		if n == 0 || len(f) != n+1 {
			return nil, "", errors.New("cannot parse git status")
		}
		path := strings.ReplaceAll(f[n], "\\", "/")
		if entry[0] == '?' {
			untracked = append(untracked, path)
			continue
		}
		paths = append(paths, path)
		if entry[0] == '2' {
			i++ // the path it was renamed from
		}
	}
	sort.Strings(paths) // unmerged paths come last in this format
	return append(paths, untracked...), branch, nil
}
