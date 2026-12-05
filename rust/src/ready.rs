//! Handing a PR over (ready.go), the write side of status.

use std::io::Write;
use std::process::Command;
use std::sync::RwLock;
use std::time::Duration;

use crate::gh::{Ref, gh_json, head_sha, run, runs};
use crate::gore::{say, text, trim};
use crate::queue::{QueueOptions, queue_for_review};
use crate::status::{read, status};
use crate::{Error, Kind, Result};

/// How many polls of MOVE_EVERY a branch update is given to move the head; settable so
/// tests needn't wait.
pub(crate) static MOVE_TRIES: RwLock<u32> = RwLock::new(30);
pub(crate) static MOVE_EVERY: RwLock<Duration> = RwLock::new(Duration::from_secs(3));

/// update-branch returns before the merge commit lands; waiting for the head to move keeps
/// a watch from reading the old head's settled checks.
pub(crate) fn wait_for_head_to_move(r: &Ref, before: &str) {
    let tries = *MOVE_TRIES.read().unwrap_or_else(|e| e.into_inner());
    for _ in 0..tries {
        if let Ok(sha) = head_sha(r)
            && sha != before
        {
            return;
        }
        std::thread::sleep(*MOVE_EVERY.read().unwrap_or_else(|e| e.into_inner()));
    }
}

/// pull-request ready's switches.
#[derive(Clone, Debug, Default)]
pub struct ReadyOptions {
    pub local_dir: String,
    pub auto_merge: bool,
    pub dry_run: bool,
    /// When set, is posted on every Wiz finding with no disposition, so handing over past
    /// one leaves its reason on the record.
    pub accept_findings: String,
    pub queue: QueueOptions,
}

gojson::go_struct! {
    struct ReadyView as "struct { State string; IsDraft bool \"json:\\\"isDraft\\\"\"; HeadRefName string \"json:\\\"headRefName\\\"\"; BaseRefName string \"json:\\\"baseRefName\\\"\"; HeadRefOid string \"json:\\\"headRefOid\\\"\"; ReviewDecision string \"json:\\\"reviewDecision\\\"\" }" {
        pub state: String = "State" as "string",
        pub is_draft: bool = "isDraft" as "bool",
        pub head_ref_name: String = "headRefName" as "string",
        pub base_ref_name: String = "baseRefName" as "string",
        pub head_ref_oid: String = "headRefOid" as "string",
        /// Empty where the base requires no review.
        pub review_decision: String = "reviewDecision" as "string",
    }
}

gojson::go_struct! {
    struct Compare as "struct { BehindBy int \"json:\\\"behind_by\\\"\" }" {
        pub behind_by: i64 = "behind_by" as "int",
    }
}

gojson::go_struct! {
    struct AutoMerge as "struct { AllowAutoMerge bool \"json:\\\"allow_auto_merge\\\"\" }" {
        pub allow_auto_merge: bool = "allow_auto_merge" as "bool",
    }
}

