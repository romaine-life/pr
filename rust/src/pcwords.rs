//! Each home PC's word of installing a release (pcwords.go): at-update's on the activity
//! topic, or the release run's delivery job's lines for it, and a landing's batch (MQ-11)
//! where merge-queue holds an app release's delivery.

use std::collections::HashMap;
use std::sync::OnceLock;

use strip_protocol::{JOB_DELIVER, Note, PCResult, Target, code, link, new_notice};

use crate::Result;
use crate::deliver::{Look, SUITES_REPO, at_least, run_page};
use crate::gore::{atoi, path_base, re, submatch, text, trim};
use crate::pcs::{INSTALLED_SKEW, delivery_job, manifest_json};
use crate::times::forgejo_time;

impl Look {
    /// Reads each home PC's word of installing t's release, records each PC's result, and
    /// says whether every PC has installed it or is checked out, and what the session hears.
    /// A PC that failed holds the delivery (AGT-84). Only the delivery job's latest attempt
    /// counts: a failure heard before it began is of an earlier one (AGT-89).
    pub(crate) fn on_pcs(&self, n: &Note, t: &mut Target) -> Result<(bool, String)> {
        let (pcs, away) = self.pcs(&t.repo, &t.tag, &t.tool)?;
        let mut reports = Vec::new();
        if let Some(f) = &self.pc_reports {
            // A release is made after its merge, so nothing before the merge installed it.
            reports = f(&t.tool, n.merged)?;
        }
        t.pcs = Vec::new();
        for pc in &pcs {
            let mut r = PCResult {
                name: pc.clone(),
                away: away.contains(pc),
                ..Default::default()
            };
            for rep in &reports {
                if &rep.pc != pc {
                    continue;
                }
                if !rep.version.is_empty() && at_least(&rep.version, &t.tag) {
                    r = PCResult {
                        name: pc.clone(),
                        version: rep.version.clone(),
                        at: rep.at,
                        ..Default::default()
                    };
                } else if !rep.version.is_empty() {
                    r.runs = rep.version.clone();
                } else if rep.at >= t.since - INSTALLED_SKEW {
                    // A failure before the release was published is of an older one.
                    r = PCResult {
                        name: pc.clone(),
                        runs: r.runs.clone(),
                        away: r.away,
                        failed: rep.failed.clone(),
                        at: rep.at,
                        ..Default::default()
                    };
                }
            }
            t.pcs.push(r);
        }
        let mut run: Option<DeliveryRun> = None;
        if t.delivers && t.pcs.iter().any(|r| r.version.is_empty()) {
            run = self.delivery_run(t)?;
        }
        if run.as_ref().is_some_and(|r| r.held) {
            // A landing's batch holds its delivery and has no run to read yet.
            run = None;
        }
        if let Some(run) = &run {
            for r in t.pcs.iter_mut() {
                if r.version.is_empty() && !r.failed.is_empty() && r.at < run.since {
                    // A failure from before the delivery's latest attempt began is of an
                    // earlier one (AGT-89).
                    (r.failed, r.at) = (String::new(), 0);
                }
            }
            let words = delivery_words(
                &self.delivery_log(&run.repo, run.job.id),
                &pcs,
                &t.tool,
                &t.repo,
            );
            // What ran at-update on the PCs, as a PC's failure names it.
            let (runs, delivery) = if run.batch.is_empty() {
                (
                    "the release run's".to_string(),
                    "the release run's delivery".to_string(),
                )
            } else {
                (
                    format!("{}'s batch run's", run.batch),
                    format!("{}'s batch delivery", run.batch),
                )
            };
            let installer = t.installer();
            let tag = t.tag.clone();
            for r in t.pcs.iter_mut() {
                if !r.version.is_empty() {
                    continue;
                }
                let w = words.get(&r.name).cloned().unwrap_or_default();
                if !w.version.is_empty() && at_least(&w.version, &tag) {
                    *r = PCResult {
                        name: r.name.clone(),
                        version: w.version.clone(),
                        ..Default::default()
                    };
                } else if w.answered && w.refused.is_empty() && at_least(&w.answer_tag, &tag) {
                    // Its at-update's answer for this release, in a request naming several.
                    *r = PCResult {
                        name: r.name.clone(),
                        version: w.answer_tag.clone(),
                        ..Default::default()
                    };
                } else if !run.ended {
                    // Its run there is still going, or yet to start.
                } else if w.away {
                    (r.away, r.failed) = (true, String::new());
                } else if !w.refused.is_empty() {
                    // This release's own failure there, not another's that failed the PC's run.
                    r.failed = w.refused.clone();
                } else if !w.failed.is_empty() {
                    r.failed = w.failed.clone();
                } else if r.away && w.lines.is_empty() {
                    // Checked out and not reached: it takes the release at its next run.
                } else if w.up_to_date
                    || run.passed
                    || run.job.status == "failure" && !w.lines.is_empty()
                {
                    // at-update ran there to the end (AGT-81).
                    *r = PCResult {
                        name: r.name.clone(),
                        version: tag.clone(),
                        ..Default::default()
                    };
                } else if !r.failed.is_empty() {
                } else if run.job.status == "cancelled" {
                    r.failed =
                        format!("{delivery} was cancelled before this PC's {installer} answered");
                } else {
                    r.failed = format!("{runs} {installer} failed without saying why on this PC");
                }
            }
        }
        let (mut settled, mut failed) = (true, false);
        for r in &t.pcs {
            settled = settled && (!r.version.is_empty() || !r.failed.is_empty() || r.away);
            // A PC checked out takes the release at its next catch-up, so it holds nothing.
            failed = failed || !r.failed.is_empty() && !r.away;
        }
        if !settled {
            return Ok((false, String::new()));
        }
        if failed {
            return Ok((false, install_failed(n, t, run.as_ref())));
        }
        if let Some(f) = &self.pc_reports
            && t.pcs
                .iter()
                .any(|r| r.version.is_empty() && r.runs.is_empty())
        {
            // A PC checked out is named with the release it runs, read from as far back as
            // the topic keeps.
            let all = f(&t.tool, 0)?;
            for r in t.pcs.iter_mut() {
                if !r.version.is_empty() || !r.runs.is_empty() {
                    continue;
                }
                for rep in &all {
                    // Oldest first, so the last is what it runs.
                    if rep.pc == r.name && !rep.version.is_empty() {
                        r.runs = rep.version.clone();
                    }
                }
            }
        }
        Ok((true, String::new()))
    }

