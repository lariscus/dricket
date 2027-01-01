// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lariscus/dricket/internal/trace"
)

// status reads Git's second porcelain format because it names the branch too.
// It must list the paths that the first one lists, in the same order, since
// the order reaches an error message.
func TestStatusListsWhatPorcelainV1Lists(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	write := func(name, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	long := strings.Repeat("a line that makes the rename easy to see\n", 20)
	commit := func(message string) {
		t.Helper()
		runGit(t, dir, "add", "--all")
		runGit(t, dir, "-c", "user.name=a", "-c", "user.email=a@invalid", "commit", "--quiet", "-m", message)
	}
	for _, name := range []string{"changed file.txt", "deleted.txt", "conflict.txt", "ünï.txt", "z-staged.txt"} {
		write(name, name+"\n")
	}
	write("old name.txt", long)
	commit("base")
	runGit(t, dir, "switch", "--quiet", "--create", "other")
	write("conflict.txt", "theirs\n")
	commit("theirs")
	runGit(t, dir, "switch", "--quiet", "tickets")
	write("conflict.txt", "ours\n")
	commit("ours")

	ws := openWorkspaceForTest(t, dir)
	if paths, branch, err := ws.status(ctx); err != nil || len(paths) != 0 || branch != "tickets" {
		t.Fatalf("clean checkout: %q, %q, %v", paths, branch, err)
	}

	merge := exec.Command("git", "-C", dir, "-c", "user.name=a", "-c", "user.email=a@invalid", "merge", "--quiet", "other") // #nosec G204 -- test repository
	if err := merge.Run(); err == nil {
		t.Fatal("the merge was meant to stop at a conflict")
	}
	write("changed file.txt", "changed\n")
	write("ünï.txt", "changed\n")
	write("z-staged.txt", "staged\n")
	runGit(t, dir, "add", "z-staged.txt")
	runGit(t, dir, "mv", "old name.txt", "new name.txt")
	if err := os.Remove(filepath.Join(dir, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	write("a new folder/one.txt", "1\n")
	write("a new folder/two words.txt", "2\n")

	var want []string
	entries := strings.Split(runGit(t, dir, "status", "--porcelain=v1", "-z", "--untracked-files=all"), "\x00")
	for i := 0; i < len(entries); i++ {
		if entries[i] == "" {
			continue
		}
		want = append(want, entries[i][3:])
		if entries[i][0] == 'R' {
			i++
		}
	}
	got, branch, err := ws.status(ctx)
	if err != nil || branch != "tickets" || !slices.Equal(got, want) || len(got) != 8 {
		t.Errorf("status = %q on %q, %v\n  want %q", got, branch, err, want)
	}
}

// A warning beside a clean answer: the checkout is not proven clean, and a
// write to the store still works.
func TestStatusWarningCountsAsAChange(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	ws := openWorkspaceForTest(t, dir)
	st := openStore(t, dir, "warned", nil)
	runGit(t, dir, "config", "core.fsync", "nonsense") // git warns and goes on
	paths, branch, err := ws.status(ctx)
	if err != nil || branch != "tickets" {
		t.Fatalf("status = %q, %v", branch, err)
	}
	if len(paths) == 0 {
		t.Skip("this git does not warn about the setting")
	}
	if _, err := ws.Sync(ctx); err == nil {
		t.Error("sync took a checkout for clean that git could not fully read")
	}
	if err := st.Write(ctx, writeFileSpec("tickets/a.txt", "a\n", nil)); err != nil {
		t.Errorf("write beside the warning: %v", err)
	}
}

func TestStatusNamesTheBranch(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	ws := openWorkspaceForTest(t, dir)
	for _, c := range []struct {
		git  []string
		want string
	}{
		{[]string{"switch", "--quiet", "--create", "team/ünï"}, "team/ünï"},
		{[]string{"switch", "--quiet", "--create", "(detached)"}, "(detached)"},
		{[]string{"switch", "--quiet", "--orphan", "fresh"}, "fresh"},
		{[]string{"checkout", "--quiet", "--detach", "tickets"}, ""},
	} {
		runGit(t, dir, c.git...)
		if _, branch, err := ws.status(ctx); err != nil || branch != c.want {
			t.Errorf("git %v: branch %q, %v; want %q", c.git, branch, err, c.want)
		}
	}
	if _, err := ws.Sync(ctx); err == nil || err.Error() != "workspace is not on a local branch" {
		t.Errorf("sync with a detached HEAD = %v", err)
	}
}

// The URL of origin is asked once per call; only a certain answer is kept.
func TestProbeKeepsOnlyCertainOrigins(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	probe := NewProbe()
	missing := filepath.Join(dir, "not-there")
	if got := probe.origin(ctx, missing); got != "" {
		t.Errorf("origin of a missing folder = %q", got)
	}
	if _, kept := probe.origins[missing]; kept {
		t.Error("a failed question was kept as an answer")
	}
	if got := probe.origin(ctx, dir); got != "" {
		t.Errorf("origin of a local store = %q", got)
	}
	if url, kept := probe.origins[filepath.Clean(dir)]; !kept || url != "" {
		t.Errorf("no such remote: kept %v, %q", kept, url)
	}
	runGit(t, dir, "remote", "add", "origin", "short:store.git")
	runGit(t, dir, "config", "url.https://host.invalid/.insteadOf", "short:")
	if got := NewProbe().origin(ctx, dir); got != "https://host.invalid/store.git" {
		t.Errorf("origin = %q; want it rewritten by insteadOf", got)
	}
}

// The caller's spelling of a path differs from the one git prints (8.3 names
// on Windows, /var on macOS). Discovery and checkout must still share answers.
func TestProbeSharesAcrossSpellings(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	trace.Enable(time.Now())
	defer trace.Disable()
	probe := NewProbe()
	ws, err := OpenWorkspaceWith(ctx, probe, link)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := InspectRootWith(ctx, probe, link); err != nil || !ok {
		t.Fatalf("discovery through the link: %v, %v", ok, err)
	}
	if _, _, err := ws.RemoteBranch(ctx); err != nil {
		t.Fatal(err)
	}
	if n := gitProcesses(t); n != 4 {
		t.Errorf("started %d git processes; want 4 (rev-parse, config, origin, HEAD)", n)
	}
}

func TestAdoptNamesTheReasonForARefusal(t *testing.T) {
	ctx := context.Background()
	dir := initDiscoveryStore(t, "tickets")
	commitVisibleFile(t, dir, workspaceTicket, "base\n", "ticket")
	runGit(t, dir, "branch", "side")
	runGit(t, dir, "switch", "--quiet", "side")
	side := strings.TrimSpace(commitVisibleFile(t, dir, "side.txt", "side\n", "side"))
	runGit(t, dir, "switch", "--quiet", "tickets")
	ws := openWorkspaceForTest(t, dir)
	for commit, want := range map[string]string{
		strings.Repeat("1", 40): "accepted commit is not available in the store",
		side:                    "accepted commit is not in the ticket history",
	} {
		if err := ws.Adopt(ctx, commit, workspaceTicket, "base\n"); err == nil || err.Error() != want {
			t.Errorf("adopt %s = %v; want %q", commit, err, want)
		}
	}
}
