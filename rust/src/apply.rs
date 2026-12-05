//! After the merge (apply.go): apply_watch follows a merged PR's Terraform run on main, and
//! apply_manual dispatches the gated manual plan-and-apply for the one case the merge apply
//! can't cover. In a tofu repo the apply is what releases a merge, so the strip has it as
//! the merged PR's release stage, as a home repo's release run is: running, passed or
//! failed, with its times. A read of a merged PR finds the same stage (github_stages), so
//! strip-owner follows the apply while it runs.

use std::collections::{HashMap, HashSet};
use std::io::Write;
use std::sync::RwLock;
use std::time::{Duration, Instant};

use strip_protocol::{CHECK_FAILED, CHECK_PASSED, CHECK_RUNNING, CHECK_WAITING};

use crate::checks::RELEASE_WAIT;
use crate::gh::{Ref, digits, gh_json, gh_json_into, gh_optional, runs, short};
use crate::gore::{base64_std, no_space, now_format, now_unix, re, say, text, trim, unix};
use crate::note::{Stages, note};
use crate::status::{clock, first_of, read};
use crate::{Error, Result};

/// A prefix: "Terraform" (apps tiers), "Terraform Environments" (tf-shared-services).
const APPLY_WORKFLOW: &str = "Terraform";
const MANUAL_WORKFLOW: &str = "terraform-manual.yaml";

/// The wait between polls; settable so tests needn't wait.
pub(crate) static APPLY_EVERY: RwLock<Duration> = RwLock::new(Duration::from_secs(30));

/// The wait between looks for a run just dispatched.
pub(crate) static MANUAL_APPEARS: RwLock<Duration> = RwLock::new(Duration::from_secs(5));

fn apply_err_re() -> &'static regex::Regex {
    re!(r"(Error: |AuthorizationFailed|Saved plan is stale|##\[error\])")
}

fn apply_noise_re() -> &'static regex::Regex {
    re!(r#"(echo "::error|\{ echo|awk )"#)
}

pub(crate) fn apply_line_re() -> &'static regex::Regex {
    re!(r"^(Plan: .*|Apply complete!.*|No changes\..*)$")
}

fn log_stamp_re() -> &'static regex::Regex {
    re!(r"^.*?[0-9]{4}-[0-9][0-9]-[0-9][0-9]T[0-9:.]+Z ")
}

fn on_push_inline_re() -> &'static regex::Regex {
    re!(r"^on:[\t\n\f\r ]*(push[\t\n\f\r ]*$|\[[^\]]*(?-u:\b)push(?-u:\b))")
}

/// Go's `time.Now().Format("15:04:05")`.
pub(crate) fn stamp() -> String {
    now_format("15:04:05")
}

fn pause(every: &RwLock<Duration>) {
    std::thread::sleep(*every.read().unwrap());
}

gojson::go_struct! {
    pub(crate) struct WorkflowRun as "pr.workflowRun" {
        pub id: i64 = "id" as "int64",
        pub name: String = "name" as "string",
        pub status: String = "status" as "string",
        pub conclusion: String = "conclusion" as "string",
        pub html_url: String = "html_url" as "string",
        pub workflow_id: i64 = "workflow_id" as "int64",
        pub created_at: String = "created_at" as "string",
        pub run_started: String = "run_started_at" as "string",
        pub updated: String = "updated_at" as "string",
    }
}

/// A run as the release stage it is.
pub(crate) fn stage_of(sha: &str, r: Option<&WorkflowRun>) -> Stages {
    let mut st = Stages {
        merge: sha.to_string(),
        release: CHECK_WAITING.into(),
        ..Default::default()
    };
    let Some(r) = r else {
        return st;
    };
    (st.release_started, st.release_run) = (unix(&r.run_started), r.html_url.clone());
    if r.status != "completed" && st.release_started > 0 {
        st.release = CHECK_RUNNING.into();
    } else if r.status != "completed" {
    } else if r.conclusion == "success" {
        (st.release, st.released) = (CHECK_PASSED.into(), unix(&r.updated));
    } else {
        (st.release, st.released) = (CHECK_FAILED.into(), unix(&r.updated));
    }
    st
}

/// The newest run on sha of one of flows.
pub(crate) fn apply_run<'a>(
    runs: &'a [WorkflowRun],
    flows: &HashSet<i64>,
) -> Option<&'a WorkflowRun> {
    let mut run: Option<&WorkflowRun> = None;
    for r in runs {
        if flows.contains(&r.workflow_id) && run.is_none_or(|cur| r.id > cur.id) {
            run = Some(r);
        }
    }
    run
}

