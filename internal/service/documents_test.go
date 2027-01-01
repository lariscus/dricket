// SPDX-License-Identifier: GPL-3.0-or-later

package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lariscus/dricket/internal/lock"
	"github.com/lariscus/dricket/internal/store"
)

const (
	docHold  = "a/seat-hold.md"
	docOther = "a/other.md"
)

// person is somebody with a checkout. Every step opens the checkout anew, as
// a dk process does.
type person struct {
	t    *testing.T
	name string
	dir  string
	now  time.Time
}

func docGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) // #nosec G204 -- test helper
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func docsTeam(t *testing.T, names ...string) []*person {
	t.Helper()
	root := t.TempDir()
	seed, bare := filepath.Join(root, "seed"), filepath.Join(root, "remote.git")
	docGit(t, root, "init", "--quiet", "--initial-branch=main", seed)
	first := &person{t: t, name: "seed", dir: seed}
	for _, p := range []string{docHold, docOther, "a/seats.md", "a/seats/x.md"} {
		first.write(p, "base "+p+"\n")
	}
	docGit(t, seed, "add", "-A")
	docGit(t, seed, "-c", "user.name=seed", "-c", "user.email=seed@example.invalid", "commit", "--quiet", "-m", "seed")
	docGit(t, root, "clone", "--quiet", "--bare", seed, bare)
	var team []*person
	for _, name := range names {
		p := &person{t: t, name: name, dir: filepath.Join(root, name), now: time.Now()}
		docGit(t, root, "clone", "--quiet", bare, p.dir)
		docGit(t, p.dir, "config", "user.name", name)
		docGit(t, p.dir, "config", "user.email", name+"@example.invalid")
		docGit(t, p.dir, "config", "commit.gpgsign", "false")
		team = append(team, p)
	}
	return team
}

func (p *person) write(file, text string) {
	p.t.Helper()
	full := filepath.Join(p.dir, filepath.FromSlash(file))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *person) read(file string) string {
	data, err := os.ReadFile(filepath.Join(p.dir, filepath.FromSlash(file)))
	if err != nil {
		return "(none)"
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func (p *person) remove(file string) {
	p.t.Helper()
	if err := os.RemoveAll(filepath.Join(p.dir, filepath.FromSlash(file))); err != nil {
		p.t.Fatal(err)
	}
}

func (p *person) with(run func(d *Documents) error) error {
	ctx := context.Background()
	d, err := OpenDocuments(ctx, p.dir, p.name, strings.ToUpper(p.name))
	if err != nil {
		return err
	}
	defer d.Docs.Close()
	d.Now = func() time.Time { return p.now }
	return run(d)
}

func (p *person) lock(file string, below bool) error {
	return p.with(func(d *Documents) error {
		_, err := d.Lock(context.Background(), lock.Target(file), below, DocLease)
		return err
	})
}

func (p *person) publish(unique string) (res PublishResult, err error) {
	err = p.with(func(d *Documents) error {
		res, err = d.Publish(context.Background(), "edit by "+p.name, Unique{Field: unique}, []string{"."})
		return err
	})
	return res, err
}

func (p *person) sync() (res DocState) {
	p.t.Helper()
	err := p.with(func(d *Documents) (err error) {
		res, err = d.Sync(context.Background())
		return err
	})
	if err != nil {
		p.t.Fatalf("sync of %s: %v", p.name, err)
	}
	return res
}

func (p *person) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatalf("%s: %v", p.name, err)
	}
}

func (p *person) refused(err error, kind string) {
	p.t.Helper()
	if err == nil || KindOf(err) != kind {
		p.t.Fatalf("%s: got %v (%s); want %s", p.name, err, KindOf(err), kind)
	}
}

// clean says that git itself sees nothing left to do in the checkout.
func (p *person) clean() {
	p.t.Helper()
	if out := docGit(p.t, p.dir, "status", "--porcelain"); out != "" {
		p.t.Fatalf("%s: left over in the checkout:\n%s", p.name, out)
	}
}

