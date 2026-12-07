//! Where a run's time went (times.go; AHT-247): each job's wait for a runner, its own run
//! and its steps, from the start and stop Forgejo records on every step. A job has no
//! times of its own in Forgejo's API; its steps do, the first ("Set up job") starting when a
//! runner takes it and the last ("Complete job") stopping when it ends.

use std::collections::BTreeMap;
use std::io::Write;

use gotime::{Duration, Time, Zone};

use crate::forgejo_read::run_number;
use crate::gh::short;
use crate::gore::{say, submatch};
use crate::logs::{LogTarget, job_url, plain_needs};
use crate::{Error, Result};

/// A run to time and which commit of the pull request it ran on.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct TimedRun {
    pub number: i64,
    pub on: String,
}

/// The runs t covers: a run named by its URL, or a pull request's head runs and, once it
/// merged, the release runs on its merge commit, which pull-request logs does not reach by
/// the pull request.
pub(crate) fn times_runs(c: &forgejo::Client, t: &LogTarget) -> Result<Vec<TimedRun>> {
    if t.run != 0 {
        return Ok(vec![TimedRun {
            number: t.run,
            on: String::new(),
        }]);
    }
    let p = c.pr(&t.repo, t.pr.number)?;
    let mut out = Vec::new();
    let mut add = |sha: &str, on: &str| -> Result<()> {
        let statuses = c.statuses(&t.repo, sha)?;
        let mut numbers: Vec<i64> = Vec::new();
        for s in &statuses {
            let n = run_number(s);
            if n != 0 && !numbers.contains(&n) {
                numbers.push(n);
            }
        }
        numbers.sort();
        for n in numbers {
            out.push(TimedRun {
                number: n,
                on: format!("{on} {}", short(sha)),
            });
        }
        Ok(())
    };
    add(&p.head.sha, "the head")?;
    if p.merged && !p.merge_commit_sha.is_empty() {
        add(&p.merge_commit_sha, "the merge commit")?;
    }
    if out.is_empty() {
        return Err(Error::new(format!(
            "no run has reported on {}, the head of {}",
            short(&p.head.sha),
            t.pr
        )));
    }
    Ok(out)
}

/// Prints where the target's runs spent their time, jobs in the order they started. job,
/// when not empty, narrows each run to the jobs of that name.
pub fn times(t: &LogTarget, job: &str, w: &mut dyn Write) -> Result<()> {
    let c = forgejo::Client::new()?;
    times_on(&c, t, job, &Zone::local(), &Time::now(), w)
}

pub(crate) fn times_on(
    c: &forgejo::Client,
    t: &LogTarget,
    job: &str,
    zone: &Zone,
    now: &Time,
    w: &mut dyn Write,
) -> Result<()> {
    let runs = times_runs(c, t)?;
    for (i, r) in runs.iter().enumerate() {
        if i > 0 {
            say!(w, "\n");
        }
        time_run(c, &t.repo, r, t.job, job, zone, now, w)?;
    }
    Ok(())
}

/// One of Forgejo's times; a step not yet started or stopped has none, which Forgejo sends
/// as null, nothing or the zero time.
pub(crate) fn forgejo_time(s: &str) -> (Time, bool) {
    match gotime::parse(gotime::RFC3339, s) {
        Ok(at) => {
            let ok = at.year() > 2000;
            (at, ok)
        }
        Err(_) => (Time::default(), false),
    }
}

/// A job with its steps and when it was ready to run, started and stopped.
#[derive(Clone, Debug, Default)]
pub(crate) struct TimedJob {
    pub job: forgejo::Job,
    pub ready: Time,
    pub started: Time,
    pub stopped: Time,
}

/// When j's first step started and its last stopped.
pub(crate) fn job_span(j: &forgejo::Job) -> (Time, Time) {
    let (mut started, mut stopped) = (Time::default(), Time::default());
    for s in &j.steps {
        let (at, ok) = forgejo_time(&s.started);
        if ok && (started.is_zero() || at.before(&started)) {
            started = at;
        }
        let (at, ok) = forgejo_time(&s.stopped);
        if ok && at.after(&stopped) {
            stopped = at;
        }
    }
    (started, stopped)
}

/// Whether a job named name is what a need names: the job itself, or one of a matrix
/// job's, which Forgejo names "build (rust, …)".
pub(crate) fn needed_by(name: &str, need: &str) -> bool {
    name == need || name.starts_with(&format!("{need} ("))
}

