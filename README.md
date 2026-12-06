# pr

The PR engine the house's pull-request tools and strip-owner run on: one fixed read of a pull
request's state, waits on its CI, its hand-over to merge-queue, a loop keeping open PRs fresh,
following a merged PR through its release and apply to delivered, and the strip's record of
each.

- **pull-request** (ordos/pull-request) is its command line: `status`, `watch`,
  `ready`, `merge`, and the PR programs that become its subcommands.
- **strip-owner** follows each handed-over PR to delivered with it (`Look`, `ApplyReport`,
  `PCReport`), reading each repository's suites (its `ci-` topics), what applies it (the
  `nas` and `applier-<service>.<where>` topics) and which repositories a release's take-up
  reaches (the `no-take-up` topic) from its topics on Forgejo, never a list of repositories
  ([PIPT-78](https://openproject.home.romaine.life/wp/PIPT-78)). A repository on the suites
  takes a release up by merge-queue's bump, one commit on its default branch, so strip-owner
  starts nothing for it: it waits until that branch's `go.mod` requires the version or newer,
  and tells merge-queue's comment on the landed PR when it couldn't write the bump
  ([MQ-8](https://openproject.home.romaine.life/wp/MQ-8)). One off the suites still has its
  own `dispatch.yml` started and its take-up PR followed. An app release whose commit carries
  merge-queue's `merge-queue / delivery` status is delivered by its landing's batch
  ([MQ-11](https://openproject.home.romaine.life/wp/MQ-11)): its complete draft waits while the
  status is pending, its install follows the batch's `deliver.yml` run in pipeline-templates
  that the status links, each PC's result read from its at-update's answer for that release,
  and a failed status leaving the draft unpublished is told.
- **strip** reads what changed on a PR (`Changed`), and **repo-read** reads repositories
  through it.

A PR in a set (pull requests of different repositories that land as one, linked by Forgejo's
issue dependencies; [MQ-13](https://openproject.home.romaine.life/wp/MQ-13),
[MQ-27](https://openproject.home.romaine.life/wp/MQ-27)) is read as anvil reads it, through
forgejo-api's `set`. Its Forgejo status lists the set (the Rust crate only): every member, the
root first, with its state, whether it is in merge-queue's line, its head, what it depends on,
the set's test (`merge-queue / group`) on that head and what merge-queue says of it; a
repository without `anvil-sets` gets its links listed instead. `land::queue_stop` is
`queue_problem` with the set: the set's test failing stops every member at once, so it is one
notice, the same from each member, found on the root's head, naming the set, and strip-owner
tells it once.

It reads Forgejo through [forgejo-api](https://forgejo.romaine.life/ordos/forgejo-api),
the cluster through [cluster](https://forgejo.romaine.life/ordos/cluster), and writes the
strip's state through [strip-protocol](https://forgejo.romaine.life/ordos/strip-protocol);
its tests run a strip-owner server in process from
[strip-store](https://forgejo.romaine.life/ordos/strip-store). It was agent-tools' `pr`
package until shared packages got repositories of their own
([AGT-85](https://openproject.home.romaine.life/wp/AGT-85),
[AHT-258](https://openproject.home.romaine.life/wp/AHT-258)).

## Two languages, for now

The package is also a Rust crate, `pr` in `rust/`, ported from the Go one function at a time
and compared with it ([ATT-134](https://openproject.home.romaine.life/wp/ATT-134), part of the
world's move to Rust, [ATT-52](https://openproject.home.romaine.life/wp/ATT-52)). One module per
Go file, each keeping the Go's answers, writes and error wording; Go's standard library comes
from the shared crates (gostrings, gopath, goos, gotime, goflag, gojson). pull-request,
repo-read, menu-save, work-item-management and strip-owner stay on the Go package until each
converts; the last of them to move removes the Go here, the recorder staying under `testdata`.

The crate's own pieces of Go's libraries beyond the standard one: x/mod/semver's `IsValid` and
`Compare` (`gosemver.rs`), and yaml.v3's decode of a workflow file (`goyaml.rs`): libyaml itself
(libyaml-rs, which go-yaml ports) read into go-yaml's nodes and decoded by go-yaml's own rules.

## Using it

```text
require forgejo.romaine.life/ordos/pr v0.1.0
```

```toml
pr = { git = "https://forgejo.romaine.life/ordos/pr", tag = "<the latest release tag>" }
```

## Testing

`go test ./...`, against `httptest` servers and an in-process strip; nothing reaches Forgejo,
the cluster or the live strip. `cargo test` runs the crate's own tests.

The comparison of the two: with `CMP_DIR` set to an empty folder, `go test -run 'TestCompare'
.` records Go's answers there, and `cargo test --lib compare` (with the same `CMP_DIR`) runs
each case through the crate and prints any difference.

- `compare_test.go`: 76 functions over fixed edge cases and a seeded fuzz, 92,216 cases:
  statuses and their runs, checks, logs and the lines that say why a step failed, jobs, needs,
  reruns and their dependents, times, workflow files (yaml.v3's decode, `if:` and `needs:`,
  triggers, titles, push filters), versions and go.mod requirements, topics, GitHub's checks,
  state, Wiz findings and plans, apply runs, each PC's word in a delivery log, and the commits
  that hold a merge.
- `compare_deliver_test.go`: 600 seeded worlds (a repo's releases, tags, statuses, runs,
  jobs and their logs, workflow and go.mod files, topics, downstream repos, merge-queue's
  comments, take-up PRs, cluster apps, appliers' reports and the PCs' installs) that a scripted
  Forge answers from, each followed through three looks of `Look.Advance`, then `Rerun`,
  `RerunOpen`, `MergedNote` and `Ticket`, with every write (dispatch, rerun, cancel, branch
  update) compared too.
- `compare_http_test.go`: 200 seeded Forgejo sites (a PR's head statuses, runs, jobs and
  their steps, job logs that read, are missing or fail, workflow files, the organization's
  runners and their jobs) served by path from a stand-in, against which `logs` (a read, one
  step, an attempt, a job by name, a follow), `times`, `runners`, `rerun`, the CI queue and the
  failed checks' lines run: 5,000 calls, what each printed and answered compared, with every
  write and any request Go didn't make. The Rust stand-in answers from Go's transcript.

Every answer is Go's, on Windows and on Linux, except:

- A malformed workflow file: go-yaml's scanner, a modified port of libyaml, words some parse
  errors differently, and refuses a stray tab after the first document that libyaml never
  reads. No file go-yaml reads is refused here, and skipped.go reads only a workflow file
  Forgejo made a run from, which Forgejo parsed with go-yaml.
- Go walks a map in no set order where `newestRuns` keeps each check's newest run, and where
  skipped.go matches a job to its workflow's: the crate walks them in first-seen and file order.
  Every caller of `newestRuns` sorts its result.
- A string cut inside a character (`truncate`) or a log line that isn't UTF-8 in a printed read
  (status, apply's failed jobs) shows U+FFFD where Go writes the bytes; logs read by
  `pull-request logs` and the failed checks keep their bytes.
- A program's combined output (`git fetch`, `nudge pr add`) is its standard output then its
  standard error, not interleaved as they were written.
- Linear is reached with netclient set to Go's one attempt and 15 seconds, so a failure to
  connect is worded as netclient words it.

## Shipping

A library: the `release-module` topic in
[pipeline-templates](https://forgejo.romaine.life/romaine-life/pipeline-templates)' `fleet.json`
tags each merge that changes the code, and every fleet repository whose `go.mod` requires it
gets a take-up. Forgejo pushes it to its public GitHub copy, which `proxy.golang.org` serves to
builds outside CI.