func TestDocumentsPublishAndSync(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	mara.write(docHold, "mara\n")
	mara.write("a/new folder/ümläut [x].md", "new\n")
	mara.remove(docOther)
	docGit(t, mara.dir, "add", "a/seat-hold.md") // what she staged herself does not matter
	jon.write("a/seats.md", "jon, not published\n")

	res, err := mara.publish("")
	mara.must(err)
	if want := []string{"a/new folder/ümläut [x].md", docOther, docHold}; !reflect.DeepEqual(res.Paths, want) || !res.Current {
		t.Fatalf("published %+v", res)
	}
	mara.clean()

	st := jon.sync()
	if !st.Current || !reflect.DeepEqual(st.Changed, []string{"a/seats.md"}) {
		t.Fatalf("jon: %+v", st)
	}
	if jon.read(docHold) != "mara\n" || jon.read(docOther) != "(none)" || jon.read("a/new folder/ümläut [x].md") != "new\n" || jon.read("a/seats.md") != "jon, not published\n" {
		t.Fatal("jon does not have what mara published beside his own text")
	}
	if res, err = mara.publish(""); err != nil || res.Published != "" {
		t.Fatalf("nothing to publish: %+v, %v", res, err)
	}
}

func TestDocumentsConflictWaitsForTheUser(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	mara.write(docHold, "mara\n")
	mara.write(docOther, "mara too\n")
	_, err := mara.publish("")
	mara.must(err)

	jon.write(docHold, "jon\n")
	jon.write("a/seats.md", "jon too\n")
	_, err = jon.publish("")
	jon.refused(err, KindConflict)
	st := jon.sync()
	if st.Current || len(st.Conflicts) != 1 || st.Conflicts[0].Path != docHold {
		t.Fatalf("jon: %+v", st)
	}
	// Nothing came in, not even from another file, and his text is untouched.
	if jon.read(docHold) != "jon\n" || jon.read(docOther) != "base "+docOther+"\n" {
		t.Fatal("something was brought in beside an open conflict")
	}
	seen := st.Conflicts[0].Published
	if got := docGit(t, jon.dir, "cat-file", "-p", seen); got != "mara" {
		t.Fatalf("the published version reads %q", got)
	}

	resolve := func(id string) error {
		return jon.with(func(d *Documents) error { return d.Resolve(context.Background(), docHold, id) })
	}
	// She goes on while he decides: he has not seen that version.
	mara.write(docHold, "mara again\n")
	_, err = mara.publish("")
	mara.must(err)
	jon.refused(resolve(seen), KindConflict)
	jon.must(resolve(jon.sync().Conflicts[0].Published))
	jon.write(docHold, "jon and mara again\n")
	res, err := jon.publish("")
	jon.must(err)
	if !res.Current || jon.read(docOther) != "mara too\n" {
		t.Fatalf("after the decision: %+v", res)
	}
	jon.clean()
	if mara.sync(); mara.read(docHold) != "jon and mara again\n" {
		t.Fatal("mara does not have the text both agreed on")
	}

	// A file that one deletes while the other writes is a conflict too.
	mara.remove(docHold)
	_, err = mara.publish("")
	mara.must(err)
	jon.write(docHold, "jon still writes\n")
	if st = jon.sync(); len(st.Conflicts) != 1 || st.Conflicts[0].Published != "" {
		t.Fatalf("deleted against written: %+v", st)
	}
	jon.must(resolve(""))
	_, err = jon.publish("")
	jon.must(err)
	jon.clean()
}

// The process dies between the push and the way back into the checkout, and
// the user goes on writing.
func TestDocumentsDeathAfterPush(t *testing.T) {
	mara := docsTeam(t, "mara")[0]
	mara.write(docHold, "one\n")
	mara.must(mara.with(func(d *Documents) error {
		_, err := d.Docs.Commit(context.Background(), "edit", true, func(st *store.State) ([]store.Edit, error) {
			return []store.Edit{{Path: docHold, Version: st.Local[docHold]}}, nil
		})
		return err
	}))
	mara.write(docHold, "one two\n")
	if st := mara.sync(); !st.Current || len(st.Conflicts) != 0 || !reflect.DeepEqual(st.Changed, []string{docHold}) {
		t.Fatalf("her own text is reported against her: %+v", st)
	}
	_, err := mara.publish("")
	mara.must(err)
	mara.clean()
	if got := docGit(t, mara.dir, "show", "origin/main:"+docHold); got != "one two" {
		t.Fatalf("published is %q", got)
	}
}

