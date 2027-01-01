// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"context"
	"errors"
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

// Open accepts a private clone in any state it can be found in.
func TestOpenRepairsThePrivateClone(t *testing.T) {
	bare := setupBare(t, true)
	data := t.TempDir()
	open := func() (*Store, error) {
		return Open(context.Background(), Options{Remote: bare, DataDir: data, Profile: initOpts("").Profile})
	}
	st, err := open()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Write(context.Background(), writeFileSpec("tickets/a.txt", "a\n", nil)); err != nil {
		t.Fatal(err)
	}
	head := func() string { return strings.TrimSpace(runGit(t, st.Dir(), "symbolic-ref", "HEAD")) }
	if got := head(); got != "refs/heads/tickets" {
		t.Errorf("HEAD of a new clone = %q", got)
	}

	runGit(t, st.Dir(), "checkout", "--quiet", "--detach")
	runGit(t, st.Dir(), "remote", "remove", "origin")
	if _, err := open(); err != nil {
		t.Fatalf("open with a detached HEAD and no origin: %v", err)
	}
	if got := head(); got != "refs/heads/tickets" {
		t.Errorf("HEAD after the repair = %q", got)
	}
	if got := strings.TrimSpace(runGit(t, st.Dir(), "remote", "get-url", "origin")); got != bare {
		t.Errorf("origin after the repair = %q, want %q", got, bare)
	}

	runGit(t, st.Dir(), "remote", "set-url", "origin", bare+"-other")
	if _, err := open(); err == nil || !strings.Contains(err.Error(), "belongs to remote") {
		t.Errorf("open of a clone of another remote = %v; want a refusal", err)
	}
}

// HeadSHA answers from memory after a write; it must name what git names.
func TestHeadSHAMatchesGit(t *testing.T) {
	ctx := context.Background()
	for name, remote := range map[string]string{"local": initDiscoveryStore(t, "tickets"), "remote": setupBare(t, true)} {
		t.Run(name, func(t *testing.T) {
			st := openStore(t, remote, "head", nil)
			check := func(when string) {
				t.Helper()
				got, err := st.HeadSHA(ctx)
				if want := strings.TrimSpace(runGit(t, st.Dir(), "rev-parse", "HEAD")); err != nil || got != want {
					t.Errorf("%s: HeadSHA = %q, %v; git says %q", when, got, err, want)
				}
			}
			for _, file := range []string{"tickets/a.txt", "tickets/b.txt"} {
				if err := st.Write(ctx, writeFileSpec(file, file, nil)); err != nil {
					t.Fatal(err)
				}
				check("after writing " + file)
			}
			refuse := func(Head) error { return errors.New("no") }
			if err := st.Write(ctx, writeFileSpec("tickets/c.txt", "c", refuse)); err == nil {
				t.Fatal("refused write succeeded")
			}
			check("after a refused write")
			if err := st.Write(ctx, writeFileSpec("tickets/a.txt", "tickets/a.txt", nil)); err == nil {
				t.Fatal("write without a change succeeded")
			}
			check("after a write without a change")
		})
	}
}

// The prefixes bring the configuration along. Both must read like one call
// each, present or absent, and the brought one must not outlive its one use.
func TestConfigFilesReadTogether(t *testing.T) {
	ctx := context.Background()
	local := initDiscoveryStore(t, "tickets")
	bare := filepath.Join(t.TempDir(), "bare.git")
	runGit(t, local, "clone", "--quiet", "--bare", local, bare)
	for name, remote := range map[string]string{"local": local, "remote": bare} {
		t.Run(name, func(t *testing.T) {
			st := openStore(t, remote, "config", nil)
			commit := func(files map[string]string) {
				t.Helper()
				work := filepath.Join(t.TempDir(), "work")
				runGit(t, remote, "worktree", "add", "--quiet", "--force", work, "main")
				runGit(t, work, "rm", "--quiet", "-rf", "--ignore-unmatch", ".")
				for file, content := range files {
					if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				runGit(t, work, "add", "--all")
				runGit(t, work, "-c", "user.name=a", "-c", "user.email=a@invalid", "commit", "--quiet", "--allow-empty", "-m", "config")
				runGit(t, remote, "worktree", "remove", "--force", work)
			}
			read := func(file string) []byte {
				t.Helper()
				data, err := st.ConfigFile(ctx, file)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			for _, files := range []map[string]string{
				{"prefixes.toml": "prefixes = [\"app\"]\n", "dricket.toml": "# no newline at the end"},
				{"prefixes.toml": "", "dricket.toml": "\n\nblank\n\n"},
				{"prefixes.toml": "only = 1\n"},
				{"dricket.toml": "# only\n"},
				{},
			} {
				commit(files)
				for _, file := range []string{"prefixes.toml", "dricket.toml", "dricket.toml"} {
					want, exists := files[file]
					if got := read(file); string(got) != want || (got != nil) != exists {
						t.Errorf("%v: %s = %q (nil %v)", files, file, got, got == nil)
					}
				}
			}
			commit(map[string]string{"dricket.toml": "# old\n"})
			read("prefixes.toml")
			read("dricket.toml")
			commit(map[string]string{"dricket.toml": "# new\n"})
			if got := read("dricket.toml"); string(got) != "# new\n" {
				t.Errorf("a later question got %q; want the new file", got)
			}
		})
	}
}
