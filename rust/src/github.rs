//! A GitHub PR's read (github.go). What it prints past its checks comes from what the PR
//! carries. A repo that runs Wiz gets every inline finding with its rule, resource,
//! severity, location and disposition, nothing summarised into a count: hand-rolled
//! `gh pr checks` loops summarised neutral checks away, and PRs went out with findings
//! nobody had read. A repo whose CI posts the Claude Code Security Review or Terraform plan
//! comments gets those too. A repo with none of it reads as before.
//!
//! A finding's disposition is read from its review thread: a reply naming an ISEC ticket,
//! or "closed by code change" (the Wiz bot resolved the thread after scanning the current
//! head and a "Code change:" reply names the change). Linear decides which ticket settles a
//! rule: a finding with neither is looked up there by rule id (linear.rs), and the ticket
//! that names it is printed with what to reply.

use std::collections::HashMap;
use std::io::Write;

use crate::apply::github_stages;
use crate::checks::github_checks;
use crate::gh::{CheckRun, Ref, gh_json, gh_optional, gh_pages, newest_runs, short};
use crate::gore::{base64_std, cut, no_space, quote_meta, re, say, submatch, text, trim, unix};
use crate::linear::{LinearIssue, linear_search};
use crate::note::{FullRead, note_read};
use crate::status::{
    CiResult, ReadyLines, User, bot_reviewer, clock, draft_detail, first_line, first_of, last,
    ready_block, scanner,
};
use crate::{Error, Kind, Result};

const WIZ_CHECK: &str = "Wiz IaC Scanner";

fn wiz_severity_re() -> &'static regex::Regex {
    re!(r#"(?i)alt="(Critical|High|Medium|Low|Info|Informational)""#)
}
fn wiz_rule_re() -> &'static regex::Regex {
    re!(r"\*\*`([^`]+)`\*\*")
}
fn wiz_resource_re() -> &'static regex::Regex {
    re!(r"on resource `([^`]+)`")
}
fn wiz_rule_id_re() -> &'static regex::Regex {
    re!(r"(?i)Rule ID:[\t\n\f\r ]*([^\t\n\f\r ]+)")
}
/// Every Wiz comment ends with a marker naming its rule, whatever the finding's layout.
fn wiz_marker_re() -> &'static regex::Regex {
    re!(r"<!-- WizRule-[A-Za-z]+-([^ >]+) -->")
}
/// A SAST or data finding has no backticked rule name: the kind sits after the severity
/// badge and the title is the first bold text; a SAST title is followed by its CWE, which
/// stands in for the rule id when nothing else names one.
fn wiz_kind_re() -> &'static regex::Regex {
    re!(r"&ensp;([A-Za-z ]+?)[\t\n\f\r ]*(?:\n|$)")
}
fn wiz_title_re() -> &'static regex::Regex {
    re!(r"\*\*([^*`\n]+?)\*\*(?:[\t\n\f\r ]*\((CWE-[0-9]+)\))?")
}
fn wiz_bot_re() -> &'static regex::Regex {
    re!(r"^wiz-[0-9a-f]+\[bot\]$")
}
fn wiz_summary_re() -> &'static regex::Regex {
    re!(r"&ensp;([A-Za-z ]+?) \| ([^|\n]+?) \|")
}
fn isec_re() -> &'static regex::Regex {
    re!(r"ISEC-[0-9]+")
}
fn claude_gate_re() -> &'static regex::Regex {
    re!(r"\*\*Gate:\*\*[\t\n\f\r ]*([0-9A-Za-z_]+)")
}
fn claude_row_re() -> &'static regex::Regex {
    re!(
        r"(?m)^\|[\t\n\f\r ]*(CRITICAL|HIGH|MEDIUM|LOW|INFO)[\t\n\f\r ]*\|[\t\n\f\r ]*([^|]+?)[\t\n\f\r ]*\|[\t\n\f\r ]*(.+?)[\t\n\f\r ]*\|$"
    )
}
fn plan_key_re() -> &'static regex::Regex {
    re!(r"<!-- terraform-plan-report:([^ ]+) -->")
}
fn plan_name_re() -> &'static regex::Regex {
    re!(r"\*\*Terraform plan\*\*[\t\n\f\r ]*`([^`]+)`")
}
fn plan_diff_re() -> &'static regex::Regex {
    re!(r"(?m)^[+!~@#-].*$")
}
fn plan_link_re() -> &'static regex::Regex {
    re!(r"\((https://backstage[^)]+)\)")
}
fn plan_legacy_re() -> &'static regex::Regex {
    re!(r"Plan: [0-9]+ to (?:add|import).*")
}
fn html_tag_re() -> &'static regex::Regex {
    re!(r"<[^>]+>")
}
/// A persona team's slug carries the org's prefix; the strip names the persona.
fn persona_prefix() -> &'static regex::Regex {
    re!(r"^@?(stellarus-dev/)?(stlr-persona-)?")
}

fn strip_tags(s: &str) -> String {
    html_tag_re().replace_all(s, "").into_owned()
}

fn persona(s: &str) -> String {
    persona_prefix().replace_all(s, "").into_owned()
}

/// Every match's groups, as Go's FindAllStringSubmatch.
fn all_submatches(re: &regex::Regex, s: &str) -> Vec<Vec<String>> {
    re.captures_iter(s)
        .map(|c| {
            (0..c.len())
                .map(|i| c.get(i).map_or(String::new(), |m| m.as_str().to_string()))
                .collect()
        })
        .collect()
}

gojson::go_struct! {
    pub(crate) struct ReviewComment as "pr.reviewComment" {
        pub id: i64 = "id" as "int64",
        pub body: String = "body" as "string",
        pub path: String = "path" as "string",
        pub line: Option<i64> = "line" as "*int",
        pub original_line: Option<i64> = "original_line" as "*int",
        pub in_reply_to: i64 = "in_reply_to_id" as "int64",
        pub user: User = "user" as "pr.user",
    }
}

gojson::go_struct! {
    pub(crate) struct IssueComment as "pr.issueComment" {
        pub user: User = "User" as "pr.user",
        pub body: String = "Body" as "string",
    }
}

#[derive(Clone, Debug, Default)]
struct WizFinding {
    id: i64,
    severity: String,
    rule: String,
    resource: String,
    path: String,
    line: i64,
    rule_id: String,
}

#[derive(Clone, Debug, Default)]
struct ThreadState {
    resolved: bool,
    outdated: bool,
    resolved_by: String,
}

gojson::go_struct! {
    pub(crate) struct PrReview as "struct { Author pr.user; State string }" {
        pub author: User = "Author" as "pr.user",
        pub state: String = "State" as "string",
    }
}