func TestDocumentsLocks(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	mara.must(mara.lock("a/seats.md", true))
	jon.refused(jon.lock("a/seats/x.md", false), KindClaimed)
	jon.write("a/seats/x.md", "jon\n")
	_, err := jon.publish("")
	jon.refused(err, KindClaimed)
	if st := jon.sync(); len(st.Locks) != 1 || st.Locks[0].Name != "MARA" || st.Locks[0].Mine || jon.read("a/seats/x.md") != "jon\n" {
		t.Fatalf("jon: %+v", st)
	}
	jon.refused(jon.with(func(d *Documents) error { return d.Release(context.Background(), "a/seats") }), KindClaimed)

	// Her lock ends; 20 minutes later he may take over, and she learns it.
	jon.now = jon.now.Add(DocLease + 19*time.Minute)
	jon.refused(jon.lock("a/seats/x.md", false), KindClaimed)
	jon.now = jon.now.Add(2 * time.Minute)
	jon.must(jon.lock("a/seats/x.md", false))
	extend := func(d *Documents) error { _, err := d.Extend(context.Background(), "a/seats", DocLease); return err }
	mara.refused(mara.with(extend), KindClaimLost)
	_, err = jon.publish("")
	jon.must(err)
	jon.must(jon.with(func(d *Documents) error { return d.Release(context.Background(), "a/seats/x") }))
	jon.must(jon.with(func(d *Documents) error { return d.Release(context.Background(), "a/seats/x") }))
	if st := jon.sync(); len(st.Locks) != 0 {
		t.Fatalf("left over: %+v", st.Locks)
	}
	jon.clean()
}

func TestDocumentsReleaseSeveralLocksAtOnce(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	for _, file := range []string{docHold, docOther, "a/seats/x.md"} {
		mara.must(mara.lock(file, false))
	}
	jon.must(jon.lock("a/seats.md", false))
	tip := func() string {
		docGit(t, mara.dir, "fetch", "--quiet")
		return docGit(t, mara.dir, "rev-parse", "origin/main")
	}
	release := func(targets ...string) error {
		return mara.with(func(d *Documents) error { return d.Release(context.Background(), targets...) })
	}
	// One of them is Jon's: hers stay too, so she knows what she has.
	before := tip()
	mara.refused(release("a/seat-hold", "a/seats"), KindClaimed)
	if tip() != before || len(mara.sync().Locks) != 4 {
		t.Fatal("a refused release changed something")
	}
	// One that is gone, or named twice, is no obstacle.
	mara.must(release("a/seat-hold", "a/other", "a/gone", "a/seats/x", "a/other"))
	if tip(); docGit(t, mara.dir, "rev-list", "--count", before+"..origin/main") != "1" {
		t.Fatal("several locks took several commits")
	}
	if st := mara.sync(); len(st.Locks) != 1 || st.Locks[0].Path != "a/seats" {
		t.Fatalf("left over: %+v", st.Locks)
	}
}

func TestDocumentsMoveAFolderWithALockInIt(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	mara.must(mara.lock("a/seats/x.md", false))
	mara.sync()
	if mara.read("a/seats/x.dklock") == "(none)" {
		t.Fatal("the lock file did not come in")
	}
	if err := os.Rename(filepath.Join(mara.dir, "a", "seats"), filepath.Join(mara.dir, "a", "places")); err != nil {
		t.Fatal(err)
	}
	res, err := mara.publish("")
	mara.must(err)
	if want := []string{"a/places/x.md", "a/seats/x.md"}; !reflect.DeepEqual(res.Paths, want) {
		t.Fatalf("published %v", res.Paths)
	}
	mara.clean()
	if jon.sync(); jon.read("a/places/x.md") != "base a/seats/x.md\n" || jon.read("a/places/x.dklock") != "(none)" {
		t.Fatal("the folder did not arrive as it was")
	}
}

