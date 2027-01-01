// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lariscus/dricket/internal/config"
)

// Discovery is a ticket store found by walking up from a directory, the
// way git discovers a repository.
type Discovery struct {
	Dir    string // store root (absolute)
	Remote string // origin URL, or Dir itself when the store has no origin
	Branch string // ticket branch (dricket.toml branch key, or "tickets")
}

// Spec renders the discovery as the tool's store spec remote[#branch].
func (d Discovery) Spec() string {
	return d.Remote + "#" + d.Branch
}

// DiscoverFrom walks up from dir to the volume root and returns the
// first store root: a git working tree that contains dricket.toml.
// The remote is the origin URL when the repository has one and the
// directory itself (absolute) when it does not - the local stores that
// `dk init` creates are used in place, so they must survive being moved.
// ok is false when no store root was found.
func DiscoverFrom(ctx context.Context, dir string) (Discovery, bool, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Discovery{}, false, fmt.Errorf("discovery: %w", err)
	}
	for {
		found, ok, ferr := InspectRoot(ctx, abs)
		if ferr != nil || ok {
			return found, ok, ferr
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return Discovery{}, false, nil
		}
		abs = parent
	}
}

// InspectRoot reports whether dir is a store root: the root of a git working
// tree with committed config on main or, for compatibility, dricket.toml in
// the current checkout. ok is false for subdirectories, plain git repositories,
// bare repositories and directories without either config source.
func InspectRoot(ctx context.Context, dir string) (Discovery, bool, error) {
	return InspectRootWith(ctx, nil, dir)
}

// InspectRootWith is InspectRoot that remembers what it learns in probe (nil
// = remember nothing): one `rev-parse` answers "inside a work tree" and "its
// root" together, levels between a directory and its work-tree root are known
// not to be roots without asking git, and the root found is handed to Open
// through Options.Probe.
func InspectRootWith(ctx context.Context, probe *Probe, dir string) (Discovery, bool, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Discovery{}, false, fmt.Errorf("discovery: %w", err)
	}
	dir = abs
	if probe.knownNotRoot(dir) {
		return Discovery{}, false, nil
	}
	if _, known := probe.root(dir); !known {
		top, inside, err := probe.inspect(ctx, dir)
		if err != nil || !inside || !samePath(top, dir) {
			return Discovery{}, false, nil
		}
	}

	committed, gitErr := runGitEnv(ctx, dir, Options{}, "show", "refs/heads/main:dricket.toml")
	var data []byte
	if gitErr == nil {
		data = []byte(committed)
	} else {
		data, err = os.ReadFile(filepath.Join(dir, "dricket.toml")) // #nosec G304 -- fixed name in the inspected directory
		if err != nil {
			return Discovery{}, false, nil
		}
	}

	// A broken file does not block discovery - the default applies and the
	// real error surfaces when the config is loaded for a write.
	branch := "tickets"
	if cfg, perr := config.Parse(data); perr == nil && cfg.Branch != "" {
		branch = cfg.Branch
	}

	remote := dir
	if u := probe.origin(ctx, dir); u != "" {
		remote = u
	}
	return Discovery{Dir: dir, Remote: remote, Branch: branch}, true, nil
}

// Probe carries repository facts found during one call's discovery so later
// steps do not ask git again. It lives for one process invocation; a nil
// Probe is valid and remembers nothing.
type Probe struct {
	mu       sync.Mutex
	roots    map[string]repoRoot // directory -> what git reported about the work tree there
	notRoots map[string]bool     // directories known to lie inside a work tree, below its root
	origins  map[string]string   // work-tree root -> URL of origin, "" without one
}

// repoRoot is a work-tree root with the common Git directory behind it. Both
// are fixed for the length of one call.
type repoRoot struct{ top, common string }

// NewProbe returns an empty Probe.
func NewProbe() *Probe {
	return &Probe{roots: map[string]repoRoot{}, notRoots: map[string]bool{}, origins: map[string]string{}}
}

// inspect asks git about the work tree around dir and remembers the answer.
// inside is false when dir lies outside the work tree it belongs to.
func (p *Probe) inspect(ctx context.Context, dir string) (top string, inside bool, err error) {
	out, err := runGitEnv(ctx, dir, Options{}, "rev-parse", "--is-inside-work-tree", "--show-toplevel", "--git-common-dir")
	if err != nil {
		return "", false, err
	}
	facts := lines(out)
	if len(facts) != 3 {
		return "", false, fmt.Errorf("rev-parse: unexpected %q", firstLine(out))
	}
	top, inside = facts[1], facts[0] == "true"
	switch {
	case !inside:
	case samePath(top, dir):
		p.rememberRoot(dir, top, absoluteFrom(dir, facts[2]))
	default:
		p.markNotRoots(dir, top)
	}
	return top, inside, nil
}

// origin returns the URL of the remote named origin of the work tree at dir,
// "" without one. No dk command changes it. Only a plain answer is kept:
// a URL, or git's exit 2 for "no such remote".
func (p *Probe) origin(ctx context.Context, dir string) string {
	key := filepath.Clean(dir)
	if known, ok := p.root(dir); ok {
		key = known.top // the caller may hold another spelling than git prints
	}
	if p != nil {
		p.mu.Lock()
		url, known := p.origins[key]
		p.mu.Unlock()
		if known {
			return url
		}
	}
	out, err := runGitEnv(ctx, dir, Options{}, "remote", "get-url", "origin")
	url := strings.TrimSpace(out)
	var exitErr *exec.ExitError
	if err != nil {
		url = ""
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			return ""
		}
	}
	if p != nil {
		p.mu.Lock()
		p.origins[key] = url
		p.mu.Unlock()
	}
	return url
}

func (p *Probe) knownNotRoot(dir string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.notRoots[filepath.Clean(dir)]
}

func (p *Probe) rememberRoot(dir, top, common string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.roots[filepath.Clean(dir)] = repoRoot{top: filepath.Clean(top), common: common}
}

func (p *Probe) root(dir string) (repoRoot, bool) {
	if p == nil {
		return repoRoot{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	known, ok := p.roots[filepath.Clean(dir)]
	return known, ok
}

// markNotRoots records dir and every parent below top as "not a work-tree
// root". Nothing is recorded unless top is actually reached by file identity.
func (p *Probe) markNotRoots(dir, top string) {
	if p == nil {
		return
	}
	var below []string
	for cur := filepath.Clean(dir); ; {
		if samePath(cur, top) {
			break
		}
		below = append(below, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			return // top is not an ancestor; learn nothing
		}
		cur = parent
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range below {
		p.notRoots[d] = true
	}
}