gojson::go_struct! {
    pub(crate) struct ReviewRequest as "struct { Login string; Slug string; Name string }" {
        pub login: String = "Login" as "string",
        pub slug: String = "Slug" as "string",
        pub name: String = "Name" as "string",
    }
}

gojson::go_struct! {
    pub(crate) struct MergeCommit as r#"struct { Oid string "json:\"oid\"" }"# {
        pub oid: String = "oid" as "string",
    }
}

gojson::go_struct! {
    pub(crate) struct PrFile as "struct { Path string }" {
        pub path: String = "Path" as "string",
    }
}

gojson::go_struct! {
    /// What a read takes from `gh pr view`.
    pub(crate) struct GithubPr as "pr.githubPR" {
        pub title: String = "Title" as "string",
        pub url: String = "URL" as "string",
        pub state: String = "State" as "string",
        pub is_draft: bool = "isDraft" as "bool",
        pub review_decision: String = "reviewDecision" as "string",
        pub auto_merge_request: serde_json::Value = "autoMergeRequest" as "interface {}",
        pub head_ref_oid: String = "headRefOid" as "string",
        pub head_ref_name: String = "headRefName" as "string",
        pub base_ref_name: String = "baseRefName" as "string",
        pub merged_at: String = "mergedAt" as "string",
        pub created_at: String = "createdAt" as "string",
        pub reviews: Vec<PrReview> = "reviews" as "[]struct { Author pr.user; State string }",
        pub review_requests: Vec<ReviewRequest> = "reviewRequests" as "[]struct { Login string; Slug string; Name string }",
        pub merge_commit: Option<MergeCommit> = "mergeCommit" as r#"*struct { Oid string "json:\"oid\"" }"#,
        pub files: Vec<PrFile> = "files" as "[]struct { Path string }",
    }
}

gojson::go_struct! {
    struct BehindBy as r#"struct { BehindBy int "json:\"behind_by\"" }"# {
        pub behind_by: i64 = "behind_by" as "int",
    }
}

gojson::go_struct! {
    struct CheckRunPage as r#"struct { CheckRuns []pr.checkRun "json:\"check_runs\"" }"# {
        pub check_runs: Vec<CheckRun> = "check_runs" as "[]pr.checkRun",
    }
}

gojson::go_struct! {
    struct CommitStatus as "struct { State string; Context string }" {
        pub state: String = "State" as "string",
        pub context: String = "Context" as "string",
    }
}

gojson::go_struct! {
    struct Combined as r#"struct { Statuses []struct { State string; Context string } "json:\"statuses\"" }"# {
        pub statuses: Vec<CommitStatus> = "statuses" as "[]struct { State string; Context string }",
    }
}