func TestDocumentsUniqueField(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	mara.write("a/one.md", "---\nid: C-41\nsupports: [G-1]\n---\n")
	_, err := mara.publish("id")
	mara.must(err)
	jon.write("b/two.md", "---\r\nid: 'C-41'\r\n---\r\n")
	_, err = jon.publish("id")
	jon.refused(err, KindConflict)
	if !strings.Contains(err.Error(), "C-41") || !strings.Contains(err.Error(), "a/one.md") {
		t.Fatalf("message: %v", err)
	}
	jon.write("b/two.md", "---\nid: C-42\n---\n")
	_, err = jon.publish("id")
	jon.must(err)
	// A document that moves takes its number along.
	mara.sync()
	mara.remove("a/one.md")
	mara.write("a/moved.md", "---\nid: C-41\n---\n")
	_, err = mara.publish("id")
	mara.must(err)
}

func TestDocumentsUniqueAmongOthers(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	mara.write("a/one.md", "---\nid: C-41\n---\n")
	_, err := mara.publish("id")
	mara.must(err)
	named := func(among ...string) (res PublishResult, err error) {
		err = jon.with(func(d *Documents) error {
			res, err = d.Publish(context.Background(), "one file", Unique{Field: "id", Among: among}, []string{"b/two.md"})
			return err
		})
		return res, err
	}
	// Only the named file goes up, and its number is compared with the folders.
	jon.write("b/two.md", "---\nid: C-41\n---\n")
	jon.write(docHold, "saved a moment ago\n")
	_, err = named("a", "b")
	jon.refused(err, KindConflict)
	jon.write("b/two.md", "---\nid: C-42\n---\n")
	res, err := named("a", "b")
	jon.must(err)
	if strings.Join(res.Paths, " ") != "b/two.md" || strings.Join(res.Changed, " ") != docHold {
		t.Fatalf("published %v, still changed %v", res.Paths, res.Changed)
	}
}

func TestDocumentsLeaveOwnCommitsAlone(t *testing.T) {
	mara := docsTeam(t, "mara")[0]
	mara.write(docHold, "by hand\n")
	docGit(t, mara.dir, "commit", "--quiet", "-am", "by hand")
	mara.write(docOther, "later\n")
	_, err := mara.publish("")
	mara.refused(err, KindConflict)
	if st := mara.sync(); st.Current || st.Unpublished != 1 {
		t.Fatalf("%+v", st)
	}
	docGit(t, mara.dir, "push", "--quiet")
	_, err = mara.publish("")
	mara.must(err)
	mara.clean()
}

func TestDocumentsWithoutTheServer(t *testing.T) {
	mara := docsTeam(t, "mara")[0]
	url := docGit(t, mara.dir, "remote", "get-url", "origin")
	docGit(t, mara.dir, "remote", "set-url", "origin", url+"-gone")
	mara.write(docHold, "offline\n")
	_, err := mara.publish("")
	mara.refused(err, KindNetwork)
	if mara.read(docHold) != "offline\n" {
		t.Fatal("the text is gone")
	}
	docGit(t, mara.dir, "remote", "set-url", "origin", url)
	_, err = mara.publish("")
	mara.must(err)
	mara.clean()
}

// With core.autocrlf, as Git for Windows sets it, the working tree has other
// line ends than the repository.
func TestDocumentsWithWindowsLineEnds(t *testing.T) {
	team := docsTeam(t, "mara", "jon")
	mara, jon := team[0], team[1]
	docGit(t, jon.dir, "config", "core.autocrlf", "true")
	jon.write(docHold, "one\r\ntwo\r\n")
	jon.write(docOther, "base "+docOther+"\r\n") // the same text
	res, err := jon.publish("")
	jon.must(err)
	if !reflect.DeepEqual(res.Paths, []string{docHold}) {
		t.Fatalf("published %v", res.Paths)
	}
	mara.sync()
	if data, _ := os.ReadFile(filepath.Join(mara.dir, filepath.FromSlash(docHold))); strings.Count(string(data), "\n") != 2 || mara.read(docHold) != "one\ntwo\n" {
		t.Fatalf("mara reads %q", data)
	}
	mara.write(docOther, "mara\n")
	_, err = mara.publish("")
	mara.must(err)
	if st := jon.sync(); !st.Current || jon.read(docOther) != "mara\n" {
		t.Fatalf("jon: %+v", st)
	}
}

