//! Why a skipped job was skipped (skipped.go). A skipped job has no log: Forgejo decided
//! from its workflow not to run it. What says why is in that workflow, which Forgejo doesn't
//! hand back with the job, so reason reads the file Forgejo read when it made the run.
//!
//! Go walks the workflow's jobs as a map, in no set order; this walks them in the file's
//! order. Where two jobs' names match a listed job equally well, or two jobs call shared
//! workflows, Go's answer is its map's order and this one's is the file's.

use std::collections::HashMap;

use crate::deliver::SUITES_REPO;
use crate::gh::short;
use crate::gore::{atoi, cut, re, submatch, trim};
use crate::goyaml::{Kind, Node, WorkflowDoc, WorkflowJob, unmarshal_workflow};
use crate::logs::job_url;
use crate::{Error, Result};

/// A condition that decides for itself whether a failed need matters; without one Forgejo
/// puts success() in front, as GitHub does.
fn status_check() -> &'static regex::Regex {
    re!(r"(?-u:\b)(always|success|failure|cancelled)[\t\n\f\r ]*\(")
}

fn space() -> &'static regex::Regex {
    re!(r"[\t\n\f\r ]+")
}

fn full_sha() -> &'static regex::Regex {
    re!(r"^[0-9a-f]{40}([0-9a-f]{24})?$")
}

/// One workflow file at the commit a run read it from.
#[derive(Clone, Debug, Default, PartialEq, Eq, Hash)]
struct WorkflowSource {
    repo: String,
    sha: String,
    path: String,
}

/// Says why jobs were skipped, reading each run and file once.
pub(crate) struct SkipReader<'c> {
    c: &'c forgejo::Client,
    runs: HashMap<i64, forgejo::Run>,
    files: HashMap<WorkflowSource, WorkflowDoc>,
}

