# ADR-0015: Documents in an ordinary checkout, and their locks

- Status: accepted
- Date: 2026-12-31

## Context
A frontend keeps a shared set of Markdown documents in a Git repository and
wants what tickets have: one editor at a time, decided by a push, with no
server. Tickets are written by commands into a private copy. Documents are
written by people in their own checkout, for hours, with several files open.

## Options considered
1. Lock and publish through the ticket write path (`Store.Write`): reuses the
   loop, but keeps a second clone of the repository, carries text through it,
   loses file modes and filters, and needs a second way back into the checkout.
   A prototype did this and could lose track of what the user's text was based
   on when the process died at the wrong moment.
2. Build the commit from Git's parts in the checkout's repository
   (`read-tree`, `update-index`, `write-tree`, `commit-tree`, `push`): no copy,
   what is published is what `git add` would store. Chosen.
3. Locks on a branch of their own: a cleaner history, but lock and text could
   no longer be checked in one step.
4. Take the claim out of the ticket code and share it: it is tied to size,
   stage and log in the ticket's front matter. Only the grace is shared.

## Decision
`dk doc` works on the checkout around the working directory, its `origin` and
its branch. A lock is a small file `<name>.dklock` beside the document; with
`below: true` it covers the folder of that name too. Publishing takes all
changes or none, compares every file with the version the user started from and
refuses while somebody else holds a lock. The format is in docs/protocol.md.

- **A lock is a courtesy, the comparison is the guarantee.** Publishing needs
  no lock, so an expired one never strands work. That is why a lock has no
  epoch.
- **An open conflict stops everything from coming in,** as with git itself.
  Anything more lenient can later turn back somebody else's text unnoticed.
- **The user's working tree is never overwritten** where it has text that is
  not published. `git merge --ff-only` moves it, with the index prepared.
- **What the user's text includes** is written to `dricket-settled.json` in the
  Git directory before a push, and when a conflict is resolved. If the process
  dies right after the push, the next one still knows its own text.

## Consequences
- Every lock is a commit on the shared branch. A frontend extends rarely.
- The server must accept direct pushes to that branch.
- A checkout with commits of the user's own is left alone until those are
  pushed.
- Clocks that differ by more than the 20 minutes of grace take a lock over too
  early. No text is lost by that; the comparison still holds.
- Somebody who pushes with git ignores locks. Their change shows up as an
  ordinary change or conflict.