// Two people start with an empty repository on the server.
func TestDocumentsFirstPublication(t *testing.T) {
	root := t.TempDir()
	docGit(t, root, "init", "--quiet", "--bare", "--initial-branch=main", "remote.git")
	var team []*person
	for _, name := range []string{"mara", "jon"} {
		p := &person{t: t, name: name, dir: filepath.Join(root, name), now: time.Now()}
		docGit(t, root, "clone", "--quiet", "remote.git", name)
		docGit(t, p.dir, "symbolic-ref", "HEAD", "refs/heads/main")
		docGit(t, p.dir, "config", "user.name", name)
		docGit(t, p.dir, "config", "user.email", name+"@example.invalid")
		team = append(team, p)
	}
	mara, jon := team[0], team[1]
	if st := mara.sync(); !st.Current {
		t.Fatalf("nothing anywhere: %+v", st)
	}
	mara.write(docHold, "mara\n")
	jon.write(docOther, "jon\n")
	jon.write(docHold, "jon\n")
	_, err := mara.publish("")
	mara.must(err)
	mara.clean()
	if st := jon.sync(); st.Current || len(st.Conflicts) != 1 || jon.read(docHold) != "jon\n" {
		t.Fatalf("jon: %+v", st)
	}
	jon.write(docHold, "mara\n")
	res, err := jon.publish("")
	jon.must(err)
	if !res.Current {
		t.Fatalf("jon: %+v", res)
	}
	jon.clean()
}

func TestDocumentsAlone(t *testing.T) {
	root := t.TempDir()
	docGit(t, root, "init", "--quiet", "--initial-branch=main", "mara")
	mara := &person{t: t, name: "mara", dir: filepath.Join(root, "mara"), now: time.Now()}
	docGit(t, mara.dir, "config", "user.name", "mara")
	docGit(t, mara.dir, "config", "user.email", "mara@example.invalid")
	mara.write(docHold, "one\n")
	mara.write(docOther, "other\n")
	_, err := mara.publish("")
	mara.must(err)
	mara.clean()
	mara.write(docHold, "two\n")
	mara.remove(docOther)
	res, err := mara.publish("")
	mara.must(err)
	mara.clean()
	if got := docGit(t, mara.dir, "log", "--format=%s", "--name-status"); !res.Current || !strings.Contains(got, "M\t"+docHold) || !strings.Contains(got, "D\t"+docOther) {
		t.Fatalf("%+v\n%s", res, got)
	}
	mara.refused(mara.lock(docHold, false), KindInvalid)
}

// Several people at once: a lock has one owner, a branch and a child of it
// never both, and every published text is there in the end.
func TestDocumentsAtTheSameTime(t *testing.T) {
	team := docsTeam(t, "mara", "jon", "ada")
	for round := range 4 {
		var wg sync.WaitGroup
		errs := make([]error, len(team))
		for i, p := range team {
			wg.Go(func() {
				if i == 0 {
					errs[i] = p.lock("a/seats.md", true)
				} else {
					errs[i] = p.lock("a/seats/x.md", false)
				}
			})
		}
		wg.Wait()
		won := 0
		for i, err := range errs {
			if err == nil {
				won++
				continue
			}
			team[i].refused(err, KindClaimed)
		}
		if won != 1 {
			t.Fatalf("round %d: %d owners: %v", round, won, errs)
		}
		for i, p := range team {
			if errs[i] == nil {
				target := map[bool]string{true: "a/seats", false: "a/seats/x"}[i == 0]
				p.must(p.with(func(d *Documents) error { return d.Release(context.Background(), target) }))
			}
		}
		for i, p := range team {
			wg.Go(func() {
				p.write(fmt.Sprintf("a/%s-%d.md", p.name, round), p.name)
				_, errs[i] = p.publish("")
			})
		}
		wg.Wait()
		for i, p := range team {
			p.must(errs[i])
		}
	}
	for _, p := range team {
		p.sync()
		p.clean()
		for _, other := range team {
			for round := range 4 {
				if got := p.read(fmt.Sprintf("a/%s-%d.md", other.name, round)); got != other.name {
					t.Fatalf("%s lacks %s of round %d: %q", p.name, other.name, round, got)
				}
			}
		}
	}
}