    /// What at-update installs repo's release at tag as, where this PC hasn't installed it:
    /// the app its manifest names after the repo, else its only app, else the repo's name.
    pub(crate) fn tool_of(&self, repo: &str, tag: &str) -> String {
        let name = path_base(repo);
        let Ok(Some((file, data))) = self.manifest_at(repo, tag) else {
            return name;
        };
        let Ok(json) = manifest_json(file, &data) else {
            return name;
        };
        let Ok(m) = gojson::unmarshal::<AppsOnly>(&json) else {
            return name;
        };
        let apps = m.apps.unwrap_or_default();
        if apps.contains_key(&name) || apps.len() != 1 {
            return name;
        }
        apps.into_keys().next().unwrap_or(name)
    }

    /// The release run of t's release: the newest run on the commit its tag names whose
    /// delivery job ran or is to run, None while there is none (AGT-81).
    fn delivery_run(&self, t: &Target) -> Result<Option<DeliveryRun>> {
        let tags = self.forge().tags(&t.repo)?;
        let mut sha = String::new();
        for tag in &tags {
            if tag.name == t.tag {
                sha = tag.commit.sha.clone();
            }
        }
        if sha.is_empty() {
            return Ok(None);
        }
        let statuses = self.forge().statuses(&t.repo, &sha)?;
        let runs = self.commit_runs(&t.repo, &sha, &statuses)?;
        for run in &runs {
            if run.id == 0 {
                continue;
            }
            let jobs = self.forge().jobs(&t.repo, run.id)?;
            let Some(job) = delivery_job(t, &jobs) else {
                continue;
            };
            if job.status == "cancelled" && job.task_id == 0 {
                continue;
            }
            let over = matches!(job.status.as_str(), "success" | "failure" | "cancelled");
            let since = self.attempt_start(&t.repo, &job, over)?;
            let passed = job.status == "success";
            return Ok(Some(DeliveryRun {
                repo: t.repo.clone(),
                number: run.index,
                job,
                ended: over,
                passed,
                since,
                ..Default::default()
            }));
        }
        if let Some(s) = batch_status(&statuses) {
            return self.batch_delivery(&s);
        }
        Ok(None)
    }

