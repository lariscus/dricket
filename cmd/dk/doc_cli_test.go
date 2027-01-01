// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDocCommandsInACheckout(t *testing.T) {
	root := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...) // #nosec G204 -- test helper
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	bare, dir := filepath.Join(root, "remote.git"), filepath.Join(root, "mara")
	git(root, "init", "--quiet", "--bare", "--initial-branch=main", bare)
	git(root, "clone", "--quiet", bare, dir)
	git(dir, "symbolic-ref", "HEAD", "refs/heads/main")
	git(dir, "config", "user.name", "Mara Lind")
	git(dir, "config", "user.email", "mara@example.invalid")
	sub := filepath.Join(dir, "notes")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sub, "hold.md"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("one\n")
	t.Setenv("DK_OWNER", "mara@quay-3")
	t.Chdir(sub)
	git(dir, "add", "-A")
	git(dir, "commit", "--quiet", "-m", "start")
	git(dir, "push", "--quiet", "origin", "main")

	run := func(into any, args ...string) {
		t.Helper()
		code, out, msg := runForTest(t, append([]string{"--json", "doc"}, args...)...)
		if code != 0 {
			t.Fatalf("%v = %d, %q", args, code, msg)
		}
		if err := json.Unmarshal([]byte(out), &struct {
			Data any `json:"data"`
		}{into}); err != nil {
			t.Fatalf("%v: %v in %q", args, err, out)
		}
	}
	var l struct {
		Path, Name, Owner string
		Mine, Live        bool
	}
	run(&l, "lock", "hold.md", "--for", "2h")
	if l.Path != "notes/hold" || l.Name != "Mara Lind" || l.Owner != "mara@quay-3" || !l.Mine || !l.Live {
		t.Fatalf("lock = %+v", l)
	}
	write("two\n")
	var st struct {
		Published string
		Current   bool
		Paths     []string
		Locks     []json.RawMessage
		Conflicts []json.RawMessage
	}
	run(&st, "publish", "-m", "Change the hold", "hold.md")
	if st.Published == "" || !st.Current || len(st.Paths) != 1 || st.Paths[0] != "notes/hold.md" || len(st.Locks) != 1 || st.Conflicts == nil {
		t.Fatalf("publish = %+v", st)
	}
	write("three\n")
	run(&st, "publish", "-m", "Change it again", "--unique", "id", "--among", ".", "--among", "../elsewhere", "hold.md")
	if len(st.Paths) != 1 {
		t.Fatalf("publish among = %+v", st)
	}
	run(&l, "lock", "other.md")
	var gone struct {
		Path  string
		Paths []string
	}
	run(&gone, "release", "hold.md", "other.md")
	if gone.Path != "notes/hold" || len(gone.Paths) != 2 || gone.Paths[1] != "notes/other" {
		t.Fatalf("release = %+v", gone)
	}
	run(&st, "sync")
	if len(st.Locks) != 0 {
		t.Fatalf("sync = %+v", st)
	}

	for _, args := range [][]string{
		{"doc"}, {"doc", "steal", "x"}, {"doc", "lock"}, {"doc", "lock", "../../x"}, {"doc", "release"}, {"doc", "publish"},
		{"doc", "sync", "--below"}, {"doc", "resolve", "hold.md"},
		{"doc", "publish", "-m", "x", "--among", "."}, {"doc", "publish", "-m", "x", "--unique", "id", "--among", "../../x"},
	} {
		if code, _, _ := runForTest(t, args...); code != exitUsage {
			t.Errorf("%v = %d; want 2", args, code)
		}
	}
	if code, _, _ := runForTest(t, "doc", "lock", "hold.md", "--for", "80h"); code != exitInvalid {
		t.Errorf("80 hours = %d; want 14", code)
	}
}