/// The read on GitHub. lookup sends a finding with no disposition to Linear; strip-owner's
/// own reads leave it off.
pub(crate) fn github_read(
    r: &Ref,
    local_dir: &str,
    lookup: bool,
    w: &mut dyn Write,
) -> Result<CiResult> {
    let (owner, name, _) = cut(&r.repo, "/");
    let pr: GithubPr = gh_json(&[
        "pr",
        "view",
        &r.n(),
        "--repo",
        &r.repo,
        "--json",
        "title,url,state,isDraft,reviewDecision,autoMergeRequest,headRefOid,headRefName,baseRefName,mergedAt,createdAt,mergeCommit,reviews,reviewRequests,files",
    ])?;
    let sha = check_sha(&pr.head_ref_oid)?;
    for b in [&pr.head_ref_name, &pr.base_ref_name] {
        check_branch(b)?;
    }
    let auto = !pr.auto_merge_request.is_null();
    let mut behind = "?".to_string();
    if let Ok(c) = gh_json::<BehindBy>(&[
        "api",
        &format!("repos/{}/compare/{}...{sha}", r.repo, pr.base_ref_name),
    ]) {
        behind = c.behind_by.to_string();
    }
    let review = if pr.review_decision.is_empty() {
        "NONE"
    } else {
        &pr.review_decision
    };

    say!(w, "PR {} #{} — {}\n", r.repo, r.number, pr.title);
    say!(w, "  {}\n", pr.url);
    say!(
        w,
        "  state={} draft={} review={review} autoMerge={auto} head={} ({} -> {}) behind={behind}\n",
        pr.state,
        pr.is_draft,
        short(&sha),
        pr.head_ref_name,
        pr.base_ref_name
    );
    let reviews: Vec<String> = pr
        .reviews
        .iter()
        .filter(|rv| !bot_reviewer(&rv.author.login))
        .map(|rv| format!("{}={}", rv.author.login, rv.state))
        .collect();
    let requested: Vec<&str> = pr
        .review_requests
        .iter()
        .map(|rq| first_of(&[&rq.login, &rq.slug, &rq.name]))
        .collect();
    if !reviews.is_empty() {
        say!(w, "  reviews: {}\n", reviews.join(", "));
    }
    if !requested.is_empty() {
        say!(w, "  review requested from: {}\n", requested.join(", "));
    }
    let files: Vec<String> = pr.files.iter().map(|f| f.path.clone()).collect();
    let (rows, owed, rules) = required_reviews(owner, name, &pr, &files);
    say!(w, "\nREQUIRED REVIEWS:\n");
    for row in &rows {
        say!(w, "{row}\n");
    }

    let mut all: Vec<CheckRun> = Vec::new();
    gh_pages(
        |p: CheckRunPage| all.extend(p.check_runs),
        &[&format!(
            "repos/{}/commits/{sha}/check-runs?per_page=100",
            r.repo
        )],
    )?;
    let mut runs = newest_runs(&all);
    gostrings::slices::sort_func(&mut runs, |a, b| a.name.cmp(&b.name));
    let combined: Combined = gh_json(&["api", &format!("repos/{}/commits/{sha}/status", r.repo)])?;
    let (mut pending, mut failing, mut neutral, mut scanners, mut scan_bad) =
        (0i64, 0i64, 0i64, 0i64, 0i64);
    let mut failed: Vec<String> = Vec::new();
    let (mut wiz_runs, mut wiz_scanned_head) = (false, false);
    let checks = (runs.len() + combined.statuses.len()) as i64;
    say!(w, "\nCHECKS ({checks}) on {}:\n", short(&sha));
    for run in &runs {
        let mut bad = 0;
        let verdict;
        if run.status != "completed" {
            (verdict, bad) = (gostrings::strings::to_upper(&run.status), 1);
            pending += 1;
        } else {
            let upper = gostrings::strings::to_upper(&run.conclusion);
            verdict = match upper.as_str() {
                "SUCCESS" | "SKIPPED" => upper,
                "NEUTRAL" => {
                    neutral += 1;
                    "NEUTRAL (non-blocking findings; read the check)".to_string()
                }
                _ => {
                    failing += 1;
                    failed.push(run.name.clone());
                    bad = 1;
                    upper
                }
            };
        }
        if scanner(&run.name) {
            scanners += 1;
            scan_bad += bad;
        }
        if run.name.starts_with("Wiz ") {
            wiz_runs = true;
        }
        if run.name == WIZ_CHECK {
            wiz_scanned_head = run.status == "completed";
        }
        say!(w, "  {verdict:<12} {}\n", run.name);
    }
    for s in &combined.statuses {
        say!(
            w,
            "  {:<12} {} (commit status)\n",
            gostrings::strings::to_upper(&s.state),
            s.context
        );
        match s.state.as_str() {
            "pending" => pending += 1,
            "success" => {}
            _ => {
                failing += 1;
                failed.push(s.context.clone());
            }
        }
    }
    if checks == 0 {
        say!(w, "  none: no CI has reported on the head\n");
    }

    let mut comments: Vec<ReviewComment> = Vec::new();
    gh_pages(
        |p: Vec<ReviewComment>| comments.extend(p),
        &[&format!(
            "repos/{}/pulls/{}/comments?per_page=100",
            r.repo, r.number
        )],
    )?;
    let mut conversation: Vec<IssueComment> = Vec::new();
    gh_pages(
        |p: Vec<IssueComment>| conversation.extend(p),
        &[&format!(
            "repos/{}/issues/{}/comments?per_page=100",
            r.repo, r.number
        )],
    )?;

    let (findings, replies, ignores) = wiz_findings(&comments);
    let mut open: Vec<i64> = Vec::new();
    let mut lookup_err: Option<Error> = None;
    if wiz_runs || !findings.is_empty() {
        let mut threads = HashMap::new();
        if !findings.is_empty() {
            threads = review_threads(owner, name, r.number)?;
        }
        (open, lookup_err) = print_wiz(
            w,
            &sha,
            &findings,
            &replies,
            &ignores,
            &threads,
            wiz_scanned_head,
            lookup,
        );
        for c in &conversation {
            if !c.body.contains("Wiz Scan Summary") {
                continue;
            }
            let cells: Vec<String> = all_submatches(wiz_summary_re(), &c.body)
                .iter()
                .map(|m| {
                    format!(
                        "{}={}",
                        trim(&m[1]),
                        or_else(&trim(&strip_tags(&m[2])), "-")
                    )
                })
                .collect();
            if !cells.is_empty() {
                say!(w, "  scan summary: {}\n", cells.join(", "));
            }
        }
    }

    let mut gate = String::new();
    let mut claude_findings: Vec<Vec<String>> = Vec::new();
    for c in &conversation {
        if c.body.contains("claude-code-security-review-summary") {
            gate = "?".to_string();
            if let Some(m) = submatch(claude_gate_re(), &c.body) {
                gate = m[1].clone();
            }
            claude_findings = all_submatches(claude_row_re(), &c.body);
        }
    }
    // The gate is an org-required workflow wherever Wiz runs, so there no comment yet is
    // worth saying; elsewhere it is no gate at all.
    if !gate.is_empty() || wiz_runs {
        say!(
            w,
            "\nCLAUDE SECURITY REVIEW: gate={}\n",
            or_else(&gate, "no comment yet")
        );
        for f in &claude_findings {
            say!(w, "  {:<8} {}  {}\n", f[1], f[2], strip_tags(&f[3]));
        }
    }
    let plan = print_plans(w, &conversation, wiz_runs);

    let other: Vec<String> = comments
        .iter()
        .filter(|c| !wiz_bot_re().is_match(&c.user.login))
        .map(|c| {
            format!(
                "  {}  {}:{}  {}",
                c.user.login,
                c.path,
                line_of(c),
                first_line(&c.body)
            )
        })
        .collect();
    let said: Vec<String> = conversation
        .iter()
        .filter(|c| c.user.r#type != "Bot")
        .map(|c| format!("  {}  {}", c.user.login, first_line(&c.body)))
        .collect();
    say!(w, "\nREVIEW COMMENTS ({}):\n", other.len());
    for c in last(&other, 10) {
        say!(w, "{c}\n");
    }
    say!(w, "CONVERSATION ({}):\n", said.len());
    for c in last(&said, 5) {
        say!(w, "{c}\n");
    }

    let (s, mut d) = github_state(
        &pr,
        pending,
        failing,
        open.len() as i64,
        &gate,
        claude_findings.len() as i64,
        checks,
        &owed,
    );
    if let Ok(n) = gostrings::strconv::atoi(&behind)
        && n > 0
        && pr.state == "OPEN"
    {
        d = format!("{d} · {n} behind {}", pr.base_ref_name);
    }
    let mut read = FullRead {
        head: sha.clone(),
        checks: github_checks(&runs),
        opened: unix(&pr.created_at),
        merged: unix(&pr.merged_at),
        ..Default::default()
    };
    if pr.state == "MERGED"
        && let Some(mc) = &pr.merge_commit
    {
        read.stages = github_stages(&r.repo, &mc.oid, unix(&pr.merged_at));
    }
    note_read(r, &s, &d, &pr.title, &pr.url, &read);

    let mut more = ReadyLines::default();
    if wiz_runs || !gate.is_empty() {
        let clean = gate == "PASS" && failing == 0 && open.is_empty() && claude_findings.is_empty();
        more.security = format!(
            "{clean}   # claude gate={} wiz findings without a disposition={}",
            or_else(&gate, "none"),
            open.len()
        );
    }
    if rules || !pr.review_decision.is_empty() {
        more.reviews = reviews_line(&pr.review_decision, &owed);
    }
    ready_block(
        w,
        &pr.base_ref_name,
        &behind,
        &pr.head_ref_name,
        local_dir,
        checks,
        failing,
        pending,
        neutral,
        scanners,
        scan_bad,
        &more,
    );
    let ci = CiResult {
        open: pr.state == "OPEN",
        failing,
        failed,
        pending,
        open_findings: open,
        plan,
        checks,
    };
    if let Some(e) = lookup_err {
        return Err(e.wrap("a finding with no disposition wasn't looked up in Linear: "));
    }
    Ok(ci)
}

/// The ready block's required reviews: a team the rulesets still owe, and otherwise
/// GitHub's own decision, which is the only read of a code owner's approval and the
/// approval count.
pub(crate) fn reviews_line(decision: &str, owed: &[String]) -> String {
    if !owed.is_empty() {
        return format!("false   # owed: {}", owed.join(", "));
    }
    if decision == "REVIEW_REQUIRED" || decision == "CHANGES_REQUESTED" {
        return format!("false   # GitHub's review decision is {decision}; see REQUIRED REVIEWS");
    }
    "true   # no required approval outstanding".to_string()
}

/// The one state a PR is in, with its detail, in the order the read runs: merged or
/// closed, then checks, then scanners, then draft, then the review decision. Whether
/// auto-merge is armed is detail, never state (the Mac's lesson: a tick with nobody
/// approved misleads).
#[allow(clippy::too_many_arguments)]
pub(crate) fn github_state(
    pr: &GithubPr,
    pending: i64,
    failing: i64,
    open_findings: i64,
    gate: &str,
    claude_findings: i64,
    checks: i64,
    owed: &[String],
) -> (String, String) {
    let auto = !pr.auto_merge_request.is_null();
    if pr.state == "MERGED" {
        return ("merged".into(), format!("merged {}", clock(&pr.merged_at)));
    }
    if pr.state == "CLOSED" {
        return ("closed".into(), "closed without merge".into());
    }
    if pending > 0 {
        return ("CI running".into(), format!("{pending} check(s) pending"));
    }
    if failing > 0 {
        return ("CI failed".into(), format!("{failing} check(s) failed"));
    }
    if open_findings > 0 {
        return (format!("wiz {open_findings}"), "no disposition yet".into());
    }
    if (!gate.is_empty() && gate != "PASS") || claude_findings > 0 {
        return (
            "claude review".into(),
            format!("gate={}", or_else(gate, "none")),
        );
    }
    if pr.is_draft {
        let needs = if owed.is_empty() {
            String::new()
        } else {
            format!("; needs {}", owed.join(", "))
        };
        return ("draft".into(), format!("{}{needs}", draft_detail(checks)));
    }
    if pr.review_decision == "CHANGES_REQUESTED" {
        let mut latest: HashMap<&str, &str> = HashMap::new();
        let mut order: Vec<&str> = Vec::new();
        for rv in &pr.reviews {
            if !latest.contains_key(rv.author.login.as_str()) {
                order.push(&rv.author.login);
            }
            latest.insert(&rv.author.login, &rv.state);
        }
        let who: Vec<&str> = order
            .into_iter()
            .filter(|a| latest[a] == "CHANGES_REQUESTED")
            .collect();
        return (
            "changes req.".into(),
            format!(
                "{} requested changes",
                or_else(&who.join(", "), "a reviewer")
            ),
        );
    }
    if pr.review_decision == "APPROVED" {
        return (
            "APPROVED".into(),
            iff(auto, "auto-merge armed", "not armed").into(),
        );
    }
    let requested: Vec<String> = pr
        .review_requests
        .iter()
        .map(|rq| persona(first_of(&[&rq.slug, &rq.login, &rq.name])))
        .collect();
    let mut detail = if !requested.is_empty() {
        requested.join(", ")
    } else if !owed.is_empty() {
        owed.join(", ")
    } else if pr.review_decision == "REVIEW_REQUIRED" {
        "a code owner".to_string()
    } else {
        "no review required".to_string()
    };
    if auto {
        detail = format!("armed · {detail}");
    }
    ("awaiting".into(), detail)
}

type Replies = HashMap<i64, Vec<String>>;

/// Sorts the PR's review comments into Wiz's findings, the replies under each, and which
/// carry #wiz_ignore.
fn wiz_findings(comments: &[ReviewComment]) -> (Vec<WizFinding>, Replies, HashMap<i64, bool>) {
    let mut findings = Vec::new();
    let mut replies: Replies = HashMap::new();
    let mut ignores = HashMap::new();
    for c in comments {
        if c.in_reply_to != 0 {
            replies
                .entry(c.in_reply_to)
                .or_default()
                .push(c.body.clone());
            if c.body.contains("#wiz_ignore") {
                ignores.insert(c.in_reply_to, true);
            }
            continue;
        }
        if gostrings::strings::to_lower(&c.user.login).contains("wiz") {
            findings.push(parse_wiz(c));
        }
    }
    gostrings::slices::sort_func(&mut findings, |a: &WizFinding, b: &WizFinding| {
        if a.severity != b.severity {
            return a.severity.as_bytes().cmp(b.severity.as_bytes());
        }
        if a.path != b.path {
            return a.path.as_bytes().cmp(b.path.as_bytes());
        }
        a.line.wrapping_sub(b.line).cmp(&0)
    });
    (findings, replies, ignores)
}

/// Prints every finding with its disposition, and the process for one with none. It
/// returns the comment ids of those with none.
///
/// Closed by code change is three facts together: the Wiz bot itself resolved the thread (a
/// human resolve is nothing), the scanner has run on the current head (a later push can
/// bring the finding back), and a reply on the thread names the change (the scanner losing
/// sight of a block is not the same as fixing it). Outdated is not a fourth fact: a fix that
/// edits the flagged line always outdates the thread.
#[allow(clippy::too_many_arguments)]
fn print_wiz(
    w: &mut dyn Write,
    sha: &str,
    findings: &[WizFinding],
    replies: &Replies,
    ignores: &HashMap<i64, bool>,
    threads: &HashMap<i64, ThreadState>,
    scanned_head: bool,
    lookup: bool,
) -> (Vec<i64>, Option<Error>) {
    say!(w, "\nWIZ FINDINGS ({}):\n", findings.len());
    let mut lookups: HashMap<String, Vec<LinearIssue>> = HashMap::new();
    let mut open = Vec::new();
    let mut lookup_err: Option<Error> = None;
    let mut not_signed_in = false;
    let none: Vec<String> = Vec::new();
    for f in findings {
        let t = threads.get(&f.id).cloned().unwrap_or_default();
        let rs = replies.get(&f.id).unwrap_or(&none);
        let mut code_change = String::new();
        for r in rs {
            if gostrings::strings::to_lower(&trim(r)).starts_with("code change:") {
                if t.resolved && wiz_bot_re().is_match(&t.resolved_by) && scanned_head {
                    let trimmed = trim(r);
                    let (first, _, _) = cut(&trimmed, "\n");
                    code_change = truncate(first, 90);
                }
                break;
            }
        }
        let tickets = unique_sorted(isec_re(), rs);
        let mut unsettled = false;
        let disposition = if !tickets.is_empty() {
            format!("request to Security on record: {}", tickets.join(", "))
        } else if !code_change.is_empty() {
            format!(
                "closed by code change: Wiz resolved it after its scan on {}; reply: {code_change}",
                short(sha)
            )
        } else if ignores.get(&f.id).copied().unwrap_or(false) {
            unsettled = true;
            "ignored by #wiz_ignore reply (needs an ISEC ticket in the reply to count)".to_string()
        } else if t.resolved {
            unsettled = true;
            format!(
                "thread resolved by {} with no ticket and no 'Code change:' reply: NOT a disposition",
                or_else(&t.resolved_by, "someone")
            )
        } else {
            unsettled = true;
            "NONE ON RECORD".to_string()
        };
        if unsettled {
            open.push(f.id);
        }
        say!(w, "  {:<8} {}\n", f.severity, f.rule);
        say!(
            w,
            "           on {}  at {}:{}  rule {}{}\n",
            f.resource,
            f.path,
            f.line,
            f.rule_id,
            iff(t.outdated, "  [outdated]", "")
        );
        say!(w, "           disposition: {disposition}\n");
        if !unsettled || f.rule_id == "?" || !lookup {
            continue;
        }
        let issues = match lookups.get(&f.rule_id) {
            Some(issues) => issues.clone(),
            None => {
                let issues = match linear_search(&f.rule_id) {
                    Ok(issues) => issues,
                    Err(e) => {
                        // The read goes on: every finding is still printed. Not being signed
                        // in is a normal way to run (the person or their agent searches
                        // instead); anything else is reported in the exit.
                        not_signed_in = e.is(Kind::LinearNotSignedIn);
                        if !not_signed_in {
                            lookup_err = Some(e);
                        }
                        Vec::new()
                    }
                };
                lookups.insert(f.rule_id.clone(), issues.clone());
                issues
            }
        };
        if not_signed_in {
            say!(
                w,
                "           Linear: search Linear for rule {}; the ticket that names it is the disposition (pull-request linear login does this for you)\n",
                f.rule_id
            );
        } else if let Some(e) = lookup_err.as_ref().filter(|_| issues.is_empty()) {
            say!(w, "           Linear: not looked up; {e}\n");
        } else if issues.is_empty() {
            say!(w, "           Linear: no ticket names rule {}\n", f.rule_id);
        }
        for is in &issues {
            say!(
                w,
                "           Linear: {} ({}) {}\n",
                is.identifier,
                is.state,
                is.title
            );
            say!(w, "             {}\n", is.url);
            say!(
                w,
                "             reply {} on this thread to record it\n",
                is.identifier
            );
        }
    }
    if !open.is_empty() {
        say!(w, "{WIZ_PROCESS}");
        let ids: Vec<String> = open.iter().map(|id| id.to_string()).collect();
        say!(w, "  open finding comment ids: {}\n", ids.join(" "));
    }
    (open, lookup_err)
}

const WIZ_PROCESS: &str = "  PROCESS for a finding with no disposition; one decision per rule and cause:
    1. Find the ticket that SETTLES it: it names this Wiz finding (rule id, short id or name) and reaches
       a conclusion. Linear is the source of truth; the lookup above is by rule id. A ticket that only
       touches the topic, or is open without a conclusion, does not settle it.
    2. A settling ticket IS the disposition: apply its conclusion and reply on every occurrence with its
       reference ('Code change: …' or 'ISEC-<n>').
    3. No ticket: the decision is Security's. Read the rule's record, write the facts and the platform's
       lean, file it on ISEC with the rule id in the body, and reply 'ISEC-<n>' on every occurrence (earlier
       open ones included). The finding does not block: the PR merges ahead of Security's decision and
       nothing of theirs is bypassed.
    4. Merge only when every Wiz thread carries a disposition.
";

/// Prints each Terraform plan comment's summary, newest per key, and returns the newest
/// plan's Backstage link.
pub(crate) fn print_plans(
    w: &mut dyn Write,
    conversation: &[IssueComment],
    always: bool,
) -> String {
    let mut lines: Vec<String> = Vec::new();
    let mut seen: HashMap<String, bool> = HashMap::new();
    let mut link = String::new();
    for c in conversation.iter().rev() {
        let body = &c.body;
        if let Some(m) = submatch(plan_key_re(), body)
            && !seen.contains_key(&m[1])
        {
            seen.insert(m[1].clone(), true);
            let name = submatch(plan_name_re(), body).map_or(String::new(), |nm| nm[1].clone());
            let diff: Vec<String> = plan_diff_re()
                .find_iter(body)
                .map(|d| trim(d.as_str().trim_matches(['@', ' '])))
                .collect();
            let mut line = format!("  [{}] {name}: {}", m[1], diff.join("; "));
            if gostrings::strings::to_lower(body).contains("no changes") {
                line.push_str(" — no changes");
            }
            lines.push(line);
            if let Some(l) = submatch(plan_link_re(), body) {
                lines.push(format!("    {}", l[1]));
                if link.is_empty() {
                    link = l[1].clone();
                }
            }
        }
        if let Some(m) = plan_legacy_re().find(body)
            && !seen.contains_key("legacy")
        {
            seen.insert("legacy".into(), true);
            lines.push(format!("  {}", m.as_str()));
        }
    }
    if lines.is_empty() && !always {
        return String::new();
    }
    say!(w, "\nPLAN:\n");
    if lines.is_empty() {
        say!(w, "  no plan comment\n");
    }
    for l in &lines {
        say!(w, "{l}\n");
    }
    link
}

/// A finding as the comparison with Go reads it.
#[cfg(test)]
pub(crate) fn parse_wiz_json(c: &ReviewComment) -> serde_json::Value {
    let w = parse_wiz(c);
    serde_json::json!({"severity": w.severity, "rule": w.rule, "resource": w.resource, "path": w.path,
        "line": w.line, "rule_id": w.rule_id})
}

fn parse_wiz(c: &ReviewComment) -> WizFinding {
    let mut f = WizFinding {
        id: c.id,
        severity: "?".into(),
        resource: "?".into(),
        rule_id: "?".into(),
        path: c.path.clone(),
        line: line_of(c),
        ..Default::default()
    };
    if let Some(m) = submatch(wiz_severity_re(), &c.body) {
        f.severity = gostrings::strings::to_upper(&m[1]);
    }
    if let Some(m) = submatch(wiz_resource_re(), &c.body) {
        f.resource = m[1].clone();
    }
    if let Some(m) = submatch(wiz_marker_re(), &c.body) {
        f.rule_id = m[1].clone();
    } else if let Some(m) = submatch(wiz_rule_id_re(), &c.body) {
        f.rule_id = m[1].clone();
    }
    if let Some(m) = submatch(wiz_rule_re(), &c.body) {
        f.rule = gostrings::html::unescape_string(&m[1]);
        return f;
    }
    let (mut kind, mut title) = (String::new(), String::new());
    if let Some(m) = submatch(wiz_kind_re(), &c.body) {
        kind = gostrings::strings::trim_suffix(&trim(&m[1]), " Finding").to_string();
    }
    if let Some(m) = submatch(wiz_title_re(), &c.body) {
        title = trim(&gostrings::html::unescape_string(&m[1]));
        if f.rule_id == "?" && !m[2].is_empty() {
            f.rule_id = m[2].clone();
        }
    }
    f.rule = if !kind.is_empty() && !title.is_empty() {
        format!("{kind}: {title}")
    } else if !title.is_empty() {
        title
    } else {
        let (first, _, _) = cut(&c.body, "\n");
        truncate(&strip_tags(first), 120)
    };
    f
}

fn line_of(c: &ReviewComment) -> i64 {
    c.line.or(c.original_line).unwrap_or(0)
}

const THREADS_QUERY: &str = "query($owner:String!,$repo:String!,$n:Int!,$after:String){
      repository(owner:$owner,name:$repo){ pullRequest(number:$n){
        reviewThreads(first:100, after:$after){
          pageInfo{hasNextPage endCursor}
          nodes{ isResolved isOutdated resolvedBy{login} comments(first:1){nodes{databaseId}} }
        } } } }";

