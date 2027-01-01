// SPDX-License-Identifier: GPL-3.0-or-later

package service

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/lariscus/dricket/internal/lock"
	"github.com/lariscus/dricket/internal/store"
)

// Leases of document locks.
const (
	DocLease    = time.Hour
	MaxDocLease = 72 * time.Hour
)

// Documents runs the use cases for documents in a user's checkout: locks,
// publishing changes and bringing in those of others.
type Documents struct {
	Docs  *store.Documents
	Owner string
	Name  string
	Now   func() time.Time
}

// DocLock is a lock as commands report it.
type DocLock struct {
	Path    string    `json:"path"` // without extension
	Owner   string    `json:"owner"`
	Name    string    `json:"name"`
	TakenAt time.Time `json:"taken_at"`
	Until   time.Time `json:"until"`
	Below   bool      `json:"below"`
	Mine    bool      `json:"mine"`
	Live    bool      `json:"live"` // false: anybody may take it over
}

// DocConflict is a file that the user and somebody else changed. Base and
// Published are Git blob ids in the checkout's repository, "" where the file
// does not exist.
type DocConflict struct {
	Path      string `json:"path"`
	Base      string `json:"base"`
	Published string `json:"published"`
}

// DocState is how a checkout stands to what is published.
type DocState struct {
	Commit      string        `json:"commit"`
	Current     bool          `json:"current"` // the checkout has everything published
	Reason      string        `json:"reason,omitempty"`
	Changed     []string      `json:"changed"`
	Conflicts   []DocConflict `json:"conflicts"`
	Unpublished int           `json:"unpublished_commits"`
	Locks       []DocLock     `json:"locks"`
}

// PublishResult is an accepted publication and the state after it.
type PublishResult struct {
	Published string   `json:"published"` // the commit, "" when there was nothing to publish
	Paths     []string `json:"paths"`
	DocState
}

func isLockFile(p string) bool { return strings.HasSuffix(p, lock.Suffix) }

// locks reads all locks of the published head. A damaged lock file protects
// nothing.
func (d *Documents) locks(ctx context.Context, st *store.State) ([]lock.Lock, error) {
	var files, ids []string
	for p, v := range st.There {
		if isLockFile(p) {
			files, ids = append(files, p), append(ids, v.ID)
		}
	}
	contents, err := d.Docs.Contents(ctx, ids)
	if err != nil {
		return nil, err
	}
	var locks []lock.Lock
	for i, p := range files {
		if l, err := lock.Parse(p, contents[ids[i]]); err == nil {
			locks = append(locks, l)
		}
	}
	return locks, nil
}

func (d *Documents) live(locks []lock.Lock) []lock.Lock {
	var out []lock.Lock
	for _, l := range locks {
		if l.Live(d.Now(), Grace) {
			out = append(out, l)
		}
	}
	return out
}

func (d *Documents) report(l lock.Lock) DocLock {
	return DocLock{Path: l.Target, Owner: l.Owner, Name: l.Name, TakenAt: l.TakenAt, Until: l.Until, Below: l.Below,
		Mine: l.Owner == d.Owner, Live: l.Live(d.Now(), Grace)}
}

func (d *Documents) held(l lock.Lock) error {
	return errf(KindClaimed, "%s is locked by %s (%s) until %s", l.Target, l.Name, l.Owner, l.Until.Format(time.RFC3339))
}

func (d *Documents) until(lease time.Duration) (time.Time, error) {
	if lease <= 0 || lease > MaxDocLease {
		return time.Time{}, errf(KindInvalid, "a lock lasts up to %d hours", int(MaxDocLease.Hours()))
	}
	return d.Now().UTC().Truncate(time.Second).Add(lease), nil
}

func find(locks []lock.Lock, target string) (lock.Lock, bool) {
	for _, l := range locks {
		if l.Target == target {
			return l, true
		}
	}
	return lock.Lock{}, false
}

// Lock takes the lock on a target, or extends the caller's own. It also
// clears away locks that anybody could take over.
func (d *Documents) Lock(ctx context.Context, target string, below bool, lease time.Duration) (DocLock, error) {
	if d.Docs.Alone() {
		return DocLock{}, errf(KindInvalid, "this repository has no remote named origin, so there is nobody to lock against")
	}
	until, err := d.until(lease)
	if err != nil {
		return DocLock{}, err
	}
	var out lock.Lock
	_, err = d.Docs.Commit(ctx, "dricket: lock "+target, false, func(st *store.State) ([]store.Edit, error) {
		locks, err := d.locks(ctx, st)
		if err != nil {
			return nil, err
		}
		live := d.live(locks)
		if l, ok := lock.Obstacle(live, target, below, d.Owner); ok {
			return nil, d.held(l)
		}
		out = lock.Lock{Target: target, Owner: d.Owner, Name: d.Name, TakenAt: d.Now().UTC().Truncate(time.Second), Until: until, Below: below}
		if old, ok := find(live, target); ok {
			out.TakenAt = old.TakenAt
			if old.Until.After(until) {
				out.Until = old.Until
			}
			if out == old {
				return nil, nil
			}
		}
		edits := []store.Edit{{Path: lock.File(target), Content: out.Render()}}
		for _, l := range locks {
			if l.Target != target && !l.Live(d.Now(), Grace) {
				edits = append(edits, store.Edit{Path: lock.File(l.Target)})
			}
		}
		return edits, nil
	})
	return d.report(out), err
}