impl<'c> SkipReader<'c> {
    pub(crate) fn new(c: &'c forgejo::Client) -> SkipReader<'c> {
        SkipReader {
            c,
            runs: HashMap::new(),
            files: HashMap::new(),
        }
    }

    /// Why Forgejo skipped j, one line.
    pub(crate) fn reason(&mut self, repo: &str, j: &forgejo::Job, all: &[forgejo::Job]) -> String {
        match self.read(repo, j, all) {
            Ok(reason) => reason,
            Err(e) => format!("skipped by its workflow; reading the condition failed: {e}"),
        }
    }

    fn read(&mut self, repo: &str, j: &forgejo::Job, all: &[forgejo::Job]) -> Result<String> {
        let c = self.c;
        let Some(m) = submatch(job_url(), &j.html_url) else {
            return Err(Error::new(format!(
                "{} names no run",
                gostrings::strconv::quote(&j.html_url)
            )));
        };
        let index = atoi(&m[1]);
        let run = match self.runs.get(&index) {
            Some(run) => run.clone(),
            None => {
                let run = c.run(repo, index)?;
                self.runs.insert(index, run.clone());
                run
            }
        };
        let src = run_workflow(c, repo, &run)?;
        let mut doc = self.workflow(&src)?;
        let mut found = find_job(&doc, &j.name);
        if found.is_none() {
            // A job from a workflow another job calls (uses:) is listed under its own name.
            let callers: Vec<WorkflowJob> = doc
                .jobs
                .iter()
                .flatten()
                .map(|(_, def)| def.clone())
                .filter(|def| !def.uses.is_empty())
                .collect();
            for caller in callers {
                let called = called_workflow(c, &src, &caller.uses, &run.created)?;
                let inner = self.workflow(&called)?;
                if let Some(f) = find_job(&inner, &j.name) {
                    found = Some(f);
                    doc = inner;
                    break;
                }
            }
        }
        let Some((_, def)) = found else {
            return Err(Error::new(format!(
                "{} has no job named {}",
                src.path,
                gostrings::strconv::quote(&j.name)
            )));
        };
        let cond = condition(&def.r#if.value);
        if !status_check().is_match(&cond) {
            for need in str_list(&def.needs) {
                let status = need_status(&doc, &need, all);
                if !status.is_empty() && status != "success" {
                    return Ok(format!("skipped: it needs {need}, which {}", said(&status)));
                }
            }
        }
        if cond.is_empty() {
            return Ok("skipped, though its workflow gives it no condition".to_string());
        }
        Ok(format!("skipped: its condition was false: if: {cond}"))
    }

    fn workflow(&mut self, src: &WorkflowSource) -> Result<WorkflowDoc> {
        if let Some(doc) = self.files.get(src) {
            return Ok(doc.clone());
        }
        let data = self.c.file(&src.repo, &src.sha, &src.path)?;
        let (doc, err) = unmarshal_workflow(&data);
        if let Some(e) = err {
            return Err(Error::new(format!(
                "{} at {}: {e}",
                src.path,
                short(&src.sha)
            )));
        }
        self.files.insert(src.clone(), doc.clone());
        Ok(doc)
    }
}

/// An if: as one line, without the ${{ }} it may be written in.
pub(crate) fn condition(raw: &str) -> String {
    let mut cond = trim(&space().replace_all(raw, " "));
    if let Some(inner) = cond.strip_prefix("${{")
        && let Some(inner) = inner.strip_suffix("}}")
        && !inner.contains("${{")
    {
        cond = trim(inner);
    }
    cond
}

fn said(status: &str) -> String {
    match status {
        "failure" => "failed".into(),
        "cancelled" => "was cancelled".into(),
        "skipped" => "was skipped".into(),
        _ => format!("is {status}"),
    }
}

/// A field written as one string or a list of them.
pub(crate) fn str_list(n: &Node) -> Vec<String> {
    match n.kind {
        Kind::Scalar => vec![n.value.clone()],
        Kind::Sequence => n.content.iter().map(|item| item.value.clone()).collect(),
        _ => Vec::new(),
    }
}

/// How the jobs listed for the workflow job key ended: the worst, when a matrix lists
/// several; "" when none is listed.
fn need_status(doc: &WorkflowDoc, key: &str, all: &[forgejo::Job]) -> String {
    let mut status = String::new();
    for j in all {
        if let Some((k, _)) = find_job(doc, &j.name)
            && k == key
            && (status.is_empty() || status == "success")
        {
            status = j.status.clone();
        }
    }
    status
}

/// The job the listed name is, which is the job's name: (or its key) with what its
/// expressions became, and a matrix job's values after it.
pub(crate) fn find_job(doc: &WorkflowDoc, listed: &str) -> Option<(String, WorkflowJob)> {
    let (mut best, mut best_len): (Option<&str>, i64) = (None, -1);
    for (key, def) in doc.jobs.iter().flatten() {
        let name = if def.name.is_empty() {
            key.as_str()
        } else {
            def.name.as_str()
        };
        let (mut prefix, mut templated) = (name, false);
        if let Some(i) = name.find("${{") {
            (prefix, templated) = (&name[..i], true);
        }
        let mut matches = listed == name || listed.starts_with(&format!("{name} ("));
        if templated {
            // A name that is all expression says nothing to match on.
            matches = !prefix.is_empty() && listed.starts_with(prefix);
        }
        if matches && prefix.len() as i64 > best_len {
            (best, best_len) = (Some(key.as_str()), prefix.len() as i64);
        }
    }
    let best = best?;
    Some((best.to_string(), doc.job(best).cloned().unwrap_or_default()))
}

/// The file run was made from. A suite's (its ID has the suite's folder, like
/// release/ci.yml) is pipeline-templates' at CI_SUITES_REF or main, as that branch stood
/// when the run was made (Forgejo patch 0010); the repo's own is in it at the run's commit.
fn run_workflow(c: &forgejo::Client, repo: &str, run: &forgejo::Run) -> Result<WorkflowSource> {
    if run.workflow.is_empty() {
        return Err(Error::new("Forgejo names no workflow for the run"));
    }
    if run.workflow.contains('/') {
        let r = suites_ref(c, repo)?;
        let path = format!("suites/{}", run.workflow);
        let sha = commit_as_of(c, SUITES_REPO, &r, &path, &run.created)?;
        return Ok(WorkflowSource {
            repo: SUITES_REPO.to_string(),
            sha,
            path,
        });
    }
    for dir in [
        ".forgejo/workflows/",
        ".gitea/workflows/",
        ".github/workflows/",
    ] {
        let src = WorkflowSource {
            repo: repo.to_string(),
            sha: run.commit_sha.clone(),
            path: format!("{dir}{}", run.workflow),
        };
        match c.file(&src.repo, &src.sha, &src.path) {
            Ok(_) => return Ok(src),
            Err(e) if e.kind() == forgejo::Kind::NotFound => {}
            Err(e) => return Err(e.into()),
        }
    }
    Err(Error::new(format!(
        "{repo} has no workflow {} at {}",
        run.workflow,
        short(&run.commit_sha)
    )))
}

gojson::go_struct! {
    struct Variable as r#"struct { Data string "json:\"data\"" }"# {
        pub data: String = "data" as "string",
    }
}

/// The branch of the suites a repository runs: its CI_SUITES_REF variable, or main.
fn suites_ref(c: &forgejo::Client, repo: &str) -> Result<String> {
    match c.get::<Variable>(&format!("/repos/{repo}/actions/variables/CI_SUITES_REF")) {
        Err(e) if e.kind() == forgejo::Kind::NotFound => Ok("main".into()),
        Ok(v) if trim(&v.data).is_empty() => Ok("main".into()),
        Ok(v) => Ok(trim(&v.data)),
        Err(e) => Err(e.into()),
    }
}

/// The file a uses: names, as it stood when the run was made.
fn called_workflow(
    c: &forgejo::Client,
    from: &WorkflowSource,
    uses: &str,
    created: &str,
) -> Result<WorkflowSource> {
    if let Some(path) = uses.strip_prefix("./") {
        return Ok(WorkflowSource {
            repo: from.repo.clone(),
            sha: from.sha.clone(),
            path: path.to_string(),
        });
    }
    let (target, r, ok) = cut(uses, "@");
    let parts: Vec<&str> = target.splitn(3, '/').collect();
    if !ok || parts.len() < 3 {
        return Err(Error::new(format!("can't read uses: {uses}")));
    }
    let repo = format!("{}/{}", parts[0], parts[1]);
    let sha = commit_as_of(c, &repo, r, parts[2], created)?;
    Ok(WorkflowSource {
        repo,
        sha,
        path: parts[2].to_string(),
    })
}

gojson::go_struct! {
    struct CommitDate as r#"struct { Date string "json:\"date\"" }"# {
        pub date: String = "date" as "string",
    }
}