    /// The run of the landing's batch that delivers a release whose own run skipped its
    /// deliver job, as its merge-queue delivery status says.
    fn batch_delivery(&self, s: &forgejo::Status) -> Result<Option<DeliveryRun>> {
        let mut held = DeliveryRun {
            repo: SUITES_REPO.into(),
            batch: landing(s),
            held: true,
            ..Default::default()
        };
        let number = batch_run(s);
        if number == 0 {
            if s.status != "pending" {
                return Ok(None);
            }
            return Ok(Some(held));
        }
        held.number = number;
        let run = self.forge().run(SUITES_REPO, number)?;
        let mut found = None;
        if run.id != 0 {
            let jobs = self.forge().jobs(SUITES_REPO, run.id)?;
            found = delivery_job(
                &Target {
                    job: JOB_DELIVER.into(),
                    ..Default::default()
                },
                &jobs,
            );
        }
        let Some(job) = found else {
            if s.status == "pending" {
                return Ok(Some(held));
            }
            return Ok(Some(DeliveryRun {
                repo: SUITES_REPO.into(),
                number,
                batch: held.batch,
                job: forgejo::Job {
                    name: JOB_DELIVER.into(),
                    status: s.status.clone(),
                    ..Default::default()
                },
                ended: true,
                passed: s.status == "success",
                ..Default::default()
            }));
        };
        let over = matches!(job.status.as_str(), "success" | "failure" | "cancelled");
        let since = self.attempt_start(SUITES_REPO, &job, over)?;
        let passed = job.status == "success";
        Ok(Some(DeliveryRun {
            repo: SUITES_REPO.into(),
            number,
            batch: held.batch,
            job,
            ended: over,
            passed,
            since,
            held: false,
        }))
    }

    /// When job's latest attempt began, as its first step's start; NOT_BEGUN for a job yet
    /// to run or with no step started. An ended job with no step known is taken as begun
    /// before anything was heard.
    fn attempt_start(&self, repo: &str, job: &forgejo::Job, over: bool) -> Result<i64> {
        if job.status == "waiting" || job.status == "blocked" {
            return Ok(NOT_BEGUN);
        }
        let full = self.forge().job(repo, job.id)?;
        let mut since = 0;
        for s in &full.steps {
            let (at, ok) = forgejo_time(&s.started);
            if ok && (since == 0 || at.unix_secs() < since) {
                since = at.unix_secs();
            }
        }
        if since == 0 && !over {
            return Ok(NOT_BEGUN);
        }
        Ok(since)
    }

    /// A delivery job's log, "" where it can't be read or hasn't begun.
    fn delivery_log(&self, repo: &str, job: i64) -> String {
        self.forge()
            .job_log(repo, job, 0)
            .map_or(String::new(), |raw| text(&raw))
    }
}

gojson::go_struct! {
    struct AppsOnly as r#"struct { Apps map[string]json.RawMessage "json:\"apps\"" }"# {
        pub apps: Option<std::collections::BTreeMap<String, gojson::RawMessage>> = "apps" as "map[string]json.RawMessage",
    }
}

/// What the session hears of PCs that didn't take t's release: each with why, and the run
/// whose delivery job said so.
fn install_failed(n: &Note, t: &Target, run: Option<&DeliveryRun>) -> String {
    let mut x = new_notice("Install failed", &n.title, &n.url).row(
        "release",
        &format!("{} {}", path_base(&t.repo), link(&t.tag, &t.release_url)),
    );
    for r in &t.pcs {
        if !r.failed.is_empty() && !r.away {
            let failed = trim(&r.failed);
            let why = failed.split_once('\n').map_or(failed.as_str(), |(a, _)| a);
            x = x.text(&r.name, why);
        }
    }
    let mut page = String::new();
    let mut again = "for a fault outside the release, such as a PC that was off".to_string();
    if let Some(run) = run {
        page = run_page(&run.repo, run.number);
        let mut name = format!(
            "{}, job {}",
            link(&format!("run {}", run.number), &page),
            run.job.name
        );
        if !run.batch.is_empty() {
            name = format!("{} {name}, {}'s batch", path_base(SUITES_REPO), run.batch);
            again += "; it asks each PC for every release of the batch again";
        }
        x = x.row("run", &name);
    }
    x = x.row(
        "waiting for",
        &format!("{} {} or later on each PC above", code(&t.tool), t.tag),
    );
    if let Some(run) = run.filter(|_| !page.is_empty()) {
        x = x
            .claude(
                "log",
                &code(&format!("pull-request logs {page} --job {}", run.job.name)),
            )
            .claude(
                "rerun",
                &format!(
                    "{}, {again}",
                    code(&format!("pull-request rerun {page} --job {}", run.job.name))
                ),
            );
    }
    x.claude(
        "fix",
        "a new PR, for a fault in the release, such as its at-app.toml",
    )
    .to_string()
}