gojson::go_struct! {
    struct PageInfo as r#"struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" }"# {
        pub has_next_page: bool = "hasNextPage" as "bool",
        pub end_cursor: String = "endCursor" as "string",
    }
}

gojson::go_struct! {
    struct Login as r#"struct { Login string "json:\"login\"" }"# {
        pub login: String = "login" as "string",
    }
}

gojson::go_struct! {
    struct DatabaseId as r#"struct { DatabaseID int64 "json:\"databaseId\"" }"# {
        pub database_id: i64 = "databaseId" as "int64",
    }
}

gojson::go_struct! {
    struct FirstComments as r#"struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" }"# {
        pub nodes: Vec<DatabaseId> = "nodes" as r#"[]struct { DatabaseID int64 "json:\"databaseId\"" }"#,
    }
}

gojson::go_struct! {
    struct ThreadNode as r#"struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" }"# {
        pub is_resolved: bool = "isResolved" as "bool",
        pub is_outdated: bool = "isOutdated" as "bool",
        pub resolved_by: Option<Login> = "resolvedBy" as r#"*struct { Login string "json:\"login\"" }"#,
        pub comments: FirstComments = "comments" as r#"struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" }"#,
    }
}

gojson::go_struct! {
    struct ReviewThreads as r#"struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" }"# {
        pub page_info: PageInfo = "pageInfo" as r#"struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" }"#,
        pub nodes: Vec<ThreadNode> = "nodes" as r#"[]struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" }"#,
    }
}

