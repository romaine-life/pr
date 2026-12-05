//! What a failed read means, and keeping open PRs fresh (fresh.go).

use std::io::Write;

use crate::Result;
use crate::gh::{Ref, gh_json, runs, short};
use crate::gore::{now_format, say};
use crate::note::note;
use crate::status::read;

/// What a failed read says about the PR.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Failure {
    /// A read that failed while the host answers; the PR is read again later.
    Unread,
    /// A PR that no longer exists, which no retry can change.
    Gone,
    /// Forgejo not answering, so nothing is known about the PR.
    Unreachable,
}

/// Says what err, from reading r, means. A not-found is the PR gone only when Forgejo
/// answers and a second read of the PR itself misses too, since a read makes several calls
/// and any of them can be the 404.
pub fn diagnose(r: &Ref, err: &crate::Error) -> Failure {
    if !r.on_forgejo() {
        // A repo it can't resolve is an account that can't see it, not a PR gone.
        if err
            .to_string()
            .contains("Could not resolve to a PullRequest")
        {
            return Failure::Gone;
        }
        return Failure::Unread;
    }
    if err.is_forgejo(forgejo::Kind::Unreachable) {
        return Failure::Unreachable;
    }
    if !err.is_forgejo(forgejo::Kind::NotFound) {
        return Failure::Unread;
    }
    let Ok(c) = forgejo::Client::new() else {
        return Failure::Unread;
    };
    confirm_gone(&c, r)
}

pub(crate) fn confirm_gone(c: &forgejo::Client, r: &Ref) -> Failure {
    if !c.answers() {
        return Failure::Unreachable;
    }
    match c.pr(&r.repo, r.number) {
        Err(e) if e.kind() == forgejo::Kind::NotFound => Failure::Gone,
        Err(e) if e.kind() == forgejo::Kind::Unreachable => Failure::Unreachable,
        _ => Failure::Unread,
    }
}

/// Reads a PR again for the strip. With update it also keeps the PR fresh: it updates a
/// branch behind the default branch and flags one that conflicts, leaving stacked PRs (base
/// not the default branch) alone. strip-owner updates only when the base has moved, never
/// because a session came back to a PR it read long ago.
pub fn refresh(r: &Ref, update: bool) -> Result<()> {
    read(r, "", false, &mut std::io::sink())?;
    if !update {
        return Ok(());
    }
    let stamp = || now_format("15:04:05");
    if r.on_forgejo() {
        crate::forgejo_read::forgejo_fresh(r, &mut std::io::stderr(), &stamp);
        return Ok(());
    }
    github_fresh(r, &mut std::io::stderr(), &stamp)
}

gojson::go_struct! {
    struct MergeCommit as "struct { Oid string \"json:\\\"oid\\\"\" }" {
        pub oid: String = "oid" as "string",
    }
}

gojson::go_struct! {
    struct FreshView as "struct { State string; MergeStateStatus string \"json:\\\"mergeStateStatus\\\"\"; BaseRefName string \"json:\\\"baseRefName\\\"\"; HeadRefOid string \"json:\\\"headRefOid\\\"\"; MergeCommit *struct { Oid string \"json:\\\"oid\\\"\" } \"json:\\\"mergeCommit\\\"\" }" {
        pub state: String = "State" as "string",
        pub merge_state_status: String = "mergeStateStatus" as "string",
        pub base_ref_name: String = "baseRefName" as "string",
        pub head_ref_oid: String = "headRefOid" as "string",
        pub merge_commit: Option<MergeCommit> = "mergeCommit" as "*struct { Oid string \"json:\\\"oid\\\"\" }",
    }
}

gojson::go_struct! {
    pub(crate) struct DefaultBranch as "struct { DefaultBranch string \"json:\\\"default_branch\\\"\" }" {
        pub default_branch: String = "default_branch" as "string",
    }
}

pub(crate) fn github_fresh(r: &Ref, w: &mut dyn Write, stamp: &dyn Fn() -> String) -> Result<()> {
    let pr: FreshView = gh_json(&[
        "pr",
        "view",
        &r.n(),
        "--repo",
        &r.repo,
        "--json",
        "state,mergeStateStatus,baseRefName,headRefOid,mergeCommit",
    ])?;
    match pr.state.as_str() {
        "MERGED" => {
            let oid = pr
                .merge_commit
                .as_ref()
                .map_or("-".to_string(), |m| short(&m.oid));
            note(r, "merged", &format!("merged as {oid}"), "", "");
            return Ok(());
        }
        "CLOSED" => {
            note(r, "closed", "closed without merge", "", "");
            return Ok(());
        }
        _ => {}
    }
    match pr.merge_state_status.as_str() {
        "BEHIND" => {
            let repo: Result<DefaultBranch> = gh_json(&["api", &format!("repos/{}", r.repo)]);
            if repo
                .as_ref()
                .map_or(true, |repo| pr.base_ref_name != repo.default_branch)
            {
                say!(
                    w,
                    "{} {r} behind {}, stacked: left alone\n",
                    stamp(),
                    pr.base_ref_name
                );
                return Ok(());
            }
            say!(w, "{} {r} behind {}: updating\n", stamp(), pr.base_ref_name);
            runs(&["pr", "update-branch", &r.n(), "--repo", &r.repo])?;
        }
        "DIRTY" => {
            say!(
                w,
                "{} {r} conflicts with {}: needs a rebase\n",
                stamp(),
                pr.base_ref_name
            );
            note(
                r,
                "conflict",
                &format!("rebase onto {}", pr.base_ref_name),
                "",
                "",
            );
        }
        _ => {}
    }
    Ok(())
}