/// A merged GitHub PR's release stage: the Terraform apply its merge commit's push starts,
/// or where that failed or never ran, the newest manual apply started since the merge,
/// which applies main and so the merge with it. A repo with no such workflow has none, and
/// neither has a merge whose apply never started within RELEASE_WAIT. A failed read leaves
/// it waiting.
pub(crate) fn github_stages(repo: &str, sha: &str, merged: i64) -> Stages {
    if !crate::github::sha_re().is_match(sha) {
        return Stages::default();
    }
    let waiting = || Stages {
        merge: sha.to_string(),
        release: CHECK_WAITING.into(),
        ..Default::default()
    };
    let Ok(flows) = apply_workflows(repo, sha) else {
        return waiting();
    };
    let st = Stages {
        merge: sha.to_string(),
        ..Default::default()
    };
    if flows.is_empty() {
        return st;
    }
    let Ok(runs) = push_runs(repo, sha) else {
        return waiting();
    };
    let mut run = apply_run(&runs, &flows).cloned();
    if run
        .as_ref()
        .is_none_or(|r| r.status == "completed" && r.conclusion != "success")
        && let Ok(manual) = manual_runs(repo)
    {
        for m in &manual {
            if unix(&m.created_at) >= merged && run.as_ref().is_none_or(|r| m.id > r.id) {
                run = Some(m.clone());
                break;
            }
        }
    }
    if run.is_none() && now_unix() - merged >= RELEASE_WAIT {
        return st;
    }
    stage_of(sha, run.as_ref())
}

/// Records where a merged PR's apply stands: a read of the whole PR, which finds its
/// release stage as strip-owner's own reads do.
fn note_stage(r: &Ref) {
    if let Err(e) = read(r, "", false, &mut std::io::sink()) {
        eprintln!("the strip didn't get {r}: {e}");
    }
}

gojson::go_struct! {
    struct MergeCommitOid as r#"struct { OID string "json:\"oid\"" }"# {
        pub oid: String = "oid" as "string",
    }
}

gojson::go_struct! {
    struct ApplyView as r#"struct { State string "json:\"state\""; MergedAt string "json:\"mergedAt\""; MergeCommit *struct { OID string "json:\"oid\"" } "json:\"mergeCommit\"" }"# {
        pub state: String = "state" as "string",
        pub merged_at: String = "mergedAt" as "string",
        pub merge_commit: Option<MergeCommitOid> = "mergeCommit" as r#"*struct { OID string "json:\"oid\"" }"#,
    }
}

/// Waits for the PR to merge, then for the push-triggered Terraform run on the merge commit
/// to complete, and prints how it ended; on failure, the error lines from the failed job,
/// so the cause is in the transcript. A repo with no Terraform workflow that runs on push
/// (a repo of workflow_call templates, say) has nothing to apply: the merge is printed with
/// the repo's own push runs on the merge commit, and that is the end. A failed main apply
/// is never rerun or dispatched: the change is merged and unapplied, and the next merge to
/// the repo carries it.
pub fn apply_watch(r: &Ref, timeout: Duration, w: &mut dyn Write) -> Result<()> {
    let deadline = Instant::now() + timeout;
    let mut sha = String::new();
    let mut flows = HashSet::new();
    while sha.is_empty() {
        let v: ApplyView = gh_json(&[
            "pr",
            "view",
            &r.n(),
            "--repo",
            &r.repo,
            "--json",
            "state,mergedAt,mergeCommit",
        ])?;
        match v.state.as_str() {
            "MERGED" => {
                let Some(mc) = &v.merge_commit else {
                    return Err(Error::new("merged, but GitHub names no merge commit"));
                };
                sha = crate::github::check_sha(&mc.oid)?;
                say!(
                    w,
                    "{} {r} merged {} as {}\n",
                    stamp(),
                    clock(&v.merged_at),
                    short(&sha)
                );
                flows = apply_workflows(&r.repo, &sha)?;
                if flows.is_empty() {
                    say!(
                        w,
                        "{} no {APPLY_WORKFLOW} workflow runs on push in {}: nothing to apply\n",
                        stamp(),
                        r.repo
                    );
                    let runs = push_runs(&r.repo, &sha)?;
                    for run in &runs {
                        say!(
                            w,
                            "  push run: {} {} {} {}\n",
                            run.name,
                            run.status,
                            run.conclusion,
                            run.html_url
                        );
                    }
                    note_stage(r);
                    return Ok(());
                }
                note_stage(r);
            }
            "CLOSED" => {
                say!(w, "{} {r} closed without merge\n", stamp());
                note(r, "closed", "closed without merge", "", "");
                return Err(Error::closed());
            }
            state => {
                say!(w, "{} {r} {state}, waiting for merge\n", stamp());
                if Instant::now() >= deadline {
                    return Err(Error::timed_out().then(" waiting for the merge"));
                }
                pause(&APPLY_EVERY);
            }
        }
    }

    let mut seen = false;
    let run = loop {
        let runs = push_runs(&r.repo, &sha)?;
        match apply_run(&runs, &flows) {
            None => say!(
                w,
                "{} no {APPLY_WORKFLOW} run on {} yet\n",
                stamp(),
                short(&sha)
            ),
            Some(run) => {
                say!(
                    w,
                    "{} {APPLY_WORKFLOW} run {} {} {}\n",
                    stamp(),
                    run.id,
                    run.status,
                    run.conclusion
                );
                if run.status == "completed" {
                    break run.clone();
                }
                if !seen {
                    seen = true;
                    note_stage(r);
                }
            }
        }
        if Instant::now() >= deadline {
            return Err(Error::timed_out().then(" waiting for the apply"));
        }
        pause(&APPLY_EVERY);
    };
    say!(w, "APPLY {} {}\n", run.conclusion, run.html_url);
    note_stage(r);
    if run.conclusion == "success" {
        return Ok(());
    }
    print_failed_jobs(&r.repo, run.id, w, None)?;
    say!(
        w,
        "  Not rerun: the change is merged and unapplied; the next merge to this repo carries it.\n"
    );
    Err(Error::apply_failed())
}

