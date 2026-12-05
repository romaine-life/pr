//! A run's logs (logs.go): why each failing check failed, under the PR's read, and
//! `pull-request logs`, a read or a follow of a PR's or a run's jobs. A log's lines are kept
//! as bytes, as Go's strings keep them, so a log that isn't UTF-8 prints as it came.

use std::io::Write;
use std::sync::{OnceLock, RwLock};
use std::time::{Duration, Instant};

use crate::gh::{Ref, parse_ref, short};
use crate::gore::{atoi, re, say, submatch};
use crate::skipped::SkipReader;
use crate::{Error, Result};

/// How often a follow asks for more. Forgejo tells nothing when a job's log grows, so this
/// is a poll, of two API calls per run, only while someone follows. Settable so tests
/// needn't wait.
pub(crate) static FOLLOW_EVERY: RwLock<Duration> = RwLock::new(Duration::from_secs(2));

/// A failed step this short prints whole.
const SHORT_STEP: usize = 40;
/// What says why often follows the line that says it failed.
const AFTER_MATCH: usize = 2;
const FAILURE_TAIL: usize = 15;
const FAILURE_LIMIT: usize = 60;

/// A bytes pattern compiled once.
macro_rules! bre {
    ($pat:expr) => {{
        static RE: OnceLock<regex::bytes::Regex> = OnceLock::new();
        RE.get_or_init(|| regex::bytes::Regex::new($pat).expect("a Go pattern"))
    }};
}

fn log_stamp() -> &'static regex::bytes::Regex {
    bre!(r"^[0-9]{4}-[0-9][0-9]-[0-9][0-9]T[0-9:.]+Z ")
}

fn ansi() -> &'static regex::bytes::Regex {
    bre!(r"\x1b\[[0-9;?]*[A-Za-z]")
}

fn error_line() -> &'static regex::bytes::Regex {
    bre!(
        r"(?i)(?-u:\b)(errors?|fail(ed|ure)?|fatal|panic|exception|traceback|denied|refused|timed? ?out|not found|cannot|can't|unable)(?-u:\b)"
    )
}

pub(crate) fn job_url() -> &'static regex::Regex {
    re!(r"/actions/runs/([0-9]+)/jobs/([0-9]+)")
}

pub(crate) fn run_url() -> &'static regex::Regex {
    static RE: OnceLock<regex::Regex> = OnceLock::new();
    RE.get_or_init(|| {
        regex::Regex::new(&format!(
            r"^https://{}/([^/]+/[^/]+)/actions/runs/([0-9]+)(?:/jobs/([0-9]+))?",
            regex::escape(forgejo::HOST)
        ))
        .expect("a Go pattern")
    })
}

/// Go's `strings.TrimRight(s, cutset)` of bytes, for an ASCII cutset.
fn trim_right<'a>(s: &'a [u8], cutset: &[u8]) -> &'a [u8] {
    let mut end = s.len();
    while end > 0 && cutset.contains(&s[end - 1]) {
        end -= 1;
    }
    &s[..end]
}

/// A log split into lines with Forgejo's stamp and color codes removed.
pub(crate) fn log_lines(raw: &[u8]) -> Vec<Vec<u8>> {
    let text = trim_right(raw, b"\r\n");
    if text.is_empty() {
        return Vec::new();
    }
    text.split(|&b| b == b'\n')
        .map(|l| {
            let l = log_stamp().replace_all(l, &b""[..]);
            let l = ansi().replace_all(&l, &b""[..]);
            trim_right(&l, b"\r ").to_vec()
        })
        .collect()
}