gojson::go_struct! {
    struct PullRequestThreads as r#"struct { ReviewThreads struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" } "json:\"reviewThreads\"" }"# {
        pub review_threads: ReviewThreads = "reviewThreads" as r#"struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" }"#,
    }
}

gojson::go_struct! {
    struct RepositoryThreads as r#"struct { PullRequest struct { ReviewThreads struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" } "json:\"reviewThreads\"" } "json:\"pullRequest\"" }"# {
        pub pull_request: PullRequestThreads = "pullRequest" as r#"struct { ReviewThreads struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" } "json:\"reviewThreads\"" }"#,
    }
}

gojson::go_struct! {
    struct DataThreads as r#"struct { Repository struct { PullRequest struct { ReviewThreads struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" } "json:\"reviewThreads\"" } "json:\"pullRequest\"" } "json:\"repository\"" }"# {
        pub repository: RepositoryThreads = "repository" as r#"struct { PullRequest struct { ReviewThreads struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" } "json:\"reviewThreads\"" } "json:\"pullRequest\"" }"#,
    }
}

gojson::go_struct! {
    struct ThreadsResponse as r#"struct { Data struct { Repository struct { PullRequest struct { ReviewThreads struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" } "json:\"reviewThreads\"" } "json:\"pullRequest\"" } "json:\"repository\"" } "json:\"data\"" }"# {
        pub data: DataThreads = "data" as r#"struct { Repository struct { PullRequest struct { ReviewThreads struct { PageInfo struct { HasNextPage bool "json:\"hasNextPage\""; EndCursor string "json:\"endCursor\"" } "json:\"pageInfo\""; Nodes []struct { IsResolved bool "json:\"isResolved\""; IsOutdated bool "json:\"isOutdated\""; ResolvedBy *struct { Login string "json:\"login\"" } "json:\"resolvedBy\""; Comments struct { Nodes []struct { DatabaseID int64 "json:\"databaseId\"" } "json:\"nodes\"" } "json:\"comments\"" } "json:\"nodes\"" } "json:\"reviewThreads\"" } "json:\"pullRequest\"" } "json:\"repository\"" }"#,
    }
}