/// The run that delivers a release to the PCs: its repo and number, its delivery job,
/// whether that job has ended and passed, and since, when the job's latest attempt began.
/// For a release a landing's batch delivers, batch is the landing, and held says the batch
/// has no run to read yet.
#[derive(Clone, Debug, Default)]
struct DeliveryRun {
    repo: String,
    number: i64,
    job: forgejo::Job,
    ended: bool,
    passed: bool,
    since: i64,
    batch: String,
    held: bool,
}

/// merge-queue's delivery status of a landing's batch (MQ-11).
pub(crate) const BATCH_CONTEXT: &str = "merge-queue / delivery";

/// A batch run's page, as the status links it.
fn batch_run_page() -> &'static regex::Regex {
    static RE: OnceLock<regex::Regex> = OnceLock::new();
    RE.get_or_init(|| {
        regex::Regex::new(&format!(
            r"/{}/actions/runs/([0-9]+)(/|$)",
            regex::escape(SUITES_REPO)
        ))
        .expect("a Go pattern")
    })
}

/// The landing a status's description names, by merge-queue's ID for it.
fn batch_named() -> &'static regex::Regex {
    re!(r"([^\t\n\f\r ]+)'s batch(?-u:\b)")
}

/// A PC's at-update's answer for each release of a request naming several (at-update's
/// task.Print).
fn answer_line() -> &'static regex::Regex {
    re!(r"^([0-9A-Za-z_.-]+/[0-9A-Za-z_.-]+) ([^\t\n\f\r ]+): (ok|failed: (.*))$")
}

/// merge-queue's delivery status among a commit's statuses, None for none.
pub(crate) fn batch_status(statuses: &[forgejo::Status]) -> Option<forgejo::Status> {
    statuses
        .iter()
        .find(|s| s.context == BATCH_CONTEXT)
        .cloned()
}

/// The number of the batch run a delivery status links, 0 while it links none.
pub(crate) fn batch_run(s: &forgejo::Status) -> i64 {
    submatch(batch_run_page(), &s.target_url).map_or(0, |m| atoi(&m[1]))
}

/// The landing whose batch a delivery status names, "a landing" where its words name none.
pub(crate) fn landing(s: &forgejo::Status) -> String {
    submatch(batch_named(), &s.description).map_or("a landing".to_string(), |m| m[1].clone())
}

/// A landing's batch as a notice names it, linked to what its status links.
pub(crate) fn batch_link(s: &forgejo::Status) -> String {
    let t = format!("{}'s batch", landing(s));
    if s.target_url.is_empty() {
        return t;
    }
    link(&t, &s.target_url)
}

/// The start of an attempt not begun: every failure heard so far is of an earlier attempt.
const NOT_BEGUN: i64 = i64::MAX;

/// What a delivery job's log says of one PC.
#[derive(Clone, Debug, Default)]
pub(crate) struct PcWord {
    version: String,
    up_to_date: bool,
    away: bool,
    failed: String,
    lines: Vec<String>,
    answered: bool,
    answer_tag: String,
    refused: String,
}

fn upgraded_line() -> &'static regex::Regex {
    re!(r"^Upgraded tool ([^\t\n\f\r ]+) from [^\t\n\f\r ]+ to ([^\t\n\f\r ]+)")
}

fn install_line() -> &'static regex::Regex {
    re!(r"^Installed tool ([^\t\n\f\r ]+) ([^\t\n\f\r ]+)")
}

fn step_line() -> &'static regex::Regex {
    re!(r#"(?-u:\b)step name="app ([^"]+)" outcome="([^"]*)""#)
}