/// What says why a step failed: all of a short one; of a long one, the lines that sound
/// like errors, the lines right after them and its end, which is where a command that fails
/// quietly says so. Skipped stretches show as one line.
pub(crate) fn error_lines(lines: &[Vec<u8>]) -> Vec<Vec<u8>> {
    if lines.len() <= SHORT_STEP {
        return lines.to_vec();
    }
    let mut keep = vec![false; lines.len()];
    for (i, l) in lines.iter().enumerate() {
        if error_line().is_match(l) {
            let mut j = i;
            while j <= i + AFTER_MATCH && j < lines.len() {
                keep[j] = true;
                j += 1;
            }
        }
    }
    for k in keep.iter_mut().skip(lines.len() - FAILURE_TAIL) {
        *k = true;
    }
    let mut picked: Vec<usize> = (0..lines.len()).filter(|&i| keep[i]).collect();
    if picked.len() > FAILURE_LIMIT {
        // The end of the log is nearest the failure.
        picked = picked[picked.len() - FAILURE_LIMIT..].to_vec();
    }
    let mut out = Vec::new();
    let mut next = 0;
    for i in picked {
        if i > next {
            out.push(format!("... {} lines not shown", i - next).into_bytes());
        }
        out.push(lines[i].clone());
        next = i + 1;
    }
    out
}

/// The job a status or URL names by its place in its run. A job's URL says its place; the
/// list's order is not promised.
pub(crate) fn job_at(jobs: &[forgejo::Job], index: i64) -> Option<&forgejo::Job> {
    jobs.iter()
        .find(|j| submatch(job_url(), &j.html_url).is_some_and(|m| atoi(&m[2]) == index))
}

/// Forgejo runs a job that calls a shared workflow (`uses:` in place of steps) as that
/// workflow's own jobs, in the same run, and leaves the calling job a stand-in that runs
/// nothing, so it never has a log. It names them in its needs as
/// __namespace.<hash>.<job>; theirs name the caller's needs as __namespace..<job>.
const NAMESPACED: &str = "__namespace.";

/// The names of the jobs a calling job's shared workflow runs, none for any other job.
pub(crate) fn called_jobs(j: &forgejo::Job) -> Vec<String> {
    let mut names = Vec::new();
    for n in &j.needs {
        if let Some(rest) = n.strip_prefix(NAMESPACED)
            && let Some((hash, name)) = rest.split_once('.')
            && !hash.is_empty()
        {
            names.push(name.to_string());
        }
    }
    names
}

/// A job's needs by the names its workflow gives them.
pub(crate) fn plain_needs(needs: &[String]) -> Vec<String> {
    let mut names: Vec<String> = Vec::new();
    for n in needs {
        let mut n = n.as_str();
        if let Some(rest) = n.strip_prefix(NAMESPACED) {
            n = rest.split_once('.').map_or("", |(_, b)| b);
        }
        if !names.iter().any(|x| x == n) {
            names.push(n.to_string());
        }
    }
    names
}

/// Why j has no log, err being what Forgejo answered.
pub(crate) fn no_log_reason(j: &forgejo::Job, err: &Error) -> String {
    let called = called_jobs(j);
    if !called.is_empty() {
        return format!(
            "no log of its own: it calls a shared workflow, whose jobs {} ran its steps and hold its log",
            called.join(", ")
        );
    }
    // A skipped job's reason is its condition, which Forgejo's own answer is about.
    if !j.needs.is_empty() && j.status != "success" && j.status != "skipped" {
        return format!(
            "never ran, so it has no log: it needs {}",
            plain_needs(&j.needs).join(", ")
        );
    }
    err.to_string()
}

/// picked with each calling job followed by the jobs its shared workflow ran, which hold
/// what it did, each job once.
pub(crate) fn with_called(picked: &[forgejo::Job], all: &[forgejo::Job]) -> Vec<forgejo::Job> {
    let mut out: Vec<forgejo::Job> = Vec::new();
    let mut add = |j: &forgejo::Job| {
        if !out.iter().any(|o| o.id == j.id) {
            out.push(j.clone());
        }
    };
    for p in picked {
        add(p);
        for name in called_jobs(p) {
            for j in all {
                if j.name == name && j.id != p.id {
                    add(j);
                }
            }
        }
    }
    out
}

/// The jobs of the run numbered index.
pub(crate) fn run_jobs(c: &forgejo::Client, repo: &str, index: i64) -> Result<Vec<forgejo::Job>> {
    let run = c.run(repo, index)?;
    if run.id == 0 {
        return Err(Error::new(format!("{repo} has no run {index}")));
    }
    Ok(c.jobs(repo, run.id)?)
}

