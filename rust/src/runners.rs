//! Why a home Forgejo job waits (runners.go; AGT-71). Forgejo hands a waiting job to a
//! runner that has every label its runs-on names, so a job waits while each such runner is
//! offline or busy, or forever when no runner has them all. The runners and their labels
//! are the API's; which runner a running job is on is not, so it is read from the first
//! line of the job's log, where the runner names itself by its UUID.

use std::io::Write;
use std::sync::OnceLock;

use crate::gore::{re, say, submatch};
use crate::logs::{LogOptions, LogTarget, list_jobs, named, target_runs};
use crate::{Error, Result};

/// A job a runner is running.
#[derive(Clone, Debug, Default)]
struct Busy {
    job: forgejo::RunnerJob,
    /// The runner's UUID, "" when its log didn't say.
    runner: String,
}

/// The runners and the jobs waiting and running across the token's organizations.
#[derive(Clone, Debug, Default)]
struct CiState {
    runners: Vec<forgejo::Runner>,
    waiting: Vec<forgejo::RunnerJob>,
    running: Vec<Busy>,
}

/// How a log's first line names the runner that took the job: "Runner <uuid>
/// (version:v13.2.0.0) received task 65222 of job scope, ...".
fn runner_line() -> &'static regex::bytes::Regex {
    static RE: OnceLock<regex::bytes::Regex> = OnceLock::new();
    RE.get_or_init(|| regex::bytes::Regex::new(r"Runner ([0-9a-f-]{36}) ").expect("a Go pattern"))
}

/// A job's web page, as html_url gives it: the repo is its first group.
fn job_page() -> &'static regex::Regex {
    re!(r"^https://[^/]+/([^/]+/[^/]+)/actions/runs/")
}

/// The runners each organization can use and its waiting and running jobs.
fn read_ci(c: &forgejo::Client) -> Result<CiState> {
    let mut s = CiState::default();
    for org in c.orgs()? {
        let runners = c
            .org_runners(&org)
            .map_err(|e| Error::from(e).wrap(format!("{org}'s runners: ")))?;
        for r in runners {
            if !s.runners.iter().any(|h| h.id == r.id) {
                s.runners.push(r);
            }
        }
        let jobs = c
            .runner_jobs(&org)
            .map_err(|e| Error::from(e).wrap(format!("{org}'s jobs: ")))?;
        for j in jobs {
            match j.status.as_str() {
                "waiting" => s.waiting.push(j),
                "running" => {
                    let runner = runner_of(c, &j);
                    s.running.push(Busy { job: j, runner });
                }
                _ => {}
            }
        }
    }
    Ok(s)
}

/// The UUID of the runner running j, from its log, or "" when the log can't say.
fn runner_of(c: &forgejo::Client, j: &forgejo::RunnerJob) -> String {
    let Some(m) = submatch(job_page(), &j.html_url) else {
        return String::new();
    };
    let Ok(head) = c.log_head(&m[1], j.id, 1024) else {
        return String::new();
    };
    runner_line()
        .captures(&head)
        .and_then(|r| r.get(1))
        .map_or(String::new(), |g| {
            String::from_utf8_lossy(g.as_bytes()).into_owned()
        })
}

/// Whether runner r has every label runs-on names (records.Takes).
fn can_take(r: &forgejo::Runner, runs_on: &[String]) -> bool {
    strip_protocol::takes(&r.labels, runs_on)
}

/// Prints why the target's waiting jobs wait, or, with no target, every runner and what it
/// is doing.
pub fn runners(t: Option<&LogTarget>, job: &str, w: &mut dyn Write) -> Result<()> {
    let c = forgejo::Client::new()?;
    runners_on(&c, t, job, w)
}

pub(crate) fn runners_on(
    c: &forgejo::Client,
    t: Option<&LogTarget>,
    job: &str,
    w: &mut dyn Write,
) -> Result<()> {
    let mut s = read_ci(c)?;
    let Some(t) = t else {
        write_all_runners(&s, w);
        return Ok(());
    };
    let runs = target_runs(c, t)?;
    let mut jobs = list_jobs(c, &t.repo, &runs)?;
    if t.job >= 0 || !job.is_empty() {
        jobs = named(
            &jobs,
            t,
            &LogOptions {
                job: job.to_string(),
                ..Default::default()
            },
        )?;
    }
    // The target repo's own runners are the ones that can take its jobs, a repo's or a
    // user's runner included, which the organizations' lists don't carry.
    s.runners = c
        .runners(&t.repo)
        .map_err(|e| Error::from(e).wrap(format!("{}'s runners: ", t.repo)))?;
    // A blocked job waits on the jobs it needs, not on a runner: one named is told whole, the
    // rest of a run are one line.
    let mut wrote = false;
    let mut blocked = Vec::new();
    for j in &jobs {
        if j.status == "waiting" {
            write_waiting(&s, j, w);
            wrote = true;
        } else if j.status == "blocked" && jobs.len() == 1 {
            say!(
                w,
                "== {} (blocked)\n{}\nwaits for the jobs it needs to finish, not a runner: {}\n",
                j.name,
                j.html_url,
                j.needs.join(", ")
            );
            wrote = true;
        } else if j.status == "blocked" {
            blocked.push(j.name.clone());
        }
    }
    if !blocked.is_empty() {
        say!(
            w,
            "{} more wait for the jobs they need, not a runner: {}\n",
            blocked.len(),
            blocked.join("; ")
        );
        wrote = true;
    }
    if !wrote {
        let states: Vec<String> = jobs
            .iter()
            .map(|j| format!("{} {}", j.name, j.status))
            .collect();
        say!(w, "nothing there is waiting: {}\n", states.join(", "));
    }
    Ok(())
}

