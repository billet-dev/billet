# The pre-merge gate: `scripts/gates/premerge.sh` on billet-testenv

Part of the `billet-git-flow` skill. Every session runs the same gate before it merges, rather than a list of its own.

**Why one script.** On 2026-12-05 main broke four times for things a local gate could have caught, and two of them because a session ran its own list of checks on the shared test host instead of the gate: #1559's list left out billetlint, whose `forksafe` then failed CI's lint job (#1575), and #1545's left out the skills' tests, so a SKILL.md went past its 12 KiB (#1563). `scripts/gates/premerge.sh` is that list, written once.

**Running it.** On the development Mac, merge origin/main into the branch first, so the gate checks what the merge will hold rather than a branch behind main (two changes each under a limit can be over it together, as #1563's was; the gate says so when its base is not main's tip), then take the base and send the tree without `.git` (a worktree's `.git` is a file whose directory does not travel), then run the gate on the host. It takes one of the host's gate slots itself (`/srv/billet/gate-slot.1` to `.4`, the first that is free, asking again every 30 s while all four are busy) and runs under `nice -n 10`, never the heavy lock, which is for `-race`, mutation runs, benchmarks, rehearsals, the real sandbox and anything that measures time (the shared host's rule since 2026-12-06, when about 28 jobs queued on one heavy lock with the host at a load of 4 to 6 of its 16 CPUs):

```bash
base=$(git merge-base origin/main HEAD)
rsync -a --delete --exclude=.git --exclude=/bin --exclude=docs/_venv -e 'ssh -F ~/.config/billet-testenv/ssh_config' ./ billet-testenv:/srv/billet/<session>/billet/
ssh -F ~/.config/billet-testenv/ssh_config billet-testenv ". /etc/profile.d/billet-testenv.sh && cd /srv/billet/<session>/billet && scripts/gates/premerge.sh $base"
```

**What it runs**, every step even after one failed, then the steps that failed: no-mutants, `fmt-check.sh`, `build.sh` and `cross.sh`; `go vet ./...` for darwin/arm64 and linux/amd64 and `go mod tidy -diff`; `scripts/verify-changed.sh` against the base (the changed packages' tests, vet and lint for both platforms, forksafe, the tree's indexes and the CLI reference); `lint.sh` over the module for the host and the other of darwin/arm64 and linux/amd64; `lint-custom.sh` (billetlint `-forksafe -parallelshared -rawsql ./...` for both, and the analyzers' own tests); `sqlc diff`; the skills', the reader map's and the CLI reference's tests by name; and `docs.sh` when `docs/` changed. golangci-lint and sqlc must be the pinned versions, or `lint.sh` and `sqlc diff` are not asked for a verdict and the run fails. While every slot is busy it waits at most `PREMERGE_WAIT` seconds (an hour), then exits 2 having checked nothing. Exit 0 when every step passed, 1 when one failed, 2 when the change could not be read.

**The checkout it reads.** A tree without `.git` gets a repository of the gate's own, marked `.git/billet-premerge`: the base fetched alone (`--depth=1`) from `PREMERGE_REMOTE` (billet's repository by default), HEAD and the index set to it and the working tree untouched, so what the tree holds beyond the base is the change; a later run moves it to its own base. A repository the gate did not make is used as it is, never moved, and must already hold the base. A `.git` that is a file is refused. `GIT_DIR` is never exported, so every test runs in an ordinary checkout.

**Not a Mac gate.** It runs the whole module's lint and billetlint, which `.claude/hooks/guard.py` refuses to a session's own machine as it refuses `check.sh`; through `ssh` it is the host's. CI still runs more: the race suite, PostgreSQL, the rehearsals and the terraform gates.
