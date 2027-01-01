// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A process that dies inside a write leaves staged, changed and stray files,
// and a HEAD on a private ref after an empty start. The next write must begin
// from the ticket branch alone.
func TestLocalWriteAfterCrashStartsFromTheBranch(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	commitVisibleFile(t, dir, "tickets/kept.txt", "kept\n", "kept")
	st := openStore(t, dir, "crash", nil)
	if err := st.Write(ctx, writeFileSpec("tickets/first.txt", "first\n", nil)); err != nil {
		t.Fatal(err)
	}
	commitVisibleFile(t, dir, "tickets/late", "a file now\n", "late")

	private := st.Dir()
	runGit(t, private, "symbolic-ref", "HEAD", "refs/dricket/private/left-over")
	for name, content := range map[string]string{
		"tickets/kept.txt":      "half written\n",
		"tickets/staged.txt":    "staged\n",
		"tickets/late/deep.txt": "stray folder where the branch has a file\n",
	} {
		full := filepath.Join(private, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, private, "add", "tickets/staged.txt")

	if err := st.Write(ctx, writeFileSpec("tickets/second.txt", "second\n", nil)); err != nil {
		t.Fatalf("write after a crash: %v", err)
	}
	changed := strings.Fields(runGit(t, dir, "diff", "--name-only", "refs/heads/tickets^", "refs/heads/tickets"))
	if len(changed) != 1 || changed[0] != "tickets/second.txt" {
		t.Errorf("the write published %v; want tickets/second.txt alone", changed)
	}
	if out := runGit(t, private, "rev-parse", "--symbolic-full-name", "HEAD"); strings.TrimSpace(out) != "HEAD" {
		t.Errorf("private HEAD = %q; want it detached", out)
	}
}

// The base comes from the worktree list where the branch is checked out and
// from rev-parse elsewhere; both must name the commit of the branch.
func TestLocalBaseIsTheTicketBranch(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	want := strings.TrimSpace(commitVisibleFile(t, dir, "tickets/a.txt", "a\n", "a"))
	st := openStore(t, dir, "base", nil)
	if err := st.ensurePrivate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"tickets", "main"} {
		runGit(t, dir, "switch", "--quiet", branch)
		if err := st.refresh(ctx); err != nil {
			t.Fatal(err)
		}
		if st.baseSHA != want || !st.hasRef {
			t.Errorf("%s checked out: base %q, want %q", branch, st.baseSHA, want)
		}
	}
	runGit(t, dir, "switch", "--quiet", "--orphan", "fresh")
	st.opts.Branch = "fresh" // checked out, without a commit
	if err := st.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if st.baseSHA != "" || st.hasRef {
		t.Errorf("branch without a commit: base %q, hasRef %v", st.baseSHA, st.hasRef)
	}
}