/// Prints why each failing check failed, under its name. Reading a log is part of the
/// report, so a failure to read one is said there and doesn't end it.
pub(crate) fn write_failures(
    c: &forgejo::Client,
    repo: &str,
    statuses: &[forgejo::Status],
    w: &mut dyn Write,
) {
    let mut wrote = false;
    for s in statuses {
        if matches!(
            s.status.as_str(),
            "pending" | "success" | "skipped" | "warning"
        ) {
            continue;
        }
        if !wrote {
            say!(w, "\nFAILED CHECKS:\n");
            wrote = true;
        }
        say!(w, "  {}\n", s.context);
        match failure_lines(c, repo, s) {
            Err(e) => say!(w, "    reading its log failed: {e}\n"),
            Ok(lines) => {
                for l in lines {
                    let _ = w.write_all(b"    ");
                    let _ = w.write_all(&l);
                    let _ = w.write_all(b"\n");
                }
            }
        }
    }
}

/// What write_failures prints for one status.
fn failure_lines(c: &forgejo::Client, repo: &str, s: &forgejo::Status) -> Result<Vec<Vec<u8>>> {
    let Some(m) = submatch(job_url(), &s.target_url) else {
        // Not an Actions job: all there is to read is what it reported.
        return Ok(vec![
            gostrings::strings::trim_space(&format!("{} {}", s.description, s.target_url))
                .as_bytes()
                .to_vec(),
        ]);
    };
    let (run, index) = (atoi(&m[1]), atoi(&m[2]));
    let jobs = run_jobs(c, repo, run)?;
    let Some(listed) = job_at(&jobs, index) else {
        return Err(Error::new(format!("run {run} has no job {index}")));
    };
    let job = c.job(repo, listed.id)?;
    let failed = job.steps.iter().find(|st| st.status == "failure");
    let (heading, raw) = match failed {
        Some(st) => (
            format!("step {}, {}:", st.number, st.name),
            c.step_log(repo, job.id, st.number),
        ),
        None => (
            "no step failed; the end of its log:".to_string(),
            c.job_log(repo, job.id, 0),
        ),
    };
    let raw = match raw {
        Err(e) if e.kind() == forgejo::Kind::NoLog => {
            return Ok(vec![no_log_reason(&job, &e.into()).into_bytes()]);
        }
        r => r?,
    };
    let lines = log_lines(&raw);
    if lines.is_empty() {
        return Ok(vec![
            heading.into_bytes(),
            b"(the step wrote nothing)".to_vec(),
        ]);
    }
    let mut out = vec![heading.into_bytes()];
    out.extend(error_lines(&lines));
    Ok(out)
}

/// What pull-request logs reads: a pull request's head, or a run, or one job of a run when
/// job is not negative.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct LogTarget {
    pub pr: Ref,
    pub repo: String,
    pub run: i64,
    pub job: i64,
}

/// Reads a run or job URL or a pull request from the front of args and returns it and how
/// many arguments it used. The pull request is named as parse_ref names one, except that a
/// bare owner/repo is on the home Forgejo, the only host whose runs these commands read;
/// one named on GitHub is refused.
pub fn parse_log_target(args: &[String]) -> Result<(LogTarget, usize)> {
    if let Some(first) = args.first()
        && let Some(m) = submatch(run_url(), first)
    {
        let mut t = LogTarget {
            repo: m[1].clone(),
            job: -1,
            ..Default::default()
        };
        t.run = atoi(&m[2]);
        if !m[3].is_empty() {
            t.job = atoi(&m[3]);
        }
        return Ok((t, 1));
    }
    let (mut r, used) = parse_ref(args)?;
    if !r.on_forgejo() && used == 2 && args[0].matches('/').count() == 1 {
        r.host = forgejo::HOST.to_string();
    }
    if !r.on_forgejo() {
        return Err(Error::new(
            "pull-request reads runs on the home Forgejo; on GitHub, `gh run view <run> --log-failed`",
        ));
    }
    let repo = r.repo.clone();
    Ok((
        LogTarget {
            pr: r,
            repo,
            job: -1,
            ..Default::default()
        },
        used,
    ))
}

