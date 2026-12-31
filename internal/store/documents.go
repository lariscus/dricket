// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lariscus/dricket/internal/trace"
)

// Documents is the document side of the store: it publishes what a user
// changed in a checkout and brings in what others published, without needing
// the checkout clean. Commits are built from Git's own parts in the
// checkout's repository, so there is no second copy (ADR-0015).
type Documents struct {
	ws      *Workspace
	gitDir  string
	branch  string
	alone   bool // no remote: a commit in this repository is all there is
	opts    Options
	release func()
}

// Version is one version of a file; the zero Version means "no such file".
type Version struct{ Mode, ID string }

// gitlink is the mode of a repository inside the repository. Those are not
// documents and stay out of everything here.
const gitlink = "160000"

// Files maps paths to versions.
type Files map[string]Version

// State is what one attempt works with: the commit the checkout is on, its
// working tree and the published head.
type State struct {
	Commit, Head       string
	Base, Local, There Files
	Unpublished        int // the user's own commits that the head lacks
	settled            map[string]string
}

// OpenDocuments opens the checkout around dir. One process works in a
// checkout at a time; the others wait. Call Close.
func OpenDocuments(ctx context.Context, dir string) (*Documents, error) {
	ws, err := OpenWorkspace(ctx, dir)
	if err != nil {
		return nil, err
	}
	remote, branch, err := ws.RemoteBranch(ctx)
	if err != nil {
		return nil, err
	}
	d := &Documents{ws: ws, branch: branch, alone: remote == ws.dir}
	d.opts.fillDefaults()
	out, err := d.git(ctx, nil, "", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	d.gitDir = strings.TrimSpace(out)
	for {
		release, busy, err := lockGitRepository(ctx, ws.dir)
		if err != nil {
			return nil, err
		}
		if !busy {
			d.release = release
			return d, nil
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("another dk is still working in this checkout")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Close lets the next process in.
func (d *Documents) Close() { d.release() }

// Alone reports that the repository has no remote named origin.
func (d *Documents) Alone() bool { return d.alone }

// git runs one command in the checkout with the user's own configuration.
// Paths are taken literally, never as patterns.
func (d *Documents) git(ctx context.Context, env []string, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.longpaths=true"}, args...)...) // #nosec G204 -- fixed executable, argument list
	cmd.Dir = d.ws.dir
	cmd.Env = append(append(os.Environ(), "LC_ALL=C", "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0"), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := trace.Run(cmd); err != nil {
		return "", fmt.Errorf("git %s: %s: %w", args[0], strings.TrimSpace(errb.String()), err)
	}
	return out.String(), nil
}

func (d *Documents) tracking() string { return "refs/remotes/origin/" + d.branch }

// fetch updates the tracking branch. A branch the server does not have yet is
// no error: the first publication creates it.
func (d *Documents) fetch(ctx context.Context) error {
	if d.alone {
		return nil
	}
	_, err := d.git(ctx, nil, "", "fetch", "--quiet", "--no-tags", "origin", "+refs/heads/"+d.branch+":"+d.tracking())
	if err != nil && strings.Contains(err.Error(), "couldn't find remote ref") {
		_, err = d.git(ctx, nil, "", "update-ref", "-d", d.tracking())
	}
	return err
}

// commitOf resolves a ref; "" when it does not exist.
func (d *Documents) commitOf(ctx context.Context, ref string) string {
	out, err := d.git(ctx, nil, "", "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// Look fetches and reads all three sides. The commit is read before the
// files: a checkout that moves in between then shows files that are published
// already, never a change back to an old text.
func (d *Documents) Look(ctx context.Context) (*State, error) {
	if err := d.fetch(ctx); err != nil {
		return nil, &WriteError{Outcome: PushFailed, Err: err}
	}
	st := &State{Commit: d.commitOf(ctx, "HEAD"), settled: d.loadSettled()}
	st.Head = st.Commit
	if !d.alone {
		st.Head = d.commitOf(ctx, d.tracking())
	}
	if st.Commit != "" {
		args := []string{"rev-list", "--count", st.Commit}
		if st.Head != "" {
			args = append(args, "^"+st.Head)
		}
		out, err := d.git(ctx, nil, "", args...)
		if err != nil {
			return nil, err
		}
		if st.Unpublished, err = strconv.Atoi(strings.TrimSpace(out)); err != nil {
			return nil, err
		}
	}
	var err error
	if st.Base, err = d.tree(ctx, st.Commit); err != nil {
		return nil, err
	}
	if st.Local, err = d.local(ctx); err != nil {
		return nil, err
	}
	if st.There, err = d.tree(ctx, st.Head); err != nil {
		return nil, err
	}
	return st, nil
}

func (d *Documents) tree(ctx context.Context, commit string) (Files, error) {
	files := Files{}
	if commit == "" {
		return files, nil
	}
	out, err := d.git(ctx, nil, "", "ls-tree", "-r", "-z", commit)
	if err != nil {
		return nil, err
	}
	for _, rec := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 && f[1] == "blob" { // mode type id
			files[path] = Version{Mode: f[0], ID: f[2]}
		}
	}
	return files, nil
}

// local reads the working tree. It stages it in a throwaway index, so the ids
// are what `git add` would store (line ends, filters, modes, ignored files)
// and the user's own index stays as it is.
func (d *Documents) local(ctx context.Context) (Files, error) {
	env, drop, err := d.scratch(true)
	if err != nil {
		return nil, err
	}
	defer drop()
	if _, err := d.git(ctx, env, "", "add", "--all"); err != nil {
		return nil, err
	}
	out, err := d.git(ctx, env, "", "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	files := Files{}
	for _, rec := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 && f[0] != gitlink { // mode id stage
			files[path] = Version{Mode: f[0], ID: f[1]}
		}
	}
	return files, nil
}

// scratch gives a throwaway index, on request with what the user's one holds.
func (d *Documents) scratch(filled bool) ([]string, func(), error) {
	dir, err := os.MkdirTemp(d.gitDir, "dricket-index-")
	if err != nil {
		return nil, nil, err
	}
	drop := func() { _ = os.RemoveAll(dir) }
	name, own := filepath.Join(dir, "index"), filepath.Join(d.gitDir, "index")
	env := []string{"GIT_INDEX_FILE=" + name}
	if !filled {
		return env, drop, nil
	}
	info, err := os.Stat(own)
	if errors.Is(err, os.ErrNotExist) {
		return env, drop, nil
	}
	var data []byte
	if err == nil {
		data, err = os.ReadFile(own) // #nosec G304 -- the checkout's own index
	}
	if err == nil {
		err = os.WriteFile(name, data, 0o600) // #nosec G703 -- a new name in the Git directory
	}
	if err == nil {
		// Git trusts the file times in an index only if they are older than the
		// index itself. A copy with a new time would hide an edit made in the
		// same instant that kept the size.
		err = os.Chtimes(name, info.ModTime(), info.ModTime())
	}
	if err != nil {
		drop()
		return nil, nil, err
	}
	return env, drop, nil
}

// Contents reads blobs.
func (d *Documents) Contents(ctx context.Context, ids []string) (map[string]string, error) {
	contents := map[string]string{}
	if len(ids) == 0 {
		return contents, nil
	}
	rest, err := d.git(ctx, nil, strings.Join(ids, "\n")+"\n", "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		header, body, _ := strings.Cut(rest, "\n")
		f := strings.Fields(header) // id type size
		if len(f) != 3 {
			return nil, fmt.Errorf("read %s: unexpected %q", id, header)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || size >= len(body) {
			return nil, fmt.Errorf("read %s: truncated", id)
		}
		contents[id], rest = body[:size], body[size+1:]
	}
	return contents, nil
}

// Changed lists what the user changed and has not published.
func (st *State) Changed() []string {
	return paths(func(add func(string)) {
		for _, side := range []Files{st.Base, st.Local} {
			for p := range side {
				if st.Local[p] != st.Base[p] && st.Local[p] != st.There[p] {
					add(p)
				}
			}
		}
	})
}

// Conflicts lists files that the user and somebody else changed. A version
// the user's text already includes, because they said so or published it
// themselves, is none.
func (st *State) Conflicts() []string {
	var out []string
	for _, p := range st.Changed() {
		settled, ok := st.settled[p]
		if there := st.There[p]; there != st.Base[p] && (!ok || settled != there.ID) {
			out = append(out, p)
		}
	}
	return out
}

func paths(collect func(add func(string))) []string {
	set := map[string]bool{}
	collect(func(p string) { set[p] = true })
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Edit is one file of a commit; a zero Version deletes it. Content, when set,
// is stored first and gives the version.
type Edit struct {
	Path    string
	Version Version
	Content string
}

func (e Edit) deletes() bool { return e.Version == Version{} && e.Content == "" }

// Commit publishes the edits that build makes from a fresh look, all or
// nothing, and returns the commit; "" when there was nothing to do. Somebody
// else's push in between leads to a new look and a new build. own says that
// the edits are the user's versions from the working tree.
func (d *Documents) Commit(ctx context.Context, message string, own bool, build func(*State) ([]Edit, error)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, d.opts.TotalTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		st, err := d.Look(ctx)
		if err != nil {
			return "", err
		}
		edits, err := build(st)
		if err != nil || len(edits) == 0 {
			return "", err
		}
		commit, err := d.prepare(ctx, st.Head, message, edits)
		if err != nil {
			return "", err
		}
		if d.alone {
			return commit, d.adopt(ctx, st, commit, edits)
		}
		before := st.settled
		if own {
			// Written before the push: if this process dies right after it, the
			// next one still knows that the published text is the user's own.
			next := map[string]string{}
			for p, id := range before {
				next[p] = id
			}
			for _, e := range edits {
				next[e.Path] = e.Version.ID
			}
			if err := d.saveSettled(next); err != nil {
				return "", err
			}
		}
		_, err = d.git(ctx, nil, "", "push", "--quiet", "origin", commit+":refs/heads/"+d.branch)
		if err == nil {
			return commit, nil
		}
		werr := &WriteError{Outcome: PushFailed, Attempts: attempt, Commit: commit, Err: err}
		if !retryablePush(err.Error()) && !definitePushFailure(err.Error()) {
			// The connection broke: look whether the commit arrived.
			if ferr := d.fetch(ctx); ferr != nil {
				werr.Outcome = PushUnknown
				return "", werr
			}
			if _, aerr := d.git(ctx, nil, "", "merge-base", "--is-ancestor", commit, d.tracking()); aerr == nil {
				return commit, nil
			}
		}
		if own {
			if err := d.saveSettled(before); err != nil {
				return "", err
			}
		}
		if !retryablePush(err.Error()) {
			return "", werr
		}
		if attempt == d.opts.MaxAttempts || ctx.Err() != nil {
			werr.Outcome = Timeout
			return "", werr
		}
		time.Sleep(time.Duration(float64(min(d.opts.BackoffBase<<(attempt-1), d.opts.BackoffCap)) * (0.5 + rand.Float64()))) // #nosec G404 -- jitter only
	}
}

// adopt makes a commit of a repository without a remote the current one. The
// index goes first: if this stops in between, the texts are merely staged.
func (d *Documents) adopt(ctx context.Context, st *State, commit string, edits []Edit) error {
	var info strings.Builder
	for _, e := range edits {
		info.WriteString(indexLine(e.Path, e.Version, commit))
	}
	if _, err := d.git(ctx, nil, info.String(), "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	old := st.Commit
	if old == "" {
		old = strings.Repeat("0", len(commit))
	}
	_, err := d.git(ctx, nil, "", "update-ref", "-m", "dricket: publish", "HEAD", commit, old)
	return err
}

// prepare writes a commit with the edits on top of head. Nothing points to it
// until the push.
func (d *Documents) prepare(ctx context.Context, head, message string, edits []Edit) (string, error) {
	env, drop, err := d.scratch(false)
	if err != nil {
		return "", err
	}
	defer drop()
	args := []string{"commit-tree", "-m", message}
	if head != "" {
		if _, err := d.git(ctx, env, "", "read-tree", head); err != nil {
			return "", err
		}
		args = append(args, "-p", head)
	}
	// Deletions first: a file may take the place of a folder.
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].deletes() && !edits[j].deletes() })
	var info strings.Builder
	for _, e := range edits {
		if _, err := safePath(e.Path); err != nil {
			return "", err
		}
		if e.Content != "" {
			id, err := d.git(ctx, nil, e.Content, "hash-object", "-w", "--stdin")
			if err != nil {
				return "", err
			}
			e.Version = Version{Mode: "100644", ID: strings.TrimSpace(id)}
		}
		info.WriteString(indexLine(e.Path, e.Version, head))
	}
	if _, err := d.git(ctx, env, info.String(), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	tree, err := d.git(ctx, env, "", "write-tree")
	if err != nil {
		return "", err
	}
	commit, err := d.git(ctx, nil, "", append(args, strings.TrimSpace(tree))...)
	return strings.TrimSpace(commit), err
}

func indexLine(path string, v Version, anyID string) string {
	if v == (Version{}) {
		return "0 " + strings.Repeat("0", len(anyID)) + "\t" + path + "\x00"
	}
	return v.Mode + " " + v.ID + "\t" + path + "\x00"
}

// Advance moves the checkout to the published head and keeps every text that
// is not published. The caller has made sure that there are no conflicts
// and no commits of the user's own; copies are changed
// paths that hold only what the tool wrote; those are put back.
func (d *Documents) Advance(ctx context.Context, st *State, copies []string) error {
	for _, p := range copies {
		if err := d.restore(ctx, st, p); err != nil {
			return err
		}
	}
	if st.Commit != st.Head {
		// Git refuses to move while a changed file differs in the target. Where
		// the index already has the target's version, it leaves the file alone.
		var info strings.Builder
		for _, p := range paths(func(add func(string)) {
			for _, side := range []Files{st.Base, st.There} {
				for p := range side {
					if st.Base[p] != st.There[p] {
						add(p)
					}
				}
			}
		}) {
			v := st.There[p]
			if st.Local[p] == st.Base[p] {
				v = st.Base[p]
			}
			info.WriteString(indexLine(p, v, st.Head))
		}
		if _, err := d.git(ctx, nil, info.String(), "update-index", "-z", "--index-info"); err != nil {
			return err
		}
		if _, err := d.git(ctx, nil, "", "-c", "merge.autoStash=false", "merge", "--ff-only", "--quiet", "--no-overwrite-ignore", st.Head); err != nil {
			return err
		}
	}
	return d.saveSettled(nil)
}

func (d *Documents) restore(ctx context.Context, st *State, path string) error {
	if st.Base[path] != (Version{}) {
		_, err := d.git(ctx, nil, "", "checkout", "--quiet", st.Commit, "--", path)
		st.Local[path] = st.Base[path]
		return err
	}
	delete(st.Local, path)
	return os.Remove(filepath.Join(d.ws.dir, filepath.FromSlash(path)))
}

// Settle records that the user's text of a path includes a published version.
func (d *Documents) Settle(st *State, path string) error {
	next := map[string]string{path: st.There[path].ID}
	for p, id := range st.settled {
		if p != path {
			next[p] = id
		}
	}
	return d.saveSettled(next)
}

func (d *Documents) settledFile() string { return filepath.Join(d.gitDir, "dricket-settled.json") }

func (d *Documents) loadSettled() map[string]string {
	settled := map[string]string{}
	if data, err := os.ReadFile(d.settledFile()); err == nil {
		_ = json.Unmarshal(data, &settled) // a damaged file only makes dk ask once more
	}
	return settled
}

func (d *Documents) saveSettled(settled map[string]string) error {
	if len(settled) == 0 {
		if err := os.Remove(d.settledFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(settled)
	if err != nil {
		return err
	}
	// Written beside it and renamed, so it is never half there.
	next := d.settledFile() + ".new"
	if err := os.WriteFile(next, data, 0o600); err != nil {
		return err
	}
	return os.Rename(next, d.settledFile())
}
