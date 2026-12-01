# pr

The PR engine the house's pull-request tools and strip-owner run on: one fixed read of a pull
request's state, waits on its CI, its hand-over to merge-queue, a loop keeping open PRs fresh,
following a merged PR through its release and apply to delivered, and the strip's record of
each.

- **pull-request** (romaine-life/pull-request) is its command line: `status`, `watch`,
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
- **tmux-strip** reads what changed on a PR (`Changed`), and **repo-read** reads repositories
  through it.

It reads Forgejo through [forgejo-api](https://forgejo.romaine.life/romaine-life/forgejo-api),
the cluster through [cluster](https://forgejo.romaine.life/romaine-life/cluster), and writes the
strip's state through [strip-protocol](https://forgejo.romaine.life/romaine-life/strip-protocol);
its tests run a strip-owner server in process from
[strip-store](https://forgejo.romaine.life/romaine-life/strip-store). It was agent-tools' `pr`
package until shared packages got repositories of their own
([AGT-85](https://openproject.home.romaine.life/wp/AGT-85),
[AHT-258](https://openproject.home.romaine.life/wp/AHT-258)).

## Using it

```text
require forgejo.romaine.life/romaine-life/pr v0.1.0
```

## Testing

`go test ./...`, against `httptest` servers and an in-process strip; nothing reaches Forgejo,
the cluster or the live strip.

## Shipping

A library: the `release-module` topic in
[pipeline-templates](https://forgejo.romaine.life/romaine-life/pipeline-templates)' `fleet.json`
tags each merge that changes the code, and every fleet repository whose `go.mod` requires it
gets a take-up. Forgejo pushes it to its public GitHub copy, which `proxy.golang.org` serves to
builds outside CI.