/// What narrows the logs read. step is one job's, negative for all of it.
#[derive(Clone, Debug, Default)]
pub struct LogOptions {
    pub job: String,
    pub step: i64,
    /// One run of each job, 1 being its first; 0 is its latest. A failed attempt's log
    /// stays readable after a rerun passes.
    pub attempt: i64,
    pub follow: bool,
    pub timeout: Duration,
}

/// The run numbers t covers: a pull request's are those its head's checks name.
pub(crate) fn target_runs(c: &forgejo::Client, t: &LogTarget) -> Result<Vec<i64>> {
    if t.run != 0 {
        return Ok(vec![t.run]);
    }
    let pr = c.pr(&t.repo, t.pr.number)?;
    let statuses = c.statuses(&t.repo, &pr.head.sha)?;
    let mut runs: Vec<i64> = Vec::new();
    for s in &statuses {
        if let Some(m) = submatch(job_url(), &s.target_url) {
            let n = atoi(&m[1]);
            if !runs.contains(&n) {
                runs.push(n);
            }
        }
    }
    if runs.is_empty() {
        return Err(Error::new(format!(
            "no run has reported on {}, the head of {}",
            short(&pr.head.sha),
            t.pr
        )));
    }
    gostrings::slices::sort(&mut runs);
    Ok(runs)
}

pub(crate) fn list_jobs(
    c: &forgejo::Client,
    repo: &str,
    runs: &[i64],
) -> Result<Vec<forgejo::Job>> {
    let mut all = Vec::new();
    for &run in runs {
        all.extend(run_jobs(c, repo, run)?);
    }
    Ok(all)
}

/// jobs narrowed to what the caller named. With nothing named, a follow takes them all,
/// and a read takes what's running or failed, or all of them when nothing is. A job that
/// calls a shared workflow brings that workflow's jobs, unless one step is asked for.
pub(crate) fn chosen(
    jobs: &[forgejo::Job],
    t: &LogTarget,
    opt: &LogOptions,
) -> Result<Vec<forgejo::Job>> {
    let picked = named(jobs, t, opt)?;
    if opt.step >= 0 {
        return Ok(picked);
    }
    Ok(with_called(&picked, jobs))
}

pub(crate) fn named(
    jobs: &[forgejo::Job],
    t: &LogTarget,
    opt: &LogOptions,
) -> Result<Vec<forgejo::Job>> {
    if t.job >= 0 {
        return match job_at(jobs, t.job) {
            Some(j) => Ok(vec![j.clone()]),
            None => Err(Error::new(format!("run {} has no job {}", t.run, t.job))),
        };
    }
    if !opt.job.is_empty() {
        let names: Vec<&str> = jobs.iter().map(|j| j.name.as_str()).collect();
        let out: Vec<forgejo::Job> = jobs.iter().filter(|j| j.name == opt.job).cloned().collect();
        if out.is_empty() {
            return Err(Error::new(format!(
                "no job named {}; there are: {}",
                gostrings::strconv::quote(&opt.job),
                names.join(", ")
            )));
        }
        return Ok(out);
    }
    if opt.follow {
        return Ok(jobs.to_vec());
    }
    let out: Vec<forgejo::Job> = jobs
        .iter()
        .filter(|j| j.status == "running" || j.status == "failure")
        .cloned()
        .collect();
    if out.is_empty() {
        return Ok(jobs.to_vec());
    }
    Ok(out)
}

/// Prints the target's job logs. With follow it prints them as they grow and returns once
/// they stop, with Error::not_green if a job didn't pass.
pub fn logs(t: &LogTarget, opt: &LogOptions, w: &mut dyn Write) -> Result<()> {
    let c = forgejo::Client::new()?;
    logs_on(&c, t, opt, w)
}