/// What job j needs, which runners have it and what each is doing.
fn write_waiting(s: &CiState, j: &forgejo::Job, w: &mut dyn Write) {
    let runs_on = &j.runs_on;
    say!(w, "== {} (waiting)\n{}\n", j.name, j.html_url);
    if runs_on.is_empty() {
        say!(
            w,
            "its runs-on names no runner labels, and Forgejo gives such a job to no runner\n\n"
        );
        return;
    }
    say!(w, "needs a runner with: {}\n", runs_on.join(", "));
    let able: Vec<&forgejo::Runner> = s.runners.iter().filter(|r| can_take(r, runs_on)).collect();
    if able.is_empty() {
        say!(
            w,
            "no runner has all of those labels, so it waits until one does:\n"
        );
        for r in &s.runners {
            say!(
                w,
                "  {} ({}) has {}; lacks {}\n",
                r.name,
                r.status,
                r.labels.join(", "),
                lacking(r, runs_on).join(", ")
            );
        }
        say!(w, "\n");
        return;
    }
    let (mut online, mut idle) = (0, "");
    for r in &able {
        write_runner(s, r, w);
        if r.status != "offline" {
            online += 1;
        }
        if r.status == "idle" && idle.is_empty() {
            idle = &r.name;
        }
    }
    if online == 0 {
        say!(w, "every runner that can take it is offline\n");
    } else if !idle.is_empty() {
        say!(
            w,
            "{idle} is idle and has those labels, so no runner is what it waits on\n"
        );
    }
    let ahead = s
        .waiting
        .iter()
        .filter(|o| o.id != j.id && able.iter().any(|r| can_take(r, &o.runs_on)))
        .count();
    if ahead > 0 {
        say!(
            w,
            "{ahead} other waiting jobs need the same runners; Forgejo hands out higher-priority runs first, then the longest waiting\n"
        );
    }
    say!(w, "\n");
}

/// Lists every runner, what it runs and how many waiting jobs it could take, then the
/// waiting jobs no runner can take.
fn write_all_runners(s: &CiState, w: &mut dyn Write) {
    for r in &s.runners {
        write_runner(s, r, w);
        let n = s.waiting.iter().filter(|j| can_take(r, &j.runs_on)).count();
        if n > 0 {
            say!(w, "    could take {n} waiting jobs\n");
        }
    }
    let unknown = s.running.iter().filter(|b| b.runner.is_empty()).count();
    if unknown > 0 {
        say!(
            w,
            "{unknown} running jobs didn't say which runner has them\n"
        );
    }
    for j in &s.waiting {
        if !s.runners.iter().any(|r| can_take(r, &j.runs_on)) {
            let needs = if j.runs_on.is_empty() {
                "names no runner labels".to_string()
            } else {
                format!("needs {}", j.runs_on.join(", "))
            };
            say!(
                w,
                "no runner can take {}, which {needs}: {}\n",
                j.name,
                j.html_url
            );
        }
    }
    if !s.waiting.is_empty() {
        say!(
            w,
            "{} jobs are waiting; pull-request queue says whose, by repo and run, and how long each has waited\n",
            s.waiting.len()
        );
    }
}

/// One runner, its labels and the jobs it is running.
fn write_runner(s: &CiState, r: &forgejo::Runner, w: &mut dyn Write) {
    say!(
        w,
        "  {}: {}, labels {}\n",
        r.name,
        r.status,
        r.labels.join(", ")
    );
    for b in &s.running {
        if b.runner == r.uuid {
            say!(w, "    running {}: {}\n", b.job.name, b.job.html_url);
        }
    }
}

/// The labels of runs_on runner r doesn't have.
fn lacking(r: &forgejo::Runner, runs_on: &[String]) -> Vec<String> {
    runs_on
        .iter()
        .filter(|l| !r.labels.contains(l))
        .cloned()
        .collect()
}
