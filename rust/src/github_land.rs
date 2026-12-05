//! Handing over and landing a GitHub PR (github_land.go).

use strip_protocol::{CHECK_FAILED, CHECK_PASSED, Delivery, code, new_notice};

use crate::apply::github_stages;
use crate::fresh::refresh;
use crate::gh::{Ref, gh_json, runs, short, valid_name};
use crate::github::{check_sha, or_else};
use crate::gore::{path_base, text, trim};
use crate::hold::show_hold;
use crate::note::{FullRead, Note, current_session, record};
use crate::status::read;
use crate::{Error, Kind, Result};

gojson::go_struct! {
    struct HandView as r#"struct { State string "json:\"state\""; Title string "json:\"title\""; URL string "json:\"url\""; IsDraft bool "json:\"isDraft\""; BaseRefName string "json:\"baseRefName\"" }"# {
        pub state: String = "state" as "string",
        pub title: String = "title" as "string",
        pub url: String = "url" as "string",
        pub is_draft: bool = "isDraft" as "bool",
        pub base_ref_name: String = "baseRefName" as "string",
    }
}

gojson::go_struct! {
    struct DefaultBranch as r#"struct { DefaultBranch string "json:\"default_branch\"" }"# {
        pub default_branch: String = "default_branch" as "string",
    }
}

/// Hand on GitHub. A head is read on strip-owner's timer, since GitHub can't reach the
/// machine, so no event listener is needed. Landing is merging once the PR is approved, as
/// its base requires, and green; delivered is the merge's apply passing.
pub(crate) fn github_hand(r: &Ref) -> Result<()> {
    let p: HandView = gh_json(&[
        "pr",
        "view",
        &r.n(),
        "--repo",
        &r.repo,
        "--json",
        "state,title,url,isDraft,baseRefName",
    ])?;
    if p.is_draft {
        return Err(Error::new("a draft isn't landed"));
    }
    let repo: DefaultBranch = gh_json(&["api", &format!("repos/{}", r.repo)])?;
    if p.base_ref_name != repo.default_branch {
        return Err(Error::new(format!(
            "stacked on {}, so it isn't landed",
            p.base_ref_name
        )));
    }
    let merged = p.state == "MERGED";
    if merged {
        refresh(r, false)?;
    } else {
        record(
            r,
            "CI running",
            "handed over",
            &p.title,
            &p.url,
            &FullRead::default(),
        )?;
    }
    strip_protocol::call_discard(
        "land",
        &Note {
            repo: r.repo.clone(),
            number: r.number,
            session: current_session(),
            ..Default::default()
        },
    )?;
    let doing = if merged { "delivering" } else { "landing" };
    show_hold(&format!("{doing} {} #{}", path_base(&r.repo), r.number));
    Ok(())
}

gojson::go_struct! {
    struct Empty as "struct {}" {}
}

gojson::go_struct! {
    struct Author as "struct { Login string }" {
        pub login: String = "Login" as "string",
    }
}

gojson::go_struct! {
    struct LandReview as r#"struct { Author struct { Login string } "json:\"author\""; State string "json:\"state\"" }"# {
        pub author: Author = "author" as "struct { Login string }",
        pub state: String = "state" as "string",
    }
}

gojson::go_struct! {
    struct LandView as r#"struct { State string "json:\"state\""; Title string "json:\"title\""; URL string "json:\"url\""; Mergeable string "json:\"mergeable\""; MergeStateStatus string "json:\"mergeStateStatus\""; ReviewDecision string "json:\"reviewDecision\""; HeadRefOid string "json:\"headRefOid\""; BaseRefName string "json:\"baseRefName\""; AutoMergeRequest *struct {} "json:\"autoMergeRequest\""; Reviews []struct { Author struct { Login string } "json:\"author\""; State string "json:\"state\"" } "json:\"reviews\"" }"# {
        pub state: String = "state" as "string",
        pub title: String = "title" as "string",
        pub url: String = "url" as "string",
        pub mergeable: String = "mergeable" as "string",
        pub merge_state_status: String = "mergeStateStatus" as "string",
        pub review_decision: String = "reviewDecision" as "string",
        pub head_ref_oid: String = "headRefOid" as "string",
        pub base_ref_name: String = "baseRefName" as "string",
        pub auto_merge_request: Option<Empty> = "autoMergeRequest" as "*struct {}",
        pub reviews: Vec<LandReview> = "reviews" as r#"[]struct { Author struct { Login string } "json:\"author\""; State string "json:\"state\"" }"#,
    }
}