/// When jobs[i] could run: its run's creation, or the last of its needs to stop. A skipped
/// need stopped nothing, so it counts as ready when its own needs were. A need that can't
/// be matched by name, or hasn't stopped, leaves it unknown (zero).
pub(crate) fn ready_at(jobs: &[TimedJob], i: usize, created: &Time, depth: usize) -> Time {
    if depth > jobs.len() {
        return Time::default(); // a cycle, which Forgejo would refuse to run
    }
    let mut ready = created.clone();
    for need in plain_needs(&jobs[i].job.needs) {
        let mut found = false;
        for (k, o) in jobs.iter().enumerate() {
            if !needed_by(&o.job.name, &need) {
                continue;
            }
            found = true;
            let done = if o.job.status == "skipped" {
                ready_at(jobs, k, created, depth + 1)
            } else {
                o.stopped.clone()
            };
            if done.is_zero() {
                return Time::default();
            }
            if done.after(&ready) {
                ready = done;
            }
        }
        if !found {
            return Time::default();
        }
    }
    ready
}

/// A job's name cut to fit the table: a matrix job's lists its every value.
/// Rows of cells as lines of aligned columns: each column as wide as its widest cell and two
/// spaces more, a row's last cell unpadded.
pub(crate) fn columns(rows: &[Vec<String>]) -> String {
    let mut widths: Vec<usize> = Vec::new();
    for row in rows {
        for (i, cell) in row.iter().enumerate() {
            let n = cell.chars().count();
            match widths.get_mut(i) {
                Some(w) => *w = (*w).max(n),
                None => widths.push(n),
            }
        }
    }
    let mut out = String::new();
    for row in rows {
        let mut line = String::new();
        for (i, cell) in row.iter().enumerate() {
            if i + 1 < row.len() {
                line.push_str(&format!("{cell:<width$}", width = widths[i] + 2));
            } else {
                line.push_str(cell);
            }
        }
        out.push_str(line.trim_end());
        out.push('\n');
    }
    out
}

pub(crate) fn shown_name(name: &str) -> String {
    const MOST: usize = 48;
    let r: Vec<char> = name.chars().collect();
    if r.len() > MOST {
        return format!("{}…", r[..MOST - 1].iter().collect::<String>());
    }
    name.to_string()
}