gojson::go_struct! {
    struct RunList as r#"struct { Runs []pr.workflowRun "json:\"workflow_runs\"" }"# {
        pub runs: Vec<WorkflowRun> = "workflow_runs" as "[]pr.workflowRun",
    }
}

pub(crate) fn push_runs(repo: &str, sha: &str) -> Result<Vec<WorkflowRun>> {
    let out: RunList = gh_json(&[
        "api",
        &format!("repos/{repo}/actions/runs?event=push&head_sha={sha}&per_page=20"),
    ])?;
    Ok(out.runs)
}

gojson::go_struct! {
    struct WorkflowEntry as r#"struct { ID int64 "json:\"id\""; Name string "json:\"name\""; Path string "json:\"path\""; State string "json:\"state\"" }"# {
        pub id: i64 = "id" as "int64",
        pub name: String = "name" as "string",
        pub path: String = "path" as "string",
        pub state: String = "state" as "string",
    }
}

gojson::go_struct! {
    struct WorkflowList as r#"struct { Workflows []struct { ID int64 "json:\"id\""; Name string "json:\"name\""; Path string "json:\"path\""; State string "json:\"state\"" } "json:\"workflows\"" }"# {
        pub workflows: Vec<WorkflowEntry> = "workflows" as r#"[]struct { ID int64 "json:\"id\""; Name string "json:\"name\""; Path string "json:\"path\""; State string "json:\"state\"" }"#,
    }
}

/// The repo's active workflows named after APPLY_WORKFLOW that run on push, as of the merge
/// commit. A workflow GitHub still lists can be gone from the tree; a file that isn't there
/// runs on nothing.
pub(crate) fn apply_workflows(repo: &str, sha: &str) -> Result<HashSet<i64>> {
    let out: WorkflowList = gh_json(&[
        "api",
        &format!("repos/{repo}/actions/workflows?per_page=100"),
    ])?;
    let mut flows = HashSet::new();
    for f in &out.workflows {
        if !f.name.starts_with(APPLY_WORKFLOW)
            || f.state != "active"
            || !f.path.starts_with(".github/workflows/")
            || f.path.contains("..")
        {
            continue;
        }
        let Some(raw) = gh_optional(&[
            "api",
            &format!("repos/{repo}/contents/{}?ref={sha}", f.path),
            "--jq",
            ".content",
        ]) else {
            continue;
        };
        let Some(body) = base64_std(&no_space(&text(&raw))) else {
            continue;
        };
        if runs_on_push(&text(&body)) {
            flows.insert(f.id);
        }
    }
    Ok(flows)
}