/// Hands a PR over, the write side of status. In order: refuse if the local checkout has
/// commits the remote lacks; update the branch when it is behind its base; wait for the
/// checks on the resulting head to settle; refuse if any check failed; mark the PR ready;
/// unless auto_merge is off (a stacked child), arm squash auto-merge with branch deletion on
/// GitHub if the repo allows it; print status; and, not stacked, hand it to strip-owner
/// (hand), which lands it and follows it to delivered. On Forgejo a PR into the default
/// branch is handed to merge-queue instead (forgejo_ready). dry_run does the reads and
/// prints the writes it would make.
pub fn ready(r: &Ref, opt: &ReadyOptions, w: &mut dyn Write) -> Result<()> {
    if r.on_forgejo() {
        return crate::forgejo_read::forgejo_ready(r, opt, w);
    }
    let write = |w: &mut dyn Write, args: &[&str]| -> Result<()> {
        if opt.dry_run {
            say!(w, "would run: gh {}\n", args.join(" "));
            return Ok(());
        }
        runs(args).map(|_| ())
    };
    let pr: ReadyView = gh_json(&[
        "pr",
        "view",
        &r.n(),
        "--repo",
        &r.repo,
        "--json",
        "state,isDraft,headRefName,baseRefName,headRefOid,reviewDecision",
    ])?;
    if pr.state != "OPEN" {
        return Err(Error::new(format!("{r} is {}", pr.state)));
    }
    if !opt.local_dir.is_empty() {
        check_local(&opt.local_dir, &pr.head_ref_name)?;
    }

    let compare: Compare = gh_json(&[
        "api",
        &format!(
            "repos/{}/compare/{}...{}",
            r.repo, pr.base_ref_name, pr.head_ref_oid
        ),
    ])?;
    if compare.behind_by != 0 {
        write(w, &["pr", "update-branch", &r.n(), "--repo", &r.repo])?;
        if !opt.dry_run {
            wait_for_head_to_move(r, &pr.head_ref_oid);
        }
    }

    if !opt.dry_run
        && let Err(e) =
            crate::watch::watch(r, "", Duration::from_secs(30 * 60), &mut std::io::sink())
        && !e.is(Kind::NotGreen)
    {
        return Err(e);
    }

    let mut shown: Vec<u8> = Vec::new();
    let ci = match read(r, &opt.local_dir, true, &mut shown) {
        Ok(ci) => ci,
        Err(e) => {
            let _ = w.write_all(&shown);
            return Err(e);
        }
    };
    if ci.failing > 0 || ci.pending > 0 || ci.checks == 0 {
        let _ = w.write_all(&shown);
        return Err(Error::new(format!(
            "current head is not verified: checks={} pending={} failing={}; not marking ready or merging",
            ci.checks, ci.pending, ci.failing
        )));
    }
    if !ci.open_findings.is_empty() {
        if opt.accept_findings.is_empty() {
            let _ = w.write_all(&shown);
            return Err(Error::new(format!(
                "{} Wiz finding(s) have no disposition; work them, or --accept-findings \"<reason>\"",
                ci.open_findings.len()
            )));
        }
        let out = runs(&["api", "user", "--jq", ".login"])?;
        let who = trim(&text(&out));
        for id in &ci.open_findings {
            write(
                w,
                &[
                    "api",
                    "-X",
                    "POST",
                    &format!("repos/{}/pulls/{}/comments", r.repo, r.number),
                    "-f",
                    &format!(
                        "body=Accepted without a disposition ({who}): {}",
                        opt.accept_findings
                    ),
                    "-F",
                    &format!("in_reply_to={id}"),
                ],
            )?;
        }
    }
    let sha = head_sha(r)?;

    if pr.is_draft {
        write(w, &["pr", "ready", &r.n(), "--repo", &r.repo])?;
    }
    let mut armed = false;
    if opt.auto_merge {
        let repo: AutoMerge = gh_json(&["api", &format!("repos/{}", r.repo)])?;
        if repo.allow_auto_merge {
            write(
                w,
                &[
                    "pr",
                    "merge",
                    &r.n(),
                    "--repo",
                    &r.repo,
                    "--auto",
                    "--squash",
                    "--delete-branch",
                    "--match-head-commit",
                    &sha,
                ],
            )?;
            armed = true;
        } else {
            eprintln!("auto-merge is off in {}: not armed", r.repo);
        }
    }
    if let Err(e) = queue_for_review(r, &opt.queue, opt.dry_run, w) {
        eprintln!("not queued for review: {e}");
    }
    status(r, &opt.local_dir, w)?;
    // A stacked child stays the session's (auto_merge off), as on Forgejo.
    if opt.auto_merge && !opt.dry_run {
        if let Err(e) = crate::land::hand_over(r) {
            say!(w, "\nnot handed to strip-owner: {e}\n");
            return Ok(());
        }
        say!(
            w,
            "\nhanded to strip-owner: {}, and it follows it to delivered: its merge's apply passed, and any Forgejo repo that takes it up released and installed it. Nothing to wait for here.\n",
            merges_when(&pr.review_decision, armed)
        );
        crate::land::say_handed_off(w);
    }
    Ok(())
}

/// Refuses a checkout with commits origin/<head> lacks, fetching it first.
pub(crate) fn check_local(local_dir: &str, head: &str) -> Result<()> {
    let fetch = Command::new("git")
        .args(["-C", local_dir, "fetch", "-q", "origin", head])
        .output();
    match fetch {
        Ok(o) if o.status.success() => {}
        Ok(o) => {
            let mut all = o.stdout;
            all.extend_from_slice(&o.stderr);
            return Err(Error::new(format!(
                "git fetch in {local_dir}: {}",
                trim(&text(&all))
            )));
        }
        Err(e) => {
            return Err(Error::new(format!(
                "git fetch in {local_dir}: {}",
                trim(&goos::text(&e))
            )));
        }
    }
    let out = Command::new("git")
        .args([
            "-C",
            local_dir,
            "rev-list",
            "--count",
            &format!("origin/{head}..HEAD"),
        ])
        .stderr(std::process::Stdio::null())
        .output();
    let out = match out {
        Ok(o) if o.status.success() => o.stdout,
        Ok(o) => {
            return Err(Error::new(format!(
                "git rev-list in {local_dir}: {}",
                crate::gh::exit_text(&o.status)
            )));
        }
        Err(e) => {
            return Err(Error::new(format!(
                "git rev-list in {local_dir}: {}",
                goos::text(&e)
            )));
        }
    };
    let ahead = trim(&text(&out));
    if ahead != "0" {
        return Err(Error::new(format!(
            "{local_dir} has {ahead} commit(s) not on origin/{head}; push first"
        )));
    }
    Ok(())
}

/// Says what merges a handed-over GitHub PR, as github_land decides it: GitHub itself where
/// auto-merge is armed, otherwise strip-owner, once green, and once approved only where the
/// base requires a review (AHT-173: a repo requiring none merges on green).
pub(crate) fn merges_when(review_decision: &str, armed: bool) -> String {
    let who = if armed {
        "GitHub's auto-merge merges it"
    } else {
        "it merges"
    };
    match review_decision {
        "REVIEW_REQUIRED" | "CHANGES_REQUESTED" => format!("{who} once approved and green"),
        "APPROVED" => format!("{who} once green; it is approved"),
        _ => format!("{who} once green; its base requires no approval, so none is waited for"),
    }
}

#[allow(dead_code)]
fn unused() -> Result<Vec<u8>> {
    run(&[])
}