#[allow(clippy::too_many_arguments)]
fn time_run(
    c: &forgejo::Client,
    repo: &str,
    r: &TimedRun,
    index: i64,
    name: &str,
    zone: &Zone,
    now: &Time,
    w: &mut dyn Write,
) -> Result<()> {
    let run = c.run(repo, r.number)?;
    if run.id == 0 {
        return Err(Error::new(format!("{repo} has no run {}", r.number)));
    }
    let listed = c.jobs(repo, run.id)?;
    let mut jobs = Vec::new();
    for l in listed {
        let mut j = TimedJob {
            job: l.clone(),
            ..Default::default()
        };
        if l.task_id != 0 {
            j.job = c.job(repo, l.id)?;
        }
        (j.started, j.stopped) = job_span(&j.job);
        if unfinished(&j.job.status) {
            // Its finished steps' stops are not its own: it hasn't stopped.
            j.stopped = Time::default();
        }
        jobs.push(j);
    }
    let (created, _) = forgejo_time(&run.created);
    for i in 0..jobs.len() {
        jobs[i].ready = ready_at(&jobs, i, &created, 0);
    }
    jobs.sort_by(|a, b| match (a.started.is_zero(), b.started.is_zero()) {
        (true, true) => std::cmp::Ordering::Equal,
        (true, false) => std::cmp::Ordering::Greater,
        (false, true) => std::cmp::Ordering::Less,
        _ => a.started.compare(&b.started),
    });

    let mut head = format!("run {}", r.number);
    if !run.workflow.is_empty() {
        head += &format!(" {}", run.workflow);
    }
    if !r.on.is_empty() {
        head += &format!(" on {}", r.on);
    }
    head += &format!(" ({})", run.status);
    if !created.is_zero() {
        head += &format!(": created {}", wall_clock(&created, zone));
        let (end, ok) = forgejo_time(&run.stopped);
        if ok && !unfinished(&run.status) {
            head += &format!(
                ", over {}, {}",
                wall_clock(&end, zone),
                took(end.sub(&created))
            );
        } else if unfinished(&run.status) {
            head += &format!(", {}", so_far(now.sub(&created)));
        }
    }
    say!(
        w,
        "{head}, https://{}/{repo}/actions/runs/{}\n",
        forgejo::HOST,
        r.number
    );

    let mut rows = vec![
        ["  job", "status", "waited", "ran", "from", "to"]
            .map(String::from)
            .to_vec(),
    ];
    let (mut skipped, mut outputs) = (Vec::new(), Vec::new());
    for j in &jobs {
        if index >= 0 {
            match submatch(job_url(), &j.job.html_url) {
                Some(m) if m[2] == index.to_string() => {}
                _ => continue,
            }
        }
        if !name.is_empty() && j.job.name != name {
            continue;
        }
        if j.job.status == "skipped" {
            skipped.push(shown_name(&j.job.name));
            continue;
        }
        let (mut waited, mut ran, mut from, mut to) = (
            "-".to_string(),
            "-".to_string(),
            "-".to_string(),
            "-".to_string(),
        );
        if !j.started.is_zero() {
            from = wall_clock(&j.started, zone);
            if !j.ready.is_zero() {
                waited = took(j.started.sub(&j.ready));
            }
        }
        if !j.stopped.is_zero() {
            to = wall_clock(&j.stopped, zone);
            if !j.started.is_zero() {
                ran = took(j.stopped.sub(&j.started));
            }
        }
        if unfinished(&j.job.status) {
            if !j.started.is_zero() {
                ran = so_far(now.sub(&j.started));
            } else if !j.ready.is_zero() {
                waited = so_far(now.sub(&j.ready));
            }
        }
        rows.push(vec![
            format!("  {}", shown_name(&j.job.name)),
            j.job.status.clone(),
            waited,
            ran,
            from,
            to,
        ]);
        outputs.extend(job_outputs(&j.job.name, j.job.outputs.as_ref()));
        for s in &j.job.steps {
            if s.status == "skipped" {
                continue;
            }
            let mut spent = "-".to_string();
            let (start, ok1) = forgejo_time(&s.started);
            let (stop, ok2) = forgejo_time(&s.stopped);
            if ok1 && ok2 {
                spent = took(stop.sub(&start));
            } else if ok1 && unfinished(&s.status) {
                spent = so_far(now.sub(&start));
            }
            rows.push(vec![
                format!("    {}", shown_name(&format!("{} {}", s.number, s.name))),
                s.status.clone(),
                String::new(),
                spent,
            ]);
        }
    }
    say!(w, "{}", columns(&rows));
    for o in &outputs {
        say!(w, "{o}\n");
    }
    if !skipped.is_empty() {
        say!(w, "  skipped: {}\n", skipped.join(", "));
    }
    Ok(())
}

/// A job's outputs, as its task set them (FORGEJO-75), a line each by name, as "deliver
/// output delivered: published v1.2.3". They follow the table rather than sit in it, so a
/// long value widens none of its columns; a line break in a value is written as \n, so each
/// output stays on its line.
pub(crate) fn job_outputs(job: &str, outputs: Option<&BTreeMap<String, String>>) -> Vec<String> {
    let Some(outputs) = outputs else {
        return Vec::new();
    };
    outputs
        .iter()
        .map(|(k, v)| {
            format!(
                "  {} output {k}: {}",
                shown_name(job),
                v.replace('\n', "\\n")
            )
        })
        .collect()
}

/// A moment as a wall clock in zone.
pub(crate) fn wall_clock(at: &Time, zone: &Zone) -> String {
    at.in_zone(zone.clone()).format("3:04:05 PM")
}

/// Whether a run, job or step of this status is still to end: waiting for a runner or its
/// needs, or running.
pub(crate) fn unfinished(status: &str) -> bool {
    status == "running" || status == "waiting" || status == "blocked"
}

/// How long something still going has taken until now, as "2m54s so far".
pub(crate) fn so_far(d: Duration) -> String {
    format!("{} so far", took(d))
}

/// A span to the second, as "2m54s".
pub(crate) fn took(d: Duration) -> String {
    let d = if d.0 < 0 { Duration(0) } else { d };
    d.round(Duration::SECOND).to_string()
}