/// A workflow file's trigger: `on: push`, `on: [push, …]`, or a `push:` key that is a
/// direct child of the `on:` block (at the block's own child indent, before the next
/// top-level key), so an input named push under workflow_call doesn't count.
pub(crate) fn runs_on_push(workflow: &str) -> bool {
    let lines: Vec<&str> = workflow.split('\n').collect();
    for (i, line) in lines.iter().enumerate() {
        if line.starts_with("on:") && on_push_inline_re().is_match(line) {
            return true;
        }
        if trim(line) != "on:" || line.starts_with(' ') {
            continue;
        }
        let mut child_indent: i64 = -1;
        for l in &lines[i + 1..] {
            let t = trim(l);
            if t.is_empty() || t.starts_with('#') {
                continue;
            }
            let indent = (l.len() - l.trim_start_matches([' ', '\t']).len()) as i64;
            if child_indent < 0 {
                if indent == 0 {
                    break;
                }
                child_indent = indent;
            }
            if indent < child_indent {
                break;
            }
            if indent == child_indent && t.starts_with("push:") {
                return true;
            }
        }
    }
    false
}

gojson::go_struct! {
    struct JobEntry as r#"struct { ID int64 "json:\"id\""; Name string "json:\"name\""; Conclusion string "json:\"conclusion\"" }"# {
        pub id: i64 = "id" as "int64",
        pub name: String = "name" as "string",
        pub conclusion: String = "conclusion" as "string",
    }
}

gojson::go_struct! {
    struct JobList as r#"struct { Jobs []struct { ID int64 "json:\"id\""; Name string "json:\"name\""; Conclusion string "json:\"conclusion\"" } "json:\"jobs\"" }"# {
        pub jobs: Vec<JobEntry> = "jobs" as r#"[]struct { ID int64 "json:\"id\""; Name string "json:\"name\""; Conclusion string "json:\"conclusion\"" }"#,
    }
}

/// Prints each failed job of a run with the error lines from its log; with lines set,
/// every job is also scanned for the lines it matches (plan and apply summaries).
pub(crate) fn print_failed_jobs(
    repo: &str,
    run_id: i64,
    w: &mut dyn Write,
    lines: Option<&regex::Regex>,
) -> Result<()> {
    let out: JobList = gh_json(&[
        "api",
        &format!("repos/{repo}/actions/runs/{run_id}/jobs?per_page=50"),
    ])?;
    for job in &out.jobs {
        if job.conclusion.is_empty() || job.conclusion == "skipped" {
            continue; // a job that never ran has no log
        }
        if lines.is_none() && job.conclusion != "failure" {
            continue;
        }
        let log = text(&runs(&[
            "api",
            &format!("repos/{repo}/actions/jobs/{}/logs", job.id),
        ])?);
        let mut seen: HashMap<String, bool> = HashMap::new();
        if let Some(lines) = lines {
            for line in log.split('\n') {
                let t = trim(&log_stamp_re().replace_all(line, ""));
                if lines.is_match(&t) && !seen.contains_key(&t) {
                    say!(w, "  {}: {t}\n", job.name);
                    seen.insert(t, true);
                }
            }
        }
        if job.conclusion != "failure" {
            continue;
        }
        say!(w, "  failed job: {}\n", job.name);
        for line in log.split('\n') {
            if !apply_err_re().is_match(line) || apply_noise_re().is_match(line) {
                continue;
            }
            let t = trim(&log_stamp_re().replace_all(line, ""));
            if !t.is_empty() && !seen.contains_key(&t) {
                say!(w, "    {t}\n");
                seen.insert(t, true);
            }
        }
    }
    Ok(())
}

gojson::go_struct! {
    struct GateReviewer as r#"struct { Login string "json:\"login\""; Slug string "json:\"slug\"" }"# {
        pub login: String = "login" as "string",
        pub slug: String = "slug" as "string",
    }
}

gojson::go_struct! {
    struct GateReview as r#"struct { Reviewer struct { Login string "json:\"login\""; Slug string "json:\"slug\"" } "json:\"reviewer\"" }"# {
        pub reviewer: GateReviewer = "reviewer" as r#"struct { Login string "json:\"login\""; Slug string "json:\"slug\"" }"#,
    }
}

gojson::go_struct! {
    struct GateEnvironment as r#"struct { Name string "json:\"name\"" }"# {
        pub name: String = "name" as "string",
    }
}