/// Maps each thread's first comment id to its resolution.
fn review_threads(owner: &str, repo: &str, n: i64) -> Result<HashMap<i64, ThreadState>> {
    let mut out = HashMap::new();
    let mut after = String::new();
    loop {
        let query = format!("query={THREADS_QUERY}");
        let (o, rp, nn) = (
            format!("owner={owner}"),
            format!("repo={repo}"),
            format!("n={n}"),
        );
        let af = format!("after={after}");
        let mut args = vec![
            "api", "graphql", "-f", &query, "-F", &o, "-F", &rp, "-F", &nn,
        ];
        if !after.is_empty() {
            args.extend(["-F", &af]);
        }
        let resp: ThreadsResponse = gh_json(&args)?;
        let threads = resp.data.repository.pull_request.review_threads;
        for t in &threads.nodes {
            let Some(first) = t.comments.nodes.first() else {
                continue;
            };
            let s = ThreadState {
                resolved: t.is_resolved,
                outdated: t.is_outdated,
                resolved_by: t
                    .resolved_by
                    .as_ref()
                    .map_or(String::new(), |l| l.login.clone()),
            };
            out.insert(first.database_id, s);
        }
        if !threads.page_info.has_next_page {
            return Ok(out);
        }
        if !cursor_re().is_match(&threads.page_info.end_cursor) {
            return Err(Error::new(format!(
                "not a page cursor: {}",
                gostrings::strconv::quote(&threads.page_info.end_cursor)
            )));
        }
        after = threads.page_info.end_cursor;
    }
}

gojson::go_struct! {
    struct ReviewerId as r#"struct { ID int64 "json:\"id\"" }"# {
        pub id: i64 = "id" as "int64",
    }
}