pub(crate) fn logs_on(
    c: &forgejo::Client,
    t: &LogTarget,
    opt: &LogOptions,
    w: &mut dyn Write,
) -> Result<()> {
    let runs = target_runs(c, t)?;
    if opt.follow {
        return follow(c, t, &runs, opt, w);
    }
    let jobs = list_jobs(c, &t.repo, &runs)?;
    let picked = chosen(&jobs, t, opt)?;
    if opt.step >= 0 && picked.len() != 1 {
        return Err(Error::new(format!(
            "--step is one job's: name one of the {}",
            picked.len()
        )));
    }
    let mut skips = SkipReader::new(c);
    for j in &picked {
        say!(w, "== {} ({})\n", j.name, j.status);
        if j.status == "skipped" {
            // Forgejo never started it, so there is no log to ask for.
            say!(w, "{}\n", skips.reason(&t.repo, j, &jobs));
            continue;
        }
        let raw = if opt.attempt > 0 {
            c.attempt_log(&t.repo, j.id, opt.attempt, opt.step)
        } else if opt.step >= 0 {
            c.step_log(&t.repo, j.id, opt.step)
        } else {
            c.job_log(&t.repo, j.id, 0)
        };
        let raw = match raw {
            Err(e) if e.kind() == forgejo::Kind::NoLog => {
                say!(w, "{}\n", no_log_reason(j, &e.into()));
                continue;
            }
            r => r?,
        };
        for l in log_lines(&raw) {
            let _ = w.write_all(&l);
            let _ = w.write_all(b"\n");
        }
    }
    Ok(())
}

/// Whether every job in picked has stopped. A blocked job counts once something in its run
/// failed: Forgejo leaves it blocked (mark_abandoned).
pub(crate) fn settled(picked: &[forgejo::Job], all: &[forgejo::Job]) -> bool {
    let stopped = all
        .iter()
        .any(|j| j.status == "failure" || j.status == "cancelled");
    for j in picked {
        match j.status.as_str() {
            "running" | "waiting" => return false,
            "blocked" if !stopped => return false,
            _ => {}
        }
    }
    true
}

/// How far a job's log has been printed.
#[derive(Clone, Copy, Debug, Default)]
struct Cursor {
    task: i64,
    offset: i64,
}

/// What the job's log has gained past at, whole lines only: a line still being written is
/// read next time. A re-run is a new task with a new log.
fn next_lines(
    c: &forgejo::Client,
    repo: &str,
    j: &forgejo::Job,
    at: &mut Cursor,
) -> Result<Vec<Vec<u8>>> {
    if j.task_id != at.task {
        *at = Cursor {
            task: j.task_id,
            offset: 0,
        };
    }
    let raw = match c.job_log(repo, j.id, at.offset) {
        Err(e) if e.kind() == forgejo::Kind::NoLog => return Ok(Vec::new()),
        r => r?,
    };
    let end = raw.iter().rposition(|&b| b == b'\n').map_or(0, |i| i + 1);
    at.offset += end as i64;
    Ok(log_lines(&raw[..end]))
}

fn follow(
    c: &forgejo::Client,
    t: &LogTarget,
    runs: &[i64],
    opt: &LogOptions,
    w: &mut dyn Write,
) -> Result<()> {
    let deadline = Instant::now() + opt.timeout;
    let mut cursors: std::collections::HashMap<i64, Cursor> = std::collections::HashMap::new();
    loop {
        let all = list_jobs(c, &t.repo, runs)?;
        let picked = chosen(&all, t, opt)?;
        // The list comes before the reads, so a job it calls finished has shown its last line.
        for j in &picked {
            let at = cursors.entry(j.id).or_default();
            let lines = next_lines(c, &t.repo, j, at)?;
            for l in lines {
                if picked.len() > 1 {
                    say!(w, "[{}] ", j.name);
                }
                let _ = w.write_all(&l);
                let _ = w.write_all(b"\n");
            }
        }
        if settled(&picked, &all) {
            return follow_verdict(&picked);
        }
        if Instant::now() >= deadline {
            return Err(Error::new(format!(
                "timed out after {}m with a job still running",
                (opt.timeout.as_secs_f64() / 60.0) as i64
            )));
        }
        std::thread::sleep(*FOLLOW_EVERY.read().unwrap_or_else(|e| e.into_inner()));
    }
}

pub(crate) fn follow_verdict(picked: &[forgejo::Job]) -> Result<()> {
    let bad: Vec<String> = picked
        .iter()
        .filter(|j| j.status != "success" && j.status != "skipped")
        .map(|j| format!("{} {}", j.name, j.status))
        .collect();
    if !bad.is_empty() {
        return Err(Error::not_green().then(format!(": {}", bad.join(", "))));
    }
    Ok(())
}