gojson::go_struct! {
    struct Pending as r#"struct { Environment struct { Name string "json:\"name\"" } "json:\"environment\""; Reviewers []struct { Reviewer struct { Login string "json:\"login\""; Slug string "json:\"slug\"" } "json:\"reviewer\"" } "json:\"reviewers\"" }"# {
        pub environment: GateEnvironment = "environment" as r#"struct { Name string "json:\"name\"" }"#,
        pub reviewers: Vec<GateReview> = "reviewers" as r#"[]struct { Reviewer struct { Login string "json:\"login\""; Slug string "json:\"slug\"" } "json:\"reviewer\"" }"#,
    }
}

/// Dispatches a tofu repo's manual plan-and-apply on main and follows it to its end, for
/// the one case the merge apply can't cover: a merged change whose PR plan couldn't run for
/// the plan identity, so no plan artifact exists and the no-op PR route dead-ends the same
/// way. The workflow plans fresh and applies under the apply identity, behind an
/// environment gate that a lead other than the dispatcher approves; the gate and who can
/// approve it are printed while it waits. run_id attaches to a run already dispatched;
/// mode is plan or apply.
pub fn apply_manual(
    r: &Ref,
    run_id: &str,
    mode: &str,
    timeout: Duration,
    w: &mut dyn Write,
) -> Result<()> {
    if mode != "plan" && mode != "apply" {
        return Err(Error::new(format!(
            "--mode must be plan or apply, not {}",
            gostrings::strconv::quote(mode)
        )));
    }
    if !run_id.is_empty() && !digits(run_id) {
        return Err(Error::new(format!(
            "--run must be a run id, not {}",
            gostrings::strconv::quote(run_id)
        )));
    }
    let deadline = Instant::now() + timeout;
    let base = format!("repos/{}/actions/", r.repo);
    let mut run_id = run_id.to_string();
    if run_id.is_empty() {
        let before: HashSet<i64> = manual_runs(&r.repo)?.iter().map(|r| r.id).collect();
        runs(&[
            "workflow",
            "run",
            MANUAL_WORKFLOW,
            "--repo",
            &r.repo,
            "--ref",
            "main",
            "-f",
            &format!("mode={mode}"),
        ])?;
        while run_id.is_empty() {
            if Instant::now() >= deadline {
                return Err(Error::new("the dispatched run never appeared"));
            }
            pause(&MANUAL_APPEARS);
            for m in manual_runs(&r.repo)? {
                if !before.contains(&m.id) {
                    run_id = m.id.to_string();
                    break;
                }
            }
        }
    }
    let run_path = format!("{base}runs/{run_id}");
    let mut wr = WorkflowRun::default();
    gh_json_into(&mut wr, &["api", &run_path])?;
    say!(
        w,
        "{} {} manual {mode} run {run_id} {}\n",
        stamp(),
        r.repo,
        wr.html_url
    );
    note_stage(r);

    let mut gate_said = false;
    loop {
        gh_json_into(&mut wr, &["api", &run_path])?;
        let pending: Vec<Pending> = gh_json(&["api", &format!("{run_path}/pending_deployments")])?;
        if !pending.is_empty() && !gate_said {
            for p in &pending {
                let who: Vec<&str> = p
                    .reviewers
                    .iter()
                    .map(|rv| first_of(&[&rv.reviewer.login, &rv.reviewer.slug]))
                    .collect();
                say!(
                    w,
                    "{} GATE {}: waiting for approval from {} (not the dispatcher)\n",
                    stamp(),
                    p.environment.name,
                    who.join(", ")
                );
                say!(w, "  {}\n", wr.html_url);
            }
            gate_said = true;
        } else if pending.is_empty() && gate_said {
            say!(w, "{} gate approved\n", stamp());
            note_stage(r);
            gate_said = false;
        }
        say!(
            w,
            "{} run {run_id} {} {}\n",
            stamp(),
            wr.status,
            wr.conclusion
        );
        if wr.status == "completed" {
            break;
        }
        if Instant::now() >= deadline {
            return Err(Error::timed_out());
        }
        pause(&APPLY_EVERY);
    }
    print_failed_jobs(&r.repo, wr.id, w, Some(apply_line_re()))?;
    say!(
        w,
        "MANUAL {} {} {}\n",
        gostrings::strings::to_upper(mode),
        wr.conclusion,
        wr.html_url
    );
    note_stage(r);
    if wr.conclusion == "success" {
        return Ok(());
    }
    Err(Error::apply_failed())
}

pub(crate) fn manual_runs(repo: &str) -> Result<Vec<WorkflowRun>> {
    let out: RunList = gh_json(&[
        "api",
        &format!("repos/{repo}/actions/workflows/{MANUAL_WORKFLOW}/runs?per_page=10"),
    ])?;
    Ok(out.runs)
}
