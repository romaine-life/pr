# pr

The PR engine the house's pull-request tools and strip-owner run on: one fixed read of a pull
request's state, waits on its CI, its hand-over to anvil, a loop keeping open PRs fresh,
following a merged PR through its release and apply to delivered, and the strip's record of
each.

- **pull-request** (ix/pull-request) is its command line: `status`, `watch`,
  `ready`, `merge`, and the PR programs that become its subcommands.
- **strip-owner** follows each handed-over PR to delivered with it (`Look`, `ApplyReport`,
  `PCReport`), reading each repository's suites (its `ci-` topics), what applies it (the
  `nas` and `applier-<service>.<where>` topics) and which repositories a release's take-up
  reaches (the `no-take-up` topic) from its topics on Forgejo, never a list of repositories
  ([PIPT-78](https://openproject.home.romaine.life/wp/PIPT-78)). A repository on the suites
  takes a release up by anvil's bump, one commit on its default branch, so strip-owner
  starts nothing for it: it waits until that branch's `go.mod` requires the version or newer,
  and tells anvil's comment on the landed PR when it couldn't write the bump
  ([MQ-8](https://openproject.home.romaine.life/wp/MQ-8)). One off the suites still has its
  own `dispatch.yml` started and its take-up PR followed. An app release whose commit carries
  anvil's `anvil / delivery` status is delivered by its landing's batch
  ([MQ-11](https://openproject.home.romaine.life/wp/MQ-11)): its complete draft waits while the
  status is pending, its install follows the batch's `deliver.yml` run in pipeline-templates
  that the status links, each PC's result read from its at-update's answer for that release,
  and a failed status leaving the draft unpublished is told.
- **strip** reads what changed on a PR (`Changed`), and **repo-read** reads repositories
  through it.

A PR in a set (pull requests of different repositories that land as one, linked by Forgejo's
issue dependencies; [MQ-13](https://openproject.home.romaine.life/wp/MQ-13),
[MQ-27](https://openproject.home.romaine.life/wp/MQ-27)) is read as anvil reads it, through
forgejo-api's `set`. Its Forgejo status lists the set: every member, the
root first, with its state, whether it is in anvil's line, its head, what it depends on,
the set's test (`anvil / group`) on that head and what anvil says of it; a
repository without `anvil-sets` gets its links listed instead. `land::queue_stop` is
`queue_problem` with the set: the set's test failing stops every member at once, so it is one
notice, the same from each member, found on the root's head, naming the set, and strip-owner
tells it once.

It reads Forgejo through [forgejo-api](https://forgejo.romaine.life/ix/forgejo-api),
the cluster through [cluster](https://forgejo.romaine.life/ix/cluster), and writes the
strip's state through [strip-protocol](https://forgejo.romaine.life/ix/strip-protocol);
its tests run a strip-owner server in process from
[strip-store](https://forgejo.romaine.life/ix/strip-store). It was agent-tools' `pr`
package until shared packages got repositories of their own
([AGT-85](https://openproject.home.romaine.life/wp/AGT-85),
[AHT-258](https://openproject.home.romaine.life/wp/AHT-258)).

## Using it

**C** (`include/pr.h`, a component of the ix world, [ORD-321](https://openproject.home.romaine.life/wp/ORD-321),
[ORD-333](https://openproject.home.romaine.life/wp/ORD-333),
[ORD-334](https://openproject.home.romaine.life/wp/ORD-334)). It replaced the Rust crate, which is in
this repository's history up to the port; the Go package before it went with
[ORD-50](https://openproject.home.romaine.life/wp/ORD-50) (v0.1.54 is its last tag). A world
component builds it in through Ammon, beside ix/base, ix/decl, ix/forgejo-api, ix/cluster and
ix/strip-protocol. Each Rust module is a C file of the same name, keeping its answers, writes and
error wording; `pr_error_text(&err)` is the Rust's words.

## Testing

The C suite (`test/*_test.c`), against stand-in servers and files in a temporary folder; nothing
reaches Forgejo, the cluster or the live strip.

Where the C differs from the Rust:

- GitHub is not read: a GitHub repository's take-up (`Upstream`), its install and its work
  package are told as unreadable, and a release named by a commit never carries a take-up.
- A PC's installed tools are not read from its at-update (`read_installed` fails, saying so):
  the C pr finds no process or program by name. A look whose `installed` fails goes on, and only
  a target at its install step that its run doesn't deliver to the PCs waits on it
  ([ORD-1091](https://openproject.home.romaine.life/wp/ORD-1091)).
- An app on the home cluster still before the change is asked a refresh of Argo CD once, through
  the look's `refresh`, since that Argo CD reads Git only on Forgejo's push webhook
  ([ORD-1091](https://openproject.home.romaine.life/wp/ORD-1091)). The target keeps the ask
  (`refreshes`) and waits while Argo CD refreshes. A refresh that came and went with the app
  still before the change, or that the cluster refused, is a problem ("Argo CD refresh didn't
  reach main") with Argo CD's events, read once through `events`, and is never asked again.
- A malformed `release.toml`, a PC's `machine/state.json` or an at-update list is worded as
  ix/decl and tomlc17 word it.
- Text that isn't UTF-8 keeps its bytes where the Rust showed U+FFFD.
- A workflow file is read by libyaml itself into go-yaml's nodes, as the Rust did: go-yaml's
  scanner, a modified port of libyaml, words some parse errors differently, and the file
  skipped.c reads is one Forgejo already parsed with go-yaml.

## Shipping

A library: the `release-module` topic tags each merge that changes the code, and a world
component takes it by that tag.