// Extend moves the end of the caller's lock. It fails when somebody took it
// over or it is gone, so a caller learns that others may have changed the text.
func (d *Documents) Extend(ctx context.Context, target string, lease time.Duration) (DocLock, error) {
	until, err := d.until(lease)
	if err != nil {
		return DocLock{}, err
	}
	var out lock.Lock
	_, err = d.Docs.Commit(ctx, "dricket: extend lock "+target, false, func(st *store.State) ([]store.Edit, error) {
		locks, err := d.locks(ctx, st)
		if err != nil {
			return nil, err
		}
		l, ok := find(locks, target)
		if !ok || l.Owner != d.Owner {
			return nil, errf(KindClaimLost, "you no longer hold the lock on %s", target)
		}
		out = l
		if !until.After(l.Until) {
			return nil, nil
		}
		out.Until = until
		return []store.Edit{{Path: lock.File(target), Content: out.Render()}}, nil
	})
	return d.report(out), err
}

// Release gives the caller's locks back in one commit, all or nothing; one
// that is gone counts as released.
func (d *Documents) Release(ctx context.Context, targets ...string) error {
	message := fmt.Sprintf("dricket: release %d locks", len(targets))
	if len(targets) == 1 {
		message = "dricket: release lock " + targets[0]
	}
	_, err := d.Docs.Commit(ctx, message, false, func(st *store.State) ([]store.Edit, error) {
		locks, err := d.locks(ctx, st)
		if err != nil {
			return nil, err
		}
		var edits []store.Edit
		seen := map[string]bool{}
		for _, target := range targets {
			l, ok := find(locks, target)
			if !ok || seen[target] {
				continue
			}
			if l.Owner != d.Owner {
				return nil, d.held(l)
			}
			seen[target] = true
			edits = append(edits, store.Edit{Path: lock.File(target)})
		}
		return edits, nil
	})
	return err
}

func within(p string, folders []string) bool {
	for _, f := range folders {
		if f == "." || p == f || strings.HasPrefix(p, f+"/") {
			return true
		}
	}
	return false
}

// Unique names a front matter field that no two documents may share, "" for
// none. Among are the folders whose documents count, by default those that are
// published.
type Unique struct {
	Field string
	Among []string
}

// Publish publishes everything the user changed in the given files or
// folders as one commit, all or nothing, then brings in what others
// published. No lock is needed, but nobody else may hold one. Without a remote
// it is a commit in the repository.
func (d *Documents) Publish(ctx context.Context, message string, unique Unique, folders []string) (PublishResult, error) {
	res := PublishResult{Paths: []string{}}
	var err error
	res.Published, err = d.Docs.Commit(ctx, message, true, func(st *store.State) ([]store.Edit, error) {
		if err := own(st); err != nil {
			return nil, err
		}
		locks, err := d.locks(ctx, st)
		if err != nil {
			return nil, err
		}
		live := d.live(locks)
		var stale []string
		for _, p := range st.Conflicts() {
			if within(p, folders) && !isLockFile(p) {
				stale = append(stale, p)
			}
		}
		if len(stale) > 0 {
			return nil, errf(KindConflict, "changed by you and by somebody else: %s", strings.Join(stale, ", "))
		}
		var edits []store.Edit
		res.Paths = []string{}
		for _, p := range st.Changed() {
			if !within(p, folders) || isLockFile(p) {
				continue
			}
			if l, ok := lock.Holder(live, p, d.Owner); ok {
				return nil, d.held(l)
			}
			edits = append(edits, store.Edit{Path: p, Version: st.Local[p]})
			res.Paths = append(res.Paths, p)
		}
		if unique.Field != "" {
			among := unique.Among
			if len(among) == 0 {
				among = folders
			}
			if err := d.unique(ctx, st, unique.Field, among, res.Paths); err != nil {
				return nil, err
			}
		}
		return edits, nil
	})
	if err != nil {
		return PublishResult{}, err
	}
	res.DocState, err = d.Sync(ctx)
	if err != nil && res.Published != "" {
		// It is published; only the way back into the checkout is open.
		res.DocState, err = DocState{Reason: err.Error(), Changed: []string{}, Conflicts: []DocConflict{}, Locks: []DocLock{}}, nil
	}
	return res, err
}