/// A delivery job's log read for each of pcs, whose lines it prefixes with the PC's name,
/// and its wake with "<pc> wake <mac>: ", for tool, the app repo releases. A batch's job asks
/// each PC for every release in one request, so the PC's answer for repo's release is its
/// result there, not the run's exit.
pub(crate) fn delivery_words(
    log: &str,
    pcs: &[String],
    tool: &str,
    repo: &str,
) -> HashMap<String, PcWord> {
    let mut words: HashMap<String, PcWord> = HashMap::new();
    let mut errs: HashMap<String, String> = HashMap::new();
    for line in log.split('\n') {
        let mut line = line.trim_end_matches('\r');
        // Forgejo stamps each line with the time it was printed.
        if let Some((stamp, rest)) = line.split_once(' ')
            && gotime::parse(gotime::RFC3339_NANO, stamp).is_ok()
        {
            line = rest;
        }
        for pc in pcs {
            let mut wake = false;
            let mut found = line.strip_prefix(&format!("{pc}: "));
            if found.is_none()
                && let Some(rest) = line.strip_prefix(&format!("{pc} wake "))
            {
                found = Some(rest.split_once(": ").map_or("", |(_, t)| t));
                wake = rest.contains(": ");
                if !wake {
                    found = None;
                }
            }
            let Some(t) = found else {
                continue;
            };
            let t = trim(t);
            if t.is_empty() {
                continue;
            }
            let w = words.entry(pc.clone()).or_default();
            w.lines.push(t.clone());
            if t.starts_with("checked out and not reachable") {
                w.away = true;
            } else if gave_up(&t) || wake && t.starts_with("SSH exit ") {
                w.failed = t.clone();
            } else if t == "up to date" {
                w.up_to_date = true;
            } else if let Some(e) = t.strip_prefix("error: ")
                && errs.get(pc).is_none_or(|x| x.is_empty())
            {
                errs.insert(pc.clone(), e.to_string());
            }
            if let Some(m) = submatch(answer_line(), &t)
                && gostrings::strings::equal_fold(&m[1], repo)
            {
                (w.answered, w.answer_tag, w.refused) = (true, m[2].clone(), String::new());
                if m[3] != "ok" {
                    let why = trim(&m[4]);
                    w.refused = if why.is_empty() {
                        "at-update said it failed, without why".to_string()
                    } else {
                        why
                    };
                }
            }
            let v = took_release(&t, tool);
            if !v.is_empty() {
                w.version = v;
            }
        }
    }
    for (pc, w) in words.iter_mut() {
        // The PC's own error says why, where the job's word is only its exit.
        if w.failed.starts_with("SSH exit ")
            && let Some(e) = errs.get(pc).filter(|e| !e.is_empty())
        {
            w.failed = e.clone();
        }
    }
    words
}

/// A PC's word as the comparison with Go reads it.
#[cfg(test)]
pub(crate) fn word_json(w: &PcWord) -> serde_json::Value {
    serde_json::json!({"version": w.version, "up_to_date": w.up_to_date, "away": w.away, "failed": w.failed,
        "lines": w.lines, "answered": w.answered, "answer_tag": w.answer_tag, "refused": w.refused})
}

/// The release of tool a line of a PC's at-update says it took, "" for none.
fn took_release(t: &str, tool: &str) -> String {
    if let Some(m) = submatch(upgraded_line(), t)
        && m[1] == tool
    {
        return m[2].clone();
    }
    if let Some(m) = submatch(install_line(), t)
        && m[1] == tool
    {
        return m[2].clone();
    }
    if let Some(m) = submatch(step_line(), t)
        && m[1] == tool
    {
        if let Some((_, to)) = m[2].split_once(" -> ") {
            return to.to_string();
        }
        if let Some(tag) = m[2].strip_suffix(", unchanged") {
            return tag.to_string();
        }
    }
    String::new()
}

/// Whether a line the release run's delivery job printed for a PC is its own word of not
/// running the installer to the end there: the PC wasn't reachable, or its SSH session
/// exited non-zero.
fn gave_up(line: &str) -> bool {
    line.starts_with("SSH exit ")
        || line.starts_with("not reachable")
        || line.starts_with("still not reachable")
}
