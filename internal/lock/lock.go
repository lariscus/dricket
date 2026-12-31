// SPDX-License-Identifier: GPL-3.0-or-later

// Package lock holds the rules of document locks: the file format, what a
// lock covers and who may take it. It knows neither Git nor the clock.
package lock

import (
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
)

// Suffix ends every lock file.
const Suffix = ".dklock"

// Lock is one lock file. Target is the path of what it protects without the
// extension; it comes from the place of the file and is not stored in it.
type Lock struct {
	Target  string
	Owner   string
	Name    string
	TakenAt time.Time
	Until   time.Time
	Below   bool
}

// Target maps a document path to its lock target: the last extension goes. A
// leading dot does not start an extension.
func Target(file string) string {
	base := path.Base(file)
	i := strings.LastIndexByte(base, '.')
	if i <= 0 {
		return file
	}
	return file[:len(file)-len(base)+i]
}

// File is the path of the lock file of a target.
func File(target string) string { return target + Suffix }

// Covers reports whether the lock protects a document.
func (l Lock) Covers(file string) bool { return l.coversTarget(Target(file)) || l.coversTarget(file) }

func (l Lock) coversTarget(target string) bool {
	return target == l.Target || l.Below && under(target, l.Target)
}

func under(p, folder string) bool { return strings.HasPrefix(p, folder+"/") }

// Live reports whether the lock still keeps others out. The grace after its
// end is a margin for clocks that differ and work that is still on its way.
func (l Lock) Live(now time.Time, grace time.Duration) bool { return !now.After(l.Until.Add(grace)) }

// Holder returns the lock of somebody else that covers a document, if any.
// The caller passes live locks only.
func Holder(live []Lock, file, owner string) (Lock, bool) {
	for _, l := range live {
		if l.Owner != owner && l.Covers(file) {
			return l, true
		}
	}
	return Lock{}, false
}

// Obstacle returns the lock of somebody else that keeps owner from locking
// target, if any: on it, above it, or with below anywhere under it.
func Obstacle(live []Lock, target string, below bool, owner string) (Lock, bool) {
	for _, l := range live {
		if l.Owner != owner && (l.coversTarget(target) || below && under(l.Target, target)) {
			return l, true
		}
	}
	return Lock{}, false
}

// Render writes the lock file.
func (l Lock) Render() string {
	return fmt.Sprintf("owner: %s\nname: %s\ntaken_at: %s\nuntil: %s\nbelow: %t\n",
		oneLine(l.Owner), oneLine(l.Name), stamp(l.TakenAt), stamp(l.Until), l.Below)
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func oneLine(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s))
}

// ErrFormat marks a file that is not a lock file.
var ErrFormat = errors.New("not a document lock")

// Parse reads a lock file; file is its path in the repository. Unknown keys
// are ignored, so a later version can add some.
func Parse(file, content string) (Lock, error) {
	target, ok := strings.CutSuffix(file, Suffix)
	fields := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		if key, value, found := strings.Cut(line, ":"); found {
			fields[key] = strings.TrimSpace(value)
		}
	}
	l := Lock{Target: target, Owner: fields["owner"], Name: fields["name"]}
	var errs [3]error
	l.TakenAt, errs[0] = time.Parse(time.RFC3339, fields["taken_at"])
	l.Until, errs[1] = time.Parse(time.RFC3339, fields["until"])
	l.Below, errs[2] = strconv.ParseBool(fields["below"])
	if !ok || l.Owner == "" || errors.Join(errs[:]...) != nil {
		return Lock{}, fmt.Errorf("%s: %w", file, ErrFormat)
	}
	return l, nil
}