gojson::go_struct! {
    struct CommitCommitter as r#"struct { Committer struct { Date string "json:\"date\"" } "json:\"committer\"" }"# {
        pub committer: CommitDate = "committer" as r#"struct { Date string "json:\"date\"" }"#,
    }
}

gojson::go_struct! {
    struct CommitEntry as r#"struct { SHA string "json:\"sha\""; Commit struct { Committer struct { Date string "json:\"date\"" } "json:\"committer\"" } "json:\"commit\"" }"# {
        pub sha: String = "sha" as "string",
        pub commit: CommitCommitter = "commit" as r#"struct { Committer struct { Date string "json:\"date\"" } "json:\"committer\"" }"#,
    }
}

/// The last commit on ref to change path no later than created.
fn commit_as_of(
    c: &forgejo::Client,
    repo: &str,
    r: &str,
    path: &str,
    created: &str,
) -> Result<String> {
    if full_sha().is_match(r) {
        return Ok(r.to_string());
    }
    let at = gotime::parse(gotime::RFC3339, created).map_err(|e| {
        Error::new(format!(
            "the run's creation time {}: {e}",
            gostrings::strconv::quote(created)
        ))
    })?;
    // Go's url.Values.Encode: sorted by key.
    let q = [
        ("files", "false"),
        ("limit", "50"),
        ("path", path),
        ("sha", r),
        ("stat", "false"),
        ("verification", "false"),
    ]
    .iter()
    .map(|(k, v)| format!("{}={}", forgejo::query_escape(k), forgejo::query_escape(v)))
    .collect::<Vec<_>>()
    .join("&");
    let commits: Vec<CommitEntry> = c.get(&format!("/repos/{repo}/commits?{q}"))?;
    for cm in &commits {
        if let Ok(when) = gotime::parse(gotime::RFC3339, &cm.commit.committer.date)
            && !when.after(&at)
        {
            return Ok(cm.sha.clone());
        }
    }
    Err(Error::new(format!(
        "no commit of {path} on {r} in {repo} is from before the run"
    )))
}
