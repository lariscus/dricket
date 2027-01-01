# Roadmap

Open work only, in order, worked top to bottom. An item leaves this file
when it enters changelog.md or decisions.md. Ids are `R-<n>`, unique
across roadmap and changelog. The stages v0 to v2 in docs/CONCEPT.md map to
the items below; milestone numbers are not used.

## Now

(nothing — see ## Later)

## Later
- R-21 `add` from a complete document (stage, extension fields, body in one commit) — owner request, follow-up of `put`; the name `add -F` is taken by the description file, so it needs another flag.
- R-22 `validate` replays history with the stage list as of each commit — follow-up of configurable stages; replay currently skips stage membership instead.
- R-28 Write path through plumbing for local stores (temporary index, `hash-object`, `update-index`, `write-tree`, `commit-tree`, `update-ref <ref> <new> <old>`): about six git processes instead of twelve and no private working copy. Feasible, see ADR-0014; needs its own ADR (publish and recovery code of ADR-0010, signing) — owner decision, trigger: writes measured too slow.
- R-29 Remaining per-ticket and per-store git calls on reads: `leases` runs one `git log` per claimed ticket (batch it), and the `origin` lookup could merge into one `git config` read (needs `insteadOf` handling) — trigger: measured slowness on a store with many claims.
- R-34 The publication lock ends up in the wrong place when `dk commit` or `dk doc` runs in a subfolder of a store's checkout: git answers with a path relative to the checkout root, dk reads it relative to its own folder, creates `<subfolder>/.git/dricket-publish.lock` and so does not wait for others. Older than v0.6.3 — trigger: owner decision.
- R-35 Read `dricket.toml` once per command instead of once for discovery and once for the configuration (one process less for most commands on a local store). Left out of the process saving because another process can move `main` in between — trigger: owner decision.
- R-36 With `core.autocrlf=true` (the default of Git for Windows) a write right after `dk commit` on a local store needs two to four attempts: adopting the commit writes the checkout with the user's setting, the publication merges with `core.autocrlf=false` and git reports the fresh file as a local change until its index is refreshed about a second later. The write succeeds, but costs 13 more processes and a wait per attempt. An old bug, found by the write process budget test on the Windows runner; a fix needs one line ending rule for both places.
- R-38 Private worktree whose registration is gone (folder kept, `.git/worktrees/<id>` deleted): `worktree add` fails with "already exists" — follow-up of the stale-registration heal; trigger: seen in the field.
- R-23 Windows CI job is configured but unproven on a hosted runner; confirm green, then document the supported git range and CRLF/long-path handling (owner request, Drey list).

Each has a trigger; without it nothing is built. See "Deliberately deferred" in docs/CONCEPT.md.
- R-6 Lamport or hybrid clocks — trigger: offline writing or multiple refs.
- R-7 Local cache or daemon — trigger: measured slowness.
- R-8 Messages between agents (`messages/<recipient>/`) — trigger: cases that comments do not cover.
- R-9 Lease service as a hybrid — trigger: Git contention not tolerable in the spike.

## Open risks
- Contention measured locally at ~100x assumed load (spike passed); repeat a shorter run against the real host.
- Merge gate for epoch trailers may not exist on the chosen host.
- Credentials for non-developer frontend users are undecided.
- Name and trademark checks beyond npm, PyPI and crates.io are open.
- GPL and bundling inside a proprietary frontend needs counsel (ADR-0003).
