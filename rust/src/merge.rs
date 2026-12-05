//! merge-watch (merge.go).

use std::io::Write;
use std::sync::RwLock;
use std::time::{Duration, Instant};

use crate::gh::{Ref, gh_json, runs, short};
use crate::gore::say;
use crate::{Error, Result};

/// The wait between merge-watch's polls; settable so tests needn't wait.
pub(crate) static MERGE_EVERY: RwLock<Duration> = RwLock::new(Duration::from_secs(60));

gojson::go_struct! {
    struct MergeView as "pr.mergeView" {
        pub state: String = "state" as "string",
        pub is_draft: bool = "isDraft" as "bool",
        pub review_decision: String = "reviewDecision" as "string",
        pub merge_state_status: String = "mergeStateStatus" as "string",
        pub auto_merge_request: serde_json::Value = "autoMergeRequest" as "interface {}",
        pub head_ref_oid: String = "headRefOid" as "string",
        pub base_ref_name: String = "baseRefName" as "string",
    }
}

/// Merges a handed-over PR once it is approved and green, where the repo has no auto-merge,
/// so the reviewer's approval is the merge. Each poll: merged returns true; closed unmerged
/// is ErrClosed. Otherwise it merges (squash, delete the branch, never admin) when the
/// review decision is APPROVED, the PR isn't a draft, and the merge state is CLEAN (every
/// required check passed, the branch is current, no conflict); a branch BEHIND its base is
/// updated and the wait goes on with the new head. Where auto-merge is armed it only waits
/// for GitHub, except that GitHub fires within a minute of approved and CLEAN, so after
/// three polls saying it hasn't, the merge is ours, the same squash it would do. dry_run
/// prints one poll and what it would do.
pub fn merge_watch(r: &Ref, timeout: Duration, dry_run: bool, w: &mut dyn Write) -> Result<bool> {
    let deadline = Instant::now() + timeout;
    let mut armed_clean = 0;
    loop {
        let v: MergeView = gh_json(&[
            "pr",
            "view",
            &r.n(),
            "--repo",
            &r.repo,
            "--json",
            "state,isDraft,reviewDecision,mergeStateStatus,autoMergeRequest,headRefOid,baseRefName",
        ])?;
        let armed = !v.auto_merge_request.is_null();
        let review = if v.review_decision.is_empty() {
            "NONE"
        } else {
            &v.review_decision
        };
        let line = format!(
            "{} {r} head={} state={} draft={} review={review} merge={} auto-merge={armed}",
            crate::apply::stamp(),
            short(&v.head_ref_oid),
            v.state,
            v.is_draft,
            v.merge_state_status
        );
        match v.state.as_str() {
            "MERGED" => {
                say!(w, "{line}: merged\n");
                return Ok(true);
            }
            "CLOSED" => {
                say!(w, "{line}: closed unmerged\n");
                return Err(Error::closed());
            }
            _ => {}
        }
        let approved_clean =
            v.review_decision == "APPROVED" && !v.is_draft && v.merge_state_status == "CLEAN";
        if armed && (!approved_clean || armed_clean < 3) {
            if approved_clean {
                armed_clean += 1;
            } else {
                armed_clean = 0;
            }
            say!(w, "{line}: auto-merge armed, waiting for GitHub\n");
        } else if v.is_draft || v.review_decision != "APPROVED" {
            say!(w, "{line}: waiting for approval\n");
        } else if v.merge_state_status == "CLEAN" {
            say!(w, "{line}: approved and green, merging\n");
            if dry_run {
                return Ok(false);
            }
            let sha = crate::github::check_sha(&v.head_ref_oid)?;
            runs(&[
                "pr",
                "merge",
                &r.n(),
                "--repo",
                &r.repo,
                "--squash",
                "--delete-branch",
                "--match-head-commit",
                &sha,
            ])?;
            return Ok(true);
        } else if v.merge_state_status == "BEHIND" {
            say!(w, "{line}: behind {}, updating\n", v.base_ref_name);
            if dry_run {
                return Ok(false);
            }
            if let Err(e) = runs(&["pr", "update-branch", &r.n(), "--repo", &r.repo]) {
                say!(w, "update failed: {e}\n");
            }
        } else {
            say!(
                w,
                "{line}: approved, waiting for checks ({})\n",
                v.merge_state_status
            );
        }
        if dry_run {
            return Ok(false);
        }
        if Instant::now() >= deadline {
            return Err(Error::new("gave up without a merge"));
        }
        std::thread::sleep(*MERGE_EVERY.read().unwrap_or_else(|e| e.into_inner()));
    }
}