gojson::go_struct! {
    struct RequiredReviewer as r#"struct { FilePatterns []string "json:\"file_patterns\""; MinimumApprovals int "json:\"minimum_approvals\""; Reviewer struct { ID int64 "json:\"id\"" } "json:\"reviewer\"" }"# {
        pub file_patterns: Vec<String> = "file_patterns" as "[]string",
        pub minimum_approvals: i64 = "minimum_approvals" as "int",
        pub reviewer: ReviewerId = "reviewer" as r#"struct { ID int64 "json:\"id\"" }"#,
    }
}

gojson::go_struct! {
    struct RuleParameters as r#"struct { RequiredApprovingReviewCount int "json:\"required_approving_review_count\""; RequireCodeOwnerReview bool "json:\"require_code_owner_review\""; RequiredReviewers []struct { FilePatterns []string "json:\"file_patterns\""; MinimumApprovals int "json:\"minimum_approvals\""; Reviewer struct { ID int64 "json:\"id\"" } "json:\"reviewer\"" } "json:\"required_reviewers\"" }"# {
        pub required_approving_review_count: i64 = "required_approving_review_count" as "int",
        pub require_code_owner_review: bool = "require_code_owner_review" as "bool",
        pub required_reviewers: Vec<RequiredReviewer> = "required_reviewers" as r#"[]struct { FilePatterns []string "json:\"file_patterns\""; MinimumApprovals int "json:\"minimum_approvals\""; Reviewer struct { ID int64 "json:\"id\"" } "json:\"reviewer\"" }"#,
    }
}

gojson::go_struct! {
    /// One rule a ruleset puts on a branch.
    struct BranchRule as "pr.branchRule" {
        pub r#type: String = "type" as "string",
        pub parameters: RuleParameters = "parameters" as r#"struct { RequiredApprovingReviewCount int "json:\"required_approving_review_count\""; RequireCodeOwnerReview bool "json:\"require_code_owner_review\""; RequiredReviewers []struct { FilePatterns []string "json:\"file_patterns\""; MinimumApprovals int "json:\"minimum_approvals\""; Reviewer struct { ID int64 "json:\"id\"" } "json:\"reviewer\"" } "json:\"required_reviewers\"" }"#,
    }
}

gojson::go_struct! {
    struct Team as r#"struct { ID int64 "json:\"id\""; Slug string "json:\"slug\"" }"# {
        pub id: i64 = "id" as "int64",
        pub slug: String = "slug" as "string",
    }
}

gojson::go_struct! {
    struct Member as "struct { Login string }" {
        pub login: String = "Login" as "string",
    }
}

/// Who must approve, from the base branch's rulesets and CODEOWNERS. Review requests say
/// nothing: GitHub requests nobody while a PR is a draft, and a ruleset's required reviewers
/// (a team that must approve on matching paths) never appear there at all. It returns the
/// rows to print, the team slugs still owed, and whether the base has a pull request rule
/// at all.
fn required_reviews(
    owner: &str,
    repo: &str,
    pr: &GithubPr,
    files: &[String],
) -> (Vec<String>, Vec<String>, bool) {
    let Ok(list) = gh_json::<Vec<BranchRule>>(&[
        "api",
        &format!("repos/{owner}/{repo}/rules/branches/{}", pr.base_ref_name),
    ]) else {
        return (
            vec!["  (ruleset unreadable)".to_string()],
            Vec::new(),
            false,
        );
    };
    let Some(rule) = list.iter().find(|r| r.r#type == "pull_request") else {
        return (
            vec![format!(
                "  none (no pull_request rule on {})",
                pr.base_ref_name
            )],
            Vec::new(),
            false,
        );
    };
    let params = &rule.parameters;
    let mut approved_by: HashMap<String, bool> = HashMap::new();
    for rv in &pr.reviews {
        if rv.state == "APPROVED" {
            approved_by.insert(rv.author.login.clone(), true);
        }
    }
    let approved = |m: &str| approved_by.get(m).copied().unwrap_or(false);
    let mut rows = vec![format!(
        "  base {}: {} approving review(s){}",
        pr.base_ref_name,
        params.required_approving_review_count,
        iff(
            params.require_code_owner_review,
            ", code owner review required",
            ""
        )
    )];
    let mut owed = Vec::new();
    if !params.required_reviewers.is_empty() {
        let mut teams: HashMap<i64, String> = HashMap::new();
        let _ = gh_pages(
            |p: Vec<Team>| {
                for t in p {
                    teams.insert(t.id, t.slug);
                }
            },
            &[&format!("orgs/{owner}/teams?per_page=100")],
        );
        for rr in &params.required_reviewers {
            let hit = files
                .iter()
                .any(|f| rr.file_patterns.iter().any(|pat| glob_match(pat, f)));
            if !hit {
                continue;
            }
            let slug = or_else(
                teams.get(&rr.reviewer.id).map_or("", |s| s.as_str()),
                &rr.reviewer.id.to_string(),
            );
            let mut status = "approval unknown (members unreadable)".to_string();
            if !slug_re().is_match(&slug) {
                status = format!(
                    "approval unknown (not a team slug: {})",
                    gostrings::strconv::quote(&slug)
                );
            } else if let Some(members) = team_members(owner, &slug) {
                status = "owes approval".to_string();
                if members.iter().any(|m| approved(m)) {
                    status = "APPROVED".to_string();
                }
            }
            if status != "APPROVED" {
                owed.push(slug.clone());
            }
            rows.push(format!(
                "  {slug} must approve ({}) on {}: {status}",
                rr.minimum_approvals.max(1),
                rr.file_patterns.join(", ")
            ));
        }
    }
    if params.require_code_owner_review {
        rows.extend(code_owner_rows(
            owner,
            repo,
            &pr.base_ref_name,
            files,
            &approved_by,
            &pr.review_decision,
        ));
    }
    (rows, owed, true)
}

/// A ruleset file pattern's fnmatch: * and ? stay within a path segment and ** crosses
/// them, which path.Match can't express ("firewall-rules/**" never matched a file under
/// firewall-rules/ncus/).
pub(crate) fn glob_match(pat: &str, name: &str) -> bool {
    let mut re = String::from("^");
    let mut i = 0;
    while i < pat.len() {
        let rest = &pat[i..];
        if rest.starts_with("**/") {
            re.push_str("(?:.*/)?");
            i += 3;
        } else if rest.starts_with("**") {
            re.push_str(".*");
            i += 2;
        } else if rest.starts_with('*') {
            re.push_str("[^/]*");
            i += 1;
        } else if rest.starts_with('?') {
            re.push_str("[^/]");
            i += 1;
        } else {
            let c = rest.chars().next().expect("a character");
            re.push_str(&quote_meta(&c.to_string()));
            i += c.len_utf8();
        }
    }
    re.push('$');
    regex::Regex::new(&re).is_ok_and(|r| r.is_match(name))
}

