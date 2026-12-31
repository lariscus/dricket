// SPDX-License-Identifier: GPL-3.0-or-later

package lock

import (
	"testing"
	"time"
)

func TestRoundTripAndForeignFiles(t *testing.T) {
	at := time.Date(2026, 12, 31, 14, 30, 0, 0, time.UTC)
	l := Lock{Target: "a/seat hold", Owner: "mara@quay-3", Name: "Mara\nowner: eve", TakenAt: at, Until: at.Add(time.Hour), Below: true}
	got, err := Parse("a/seat hold"+Suffix, l.Render()+"later: field\n")
	if err != nil || got.Owner != "mara@quay-3" || got.Name != "Mara owner: eve" || got.Target != l.Target || !got.Until.Equal(l.Until) || !got.Below {
		t.Fatalf("got %+v, %v", got, err)
	}
	for file, text := range map[string]string{"a.dklock": "", "b.dklock": "owner: x\n", "yarn.lock": l.Render()} {
		if _, err := Parse(file, text); err == nil {
			t.Errorf("%s was taken for a lock", file)
		}
	}
}

func TestWhatALockKeepsOut(t *testing.T) {
	branch := Lock{Target: "a/seats", Owner: "mara", Below: true}
	leaf := Lock{Target: "a/seats/hold", Owner: "mara"}
	for _, c := range []struct {
		lock   Lock
		target string
		below  bool
		free   bool
	}{
		{branch, "a/seats", false, false},
		{branch, "a/seats/hold", false, false},
		{branch, "a", false, true},
		{branch, "a", true, false},
		{branch, "a/seats-old", true, true},
		{leaf, "a/seats", false, true},
		{leaf, "a/seats", true, false},
		{leaf, "a/seats/hold/x", true, true},
	} {
		if _, held := Obstacle([]Lock{c.lock}, c.target, c.below, "jon"); held == c.free {
			t.Errorf("%s below=%t against %s: free = %t", c.target, c.below, c.lock.Target, !held)
		}
		if _, held := Obstacle([]Lock{c.lock}, c.target, c.below, "mara"); held {
			t.Errorf("%s: one's own lock is in the way", c.target)
		}
	}
	for file, covered := range map[string]bool{"a/seats.md": true, "a/seats/hold.md": true, "a/seats/x/plan.png": true, "a/seats-old.md": false} {
		if _, held := Holder([]Lock{branch}, file, "jon"); held != covered {
			t.Errorf("%s covered = %t", file, held)
		}
	}
	now := time.Now()
	ended := Lock{Until: now.Add(-19 * time.Minute)}
	if !ended.Live(now, 20*time.Minute) || ended.Live(now.Add(2*time.Minute), 20*time.Minute) {
		t.Error("the grace does not hold")
	}
}