/// One look at a GitHub PR handed over; strip-owner lands these itself, as merge-queue does
/// Forgejo's. A conflict, a failed check, a Wiz finding with no disposition or requested
/// changes is the session's to fix, found on the head returned. Waiting for CI or an
/// approval is nobody's problem. The front PR is brought up to date with its base, and
/// merged once green and approved, unless GitHub's auto-merge is armed to do it. Never with
/// an admin override. Answers (problem, head).
pub fn github_land(r: &Ref, front: bool) -> Result<(String, String)> {
    let p: LandView = gh_json(&[
        "pr",
        "view",
        &r.n(),
        "--repo",
        &r.repo,
        "--json",
        "state,title,url,mergeable,mergeStateStatus,reviewDecision,headRefOid,baseRefName,autoMergeRequest,reviews",
    ])?;
    let none = || (String::new(), String::new());
    if p.state != "OPEN" {
        refresh(r, false)?;
        return Ok(none());
    }
    let head = check_sha(&p.head_ref_oid)?;
    let ci = read(r, "", false, &mut std::io::sink())?;
    let notice = |what: &str| new_notice(what, &p.title, &p.url).text("commit", &short(&head));
    if p.mergeable == "CONFLICTING" {
        let n = notice("Merge conflict").text("base", &p.base_ref_name).row(
            "waiting for",
            &format!(
                "a rebase onto {}, then approval and green CI",
                code(&p.base_ref_name)
            ),
        );
        return Ok((n.to_string(), head));
    }
    if ci.pending > 0 || p.mergeable == "UNKNOWN" {
        return Ok(none());
    }
    if ci.failing > 0 {
        let n = notice("CI failed")
            .text("failed", &ci.failed.join(", "))
            .row("waiting for", "a newer push, approved and green");
        return Ok((n.to_string(), head));
    }
    if !ci.open_findings.is_empty() {
        let n = notice("Wiz findings open")
            .row(
                "findings",
                &format!("{} with no disposition", ci.open_findings.len()),
            )
            .row("waiting for", "a disposition on each")
            .claude("findings", &code("pull-request status"));
        return Ok((n.to_string(), head));
    }
    if p.review_decision == "CHANGES_REQUESTED" {
        let mut latest: std::collections::HashMap<&str, &str> = std::collections::HashMap::new();
        for rv in &p.reviews {
            latest.insert(&rv.author.login, &rv.state);
        }
        let mut who: Vec<&str> = latest
            .iter()
            .filter(|(login, state)| **state == "CHANGES_REQUESTED" && valid_name(login))
            .map(|(login, _)| *login)
            .collect();
        // Sorted, as a notice that changes is told again.
        gostrings::slices::sort(&mut who);
        let n = notice("Changes requested")
            .text("by", &or_else(&who.join(", "), "a reviewer"))
            .row("waiting for", "a newer push the reviewers approve");
        return Ok((n.to_string(), head));
    }
    if !front {
        return Ok(none());
    }
    if p.merge_state_status == "BEHIND" {
        runs(&["pr", "update-branch", &r.n(), "--repo", &r.repo])?;
        return Ok(none());
    }
    if p.review_decision == "REVIEW_REQUIRED" || p.auto_merge_request.is_some() {
        return Ok(none());
    }
    if p.merge_state_status == "CLEAN" || p.merge_state_status == "HAS_HOOKS" {
        runs(&[
            "pr",
            "merge",
            &r.n(),
            "--repo",
            &r.repo,
            "--squash",
            "--delete-branch",
            "--match-head-commit",
            &head,
        ])?;
        refresh(r, false)?;
    }
    Ok(none())
}

/// Upstream on GitHub, through gh.
#[derive(Clone, Copy, Debug, Default)]
pub struct GitHubRepos;

impl crate::deliver::Upstream for GitHubRepos {
    /// A file at a ref, forgejo's NotFound where the repo has none.
    fn file(&self, repo: &str, r#ref: &str, file: &str) -> Result<Vec<u8>> {
        runs(&[
            "api",
            &format!("repos/{repo}/contents/{file}?ref={}", r#ref),
            "-H",
            "Accept: application/vnd.github.raw",
        ])
        .map_err(|e| {
            if e.to_string().contains("(HTTP 404)") {
                Error::of(Kind::Forgejo(forgejo::Kind::NotFound), forgejo::NOT_FOUND)
            } else {
                e
            }
        })
    }

    fn contains(&self, repo: &str, r#ref: &str, sha: &str) -> Result<bool> {
        let out = runs(&[
            "api",
            &format!("repos/{repo}/compare/{sha}...{}", r#ref),
            "--jq",
            ".status",
        ])?;
        let status = trim(&text(&out));
        Ok(status == "identical" || status == "ahead")
    }

    /// A PR's description.
    fn body(&self, repo: &str, number: i64) -> Result<String> {
        let out = runs(&[
            "api",
            &format!("repos/{repo}/pulls/{number}"),
            "--jq",
            ".body",
        ])?;
        Ok(trim(&text(&out)))
    }
}

/// A look at a merged GitHub PR handed over: delivered once the merge's Terraform apply
/// passes, or at once where the repo applies nothing on a push. A failed apply is told, and
/// never rerun.
pub fn github_delivery(n: &Note) -> (Delivery, String) {
    if n.merge.is_empty() {
        return (Delivery::default(), String::new());
    }
    let st = github_stages(&n.repo, &n.merge, n.merged);
    match st.release.as_str() {
        "" => (Delivery { done: true, ..Default::default() }, String::new()),
        CHECK_PASSED => (Delivery { done: true, applied: true, ..Default::default() }, String::new()),
        // A failed main apply is never rerun: the change stays merged and unapplied until the
        // repo's next merge carries it.
        CHECK_FAILED => (
            Delivery { done: true, ..Default::default() },
            new_notice("Apply failed", &n.title, &n.url)
                .text("commit", &short(&n.merge))
                .row("state", "merged, not applied")
                .row("waiting for", "the repo's next merge, which carries the change; a failed apply is never rerun")
                .claude("log", &code(&format!("pull-request apply-watch {}", n.url)))
                .to_string(),
        ),
        _ => (Delivery::default(), String::new()),
    }
}