fn code_owner_rows(
    owner: &str,
    repo: &str,
    base: &str,
    files: &[String],
    approved_by: &HashMap<String, bool>,
    decision: &str,
) -> Vec<String> {
    let mut body = String::new();
    for p in [".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"] {
        let Some(raw) = gh_optional(&[
            "api",
            &format!("repos/{owner}/{repo}/contents/{p}?ref={base}"),
            "--jq",
            ".content",
        ]) else {
            continue;
        };
        if let Some(dec) = base64_std(&no_space(&text(&raw))) {
            body = text(&dec);
            break;
        }
    }
    if body.is_empty() {
        return Vec::new();
    }
    let mut entries: Vec<(String, Vec<String>)> = Vec::new();
    for line in body.split('\n') {
        let (line, _, _) = cut(line, "#");
        let fields = gostrings::strings::fields(line);
        if let Some((first, rest)) = fields.split_first() {
            entries.push((
                first.to_string(),
                rest.iter().map(|s| s.to_string()).collect(),
            ));
        }
    }
    let mut by_owner: HashMap<String, Vec<String>> = HashMap::new();
    let mut order: Vec<String> = Vec::new();
    for f in files {
        let mut found: Option<&Vec<String>> = None;
        for (pat, who) in &entries {
            let p = gostrings::strings::trim_prefix(pat, "/");
            let m1 = gopath::unix::match_(p, f).unwrap_or(false);
            let m2 =
                gopath::unix::match_(&format!("{}/*", gostrings::strings::trim_suffix(p, "/")), f)
                    .unwrap_or(false);
            if pat == "*" || m1 || m2 || (p.ends_with('/') && f.starts_with(p)) {
                found = Some(who);
            }
        }
        if let Some(who) = found {
            let key = who.join(" ");
            if !by_owner.contains_key(&key) {
                order.push(key.clone());
            }
            by_owner.entry(key).or_default().push(f.clone());
        }
    }
    if order.is_empty() {
        return vec!["  code owners: none match the changed files".to_string()];
    }
    let mut rows = Vec::new();
    for key in &order {
        let owners = gostrings::strings::fields(key);
        let names: Vec<String> = owners.iter().map(|who| persona(who)).collect();
        let owners: Vec<String> = owners.iter().map(|s| s.to_string()).collect();
        rows.push(format!(
            "  code owners {} on {}: {}",
            names.join(", "),
            by_owner[key].join(", "),
            code_owner_status(owner, &owners, approved_by, decision)
        ));
    }
    rows
}

/// Whether a CODEOWNERS line's owners have approved: an approver among them by name, else
/// GitHub's review decision, the only read that is never wrong about a code owner. A bare
/// "code owner review required" read as still owed once (PE-1657's docs PR, approved by a
/// lead).
fn code_owner_status(
    org: &str,
    owners: &[String],
    approved_by: &HashMap<String, bool>,
    decision: &str,
) -> String {
    let approved = |m: &str| approved_by.get(m).copied().unwrap_or(false);
    let mut by: Vec<String> = Vec::new();
    for who in owners {
        let who = gostrings::strings::trim_prefix(who, "@");
        if let Some(team) = who.strip_prefix(&format!("{org}/")) {
            if !slug_re().is_match(team) {
                continue;
            }
            if let Some(members) = team_members(org, team) {
                for m in members {
                    if approved(&m) && !by.contains(&m) {
                        by.push(m);
                    }
                }
            }
        } else if approved(who) && !by.iter().any(|b| b == who) {
            by.push(who.to_string());
        }
    }
    if !by.is_empty() {
        return format!("APPROVED by {}", by.join(", "));
    }
    if decision == "APPROVED" {
        return "APPROVED (GitHub's review decision)".to_string();
    }
    "owes approval".to_string()
}

fn team_members(org: &str, slug: &str) -> Option<Vec<String>> {
    let mut members = Vec::new();
    let r = gh_pages(
        |p: Vec<Member>| members.extend(p.into_iter().map(|m| m.login)),
        &[&format!("orgs/{org}/teams/{slug}/members?per_page=100")],
    );
    r.ok().map(|_| members)
}

// Values read back from GitHub go on to gh's command line, after a literal prefix. Each is
// checked against the shape GitHub itself guarantees first, so the command line never
// carries anything the API wasn't entitled to say.
pub(crate) fn sha_re() -> &'static regex::Regex {
    re!(r"^[0-9a-f]{7,40}$")
}
fn slug_re() -> &'static regex::Regex {
    re!(r"^[a-z0-9][a-z0-9-]{0,99}$")
}
fn cursor_re() -> &'static regex::Regex {
    re!(r"^[A-Za-z0-9+/=_][A-Za-z0-9+/=_-]{0,199}$")
}
fn ref_bad_re() -> &'static regex::Regex {
    re!(r"[\x00-\x1f\x7f ~^:?*\[\\]|\.\.|@\{|//")
}

pub(crate) fn check_sha(s: &str) -> Result<String> {
    if !sha_re().is_match(s) {
        return Err(Error::new(format!(
            "not a commit sha: {}",
            gostrings::strconv::quote(s)
        )));
    }
    Ok(s.to_string())
}

/// git's own rules for a branch name (check-ref-format), which GitHub enforces on every ref
/// it stores.
pub(crate) fn check_branch(s: &str) -> Result<()> {
    if s.is_empty()
        || s.starts_with('-')
        || s.starts_with('/')
        || s.ends_with('/')
        || s.ends_with('.')
        || s.ends_with(".lock")
        || s.starts_with('.')
        || s.contains("/.")
        || ref_bad_re().is_match(s)
        || s.len() > 255
    {
        return Err(Error::new(format!(
            "not a branch name: {}",
            gostrings::strconv::quote(s)
        )));
    }
    Ok(())
}

fn unique_sorted(re: &regex::Regex, bodies: &[String]) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    for b in bodies {
        out.extend(re.find_iter(b).map(|m| m.as_str().to_string()));
    }
    gostrings::slices::sort(&mut out);
    out.dedup();
    out
}

pub(crate) fn or_else(s: &str, def: &str) -> String {
    if s.is_empty() {
        def.to_string()
    } else {
        s.to_string()
    }
}

pub(crate) fn iff<'a>(c: bool, a: &'a str, b: &'a str) -> &'a str {
    if c { a } else { b }
}

/// Go's `s[:n]` of a string, by bytes. A cut inside a character leaves Go's string with a
/// partial character; here its bytes become U+FFFD, a stated difference.
pub(crate) fn truncate(s: &str, n: usize) -> String {
    if s.len() <= n {
        return s.to_string();
    }
    String::from_utf8_lossy(&s.as_bytes()[..n]).into_owned()
}
