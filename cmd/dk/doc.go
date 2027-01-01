// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lariscus/dricket/internal/lock"
	"github.com/lariscus/dricket/internal/service"
)

const docUsage = `doc <action> [options] [paths]

Documents are files in an ordinary checkout; the checkout's own remote and
branch are used, no ticket store is needed.

  doc lock <file>      take the lock, or extend your own (--below, --for)
  doc extend <file>    move the end of a lock you still hold (--for)
  doc release <files>  give locks back, several as one commit
  doc publish [paths]  publish your changes there as one commit (-m, --unique,
                       --among)
  doc sync             bring in what others published, report changes and locks
  doc resolve <file>   your text stands against the version you saw (--published)`

func newDocFlagSet() *flag.FlagSet {
	fs := newFlagSet("doc")
	fs.Bool("below", false, "lock: also everything in the folder of the same name")
	fs.Duration("for", service.DocLease, "lock, extend: how long from now, up to 72h")
	fs.String("m", "", "publish: commit message")
	fs.String("unique", "", "publish: front matter field no two documents may share")
	fs.Var(new(repeatable), "among", "publish: with --unique, compare with the documents under this path instead (repeatable)")
	fs.String("published", "", "resolve: id of the published version you saw, empty if it was deleted")
	return fs
}

func runDoc(e *env, args []string) (any, *cliError) {
	fs := newDocFlagSet()
	if cerr := parseFlags(fs, args); cerr != nil {
		return nil, cerr
	}
	action, rest := fs.Arg(0), []string{}
	if fs.NArg() > 1 {
		rest = fs.Args()[1:]
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	allowed, ok := map[string]string{
		"lock": "below for", "extend": "for", "release": "", "publish": "m unique among", "sync": "", "resolve": "published",
	}[action]
	if !ok {
		return nil, usageError("doc: expected lock, extend, release, publish, sync or resolve")
	}
	for name := range given {
		if !strings.Contains(" "+allowed+" ", " "+name+" ") {
			return nil, usageError("doc %s: --%s does not belong here", action, name)
		}
	}
	switch action {
	case "publish":
		if stringFlag(fs, "m") == "" {
			return nil, usageError("doc publish: -m <message> is required")
		}
		if given["among"] && stringFlag(fs, "unique") == "" {
			return nil, usageError("doc publish: --among needs --unique <field>")
		}
		if len(rest) == 0 {
			rest = []string{"."}
		}
	case "sync":
		if len(rest) != 0 {
			return nil, usageError("doc sync: no paths expected")
		}
	case "release":
		if len(rest) == 0 {
			return nil, usageError("doc release: expected at least one file")
		}
	default:
		if len(rest) != 1 {
			return nil, usageError("doc %s: expected one file", action)
		}
		if action == "resolve" && !given["published"] {
			return nil, usageError("doc resolve: --published <id> is required")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	files, cerr := repoPaths(ctx, rest)
	if cerr != nil {
		return nil, cerr
	}
	among, cerr := repoPaths(ctx, stringsFlag(fs, "among"))
	if cerr != nil {
		return nil, cerr
	}
	prof, err := e.identity()
	if err != nil {
		return nil, &cliError{code: exitError, kind: "error", msg: err.Error()}
	}
	d, err := service.OpenDocuments(ctx, ".", prof.OwnerID, gitName(ctx, prof.OwnerID))
	if err != nil {
		return nil, wrapErr(err)
	}
	defer d.Docs.Close()

	switch action {
	case "lock", "extend":
		target := lockTarget(rest[0], files[0])
		length, _ := fs.Lookup("for").Value.(flag.Getter).Get().(time.Duration)
		var l service.DocLock
		if action == "lock" {
			l, err = d.Lock(ctx, target, boolFlag(fs, "below"), length)
		} else {
			l, err = d.Extend(ctx, target, length)
		}
		if err != nil {
			return nil, wrapErr(err)
		}
		if !e.json {
			e.outf("%s locked until %s\n", l.Path, l.Until.Format(time.RFC3339))
		}
		return l, nil
	case "release":
		targets := make([]string, len(files))
		for i, file := range files {
			targets[i] = lockTarget(rest[i], file)
		}
		if err := d.Release(ctx, targets...); err != nil {
			return nil, wrapErr(err)
		}
		if !e.json {
			for _, target := range targets {
				e.outf("%s released\n", target)
			}
		}
		return map[string]any{"path": targets[0], "paths": targets}, nil
	case "publish":
		res, err := d.Publish(ctx, stringFlag(fs, "m"), service.Unique{Field: stringFlag(fs, "unique"), Among: among}, files)
		if err != nil {
			return nil, wrapErr(err)
		}
		if !e.json {
			for _, p := range res.Paths {
				e.outf("published %s\n", p)
			}
			printDocState(e, res.DocState)
		}
		return res, nil
	case "resolve":
		if err := d.Resolve(ctx, files[0], stringFlag(fs, "published")); err != nil {
			return nil, wrapErr(err)
		}
		if !e.json {
			e.outf("%s resolved\n", files[0])
		}
		return map[string]any{"path": files[0]}, nil
	default:
		res, err := d.Sync(ctx)
		if err != nil {
			return nil, wrapErr(err)
		}
		if !e.json {
			printDocState(e, res)
		}
		return res, nil
	}
}

func printDocState(e *env, st service.DocState) {
	for _, p := range st.Changed {
		e.outf("changed %s\n", p)
	}
	for _, c := range st.Conflicts {
		e.outf("conflict %s (published version %s)\n", c.Path, c.Published)
	}
	for _, l := range st.Locks {
		e.outf("locked %s by %s until %s\n", l.Path, l.Name, l.Until.Format(time.RFC3339))
	}
	if !st.Current {
		e.msg("nothing new was brought in: %s\n", st.Reason)
	}
}

// repoPaths turns arguments relative to the working directory into paths of
// the repository.
func repoPaths(ctx context.Context, args []string) ([]string, *cliError) {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-prefix").Output()
	if err != nil {
		return nil, &cliError{code: exitInvalid, kind: service.KindInvalid, msg: "not inside a git working tree"}
	}
	prefix := strings.TrimRight(string(out), "\r\n")
	files := make([]string, 0, len(args))
	for _, a := range args {
		p := path.Join(prefix, filepath.ToSlash(a))
		if filepath.IsAbs(a) || p == ".." || strings.HasPrefix(p, "../") {
			return nil, usageError("doc: %q is not a path inside this checkout", a)
		}
		files = append(files, p)
	}
	return files, nil
}

// lockTarget is what a file's lock protects; a folder is taken as it is.
func lockTarget(arg, file string) string {
	if info, err := os.Stat(arg); err == nil && info.IsDir() { // #nosec G703 -- only asks what kind of file the user named
		return file
	}
	return lock.Target(file)
}

func gitName(ctx context.Context, fallback string) string {
	out, err := exec.CommandContext(ctx, "git", "config", "user.name").Output()
	if name := strings.TrimSpace(string(out)); err == nil && name != "" {
		return name
	}
	return fallback
}