func own(st *store.State) error {
	if st.Unpublished > 0 {
		return errf(KindConflict, "this checkout has %d commits of your own that are not on the server; push them with git first", st.Unpublished)
	}
	return nil
}

// unique refuses new documents whose field has a value that a published
// document has already. A document that moves takes its value along.
func (d *Documents) unique(ctx context.Context, st *store.State, field string, folders, publish []string) error {
	mine := map[string]bool{}
	var ids []string
	for _, p := range publish {
		mine[p] = true
		if st.Base[p] == (store.Version{}) && path.Ext(p) == ".md" {
			ids = append(ids, st.Local[p].ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	contents, err := d.Docs.Contents(ctx, ids)
	if err != nil {
		return err
	}
	wanted := map[string]bool{}
	for _, c := range contents {
		if v := fieldOf(c, field); v != "" {
			wanted[v] = true
		}
	}
	var others []string
	ids = nil
	for p, v := range st.There {
		if !mine[p] && path.Ext(p) == ".md" && within(p, folders) {
			others, ids = append(others, p), append(ids, v.ID)
		}
	}
	if contents, err = d.Docs.Contents(ctx, ids); err != nil {
		return err
	}
	for i, p := range others {
		if v := fieldOf(contents[ids[i]], field); wanted[v] {
			return errf(KindConflict, "%s %s is already taken by %s", field, v, p)
		}
	}
	return nil
}

// fieldOf reads one plain value from the front matter of a document. The
// strict ticket parser does not fit: documents have fields of any shape.
func fieldOf(content, field string) string {
	rows := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if rows[0] != "---" {
		return ""
	}
	for _, row := range rows[1:] {
		if row == "---" {
			return ""
		}
		if v, ok := strings.CutPrefix(row, field+":"); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// Sync brings in what others published and keeps the user's unpublished text.
// While a file is in conflict nothing new comes in, as with git itself.
func (d *Documents) Sync(ctx context.Context) (DocState, error) {
	st, err := d.Docs.Look(ctx)
	if err != nil {
		return DocState{}, err
	}
	locks, err := d.locks(ctx, st)
	if err != nil {
		return DocState{}, err
	}
	res := DocState{Commit: st.Head, Unpublished: st.Unpublished, Changed: []string{}, Conflicts: []DocConflict{}, Locks: []DocLock{}}
	for _, l := range locks {
		res.Locks = append(res.Locks, d.report(l))
	}
	var copies []string // lock files that moved along with a folder, or were deleted
	for _, p := range st.Changed() {
		switch {
		case !isLockFile(p):
			res.Changed = append(res.Changed, p)
		case st.Base[p] != (store.Version{}):
			copies = append(copies, p)
		default:
			id := st.Local[p].ID
			text, err := d.Docs.Contents(ctx, []string{id})
			if err != nil {
				return DocState{}, err
			}
			if _, err := lock.Parse(p, text[id]); err == nil {
				copies = append(copies, p)
			}
		}
	}
	for _, p := range st.Conflicts() {
		if !isLockFile(p) {
			res.Conflicts = append(res.Conflicts, DocConflict{Path: p, Base: st.Base[p].ID, Published: st.There[p].ID})
		}
	}
	switch {
	case st.Unpublished > 0:
		res.Reason = own(st).Error()
	case len(res.Conflicts) > 0:
		res.Reason = "a file was changed by you and by somebody else"
	default:
		if err := d.Docs.Advance(ctx, st, copies); err != nil {
			res.Reason = err.Error()
		} else {
			res.Current = true
		}
	}
	return res, nil
}

// Resolve ends a conflict: the user has seen the published version (its blob
// id, "" when it was deleted) and their text is what shall stand now.
func (d *Documents) Resolve(ctx context.Context, file, seen string) error {
	st, err := d.Docs.Look(ctx)
	if err != nil {
		return err
	}
	if st.There[file].ID != seen {
		return errf(KindConflict, "%s was changed again", file)
	}
	if err := d.Docs.Settle(st, file); err != nil {
		return errf(KindError, "%v", err)
	}
	return nil
}

// OpenDocuments opens the checkout around dir for one person.
func OpenDocuments(ctx context.Context, dir, owner, name string) (*Documents, error) {
	docs, err := store.OpenDocuments(ctx, dir)
	if err != nil {
		return nil, errf(KindInvalid, "%v", err)
	}
	return &Documents{Docs: docs, Owner: owner, Name: name, Now: time.Now}, nil
}
