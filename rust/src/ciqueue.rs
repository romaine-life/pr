//! Whose jobs are waiting on the home Forgejo (ciqueue.go; AGT-86): every waiting job in the
//! token's organizations, grouped by repo and run, each run with its workflow, what started
//! it and its title, each job with how long it has waited and the runner labels it needs,
//! then the totals. Forgejo's list of an organization's jobs carries no times or titles, so
//! each run with a waiting job is read once, and its jobs once when a waiting job needs
//! others.

use std::collections::{HashMap, HashSet};
use std::io::Write;

use gotime::{Time, Zone};

use crate::gore::{atoi, say, submatch};
use crate::logs::{plain_needs, run_url};
use crate::times::{
    TimedJob, forgejo_time, job_span, needed_by, ready_at, shown_name, took, unfinished, wall_clock,
};
use crate::{Error, Result};

/// One run with jobs waiting in it.
#[derive(Clone, Debug, Default)]
struct QueuedRun {
    repo: String,
    number: i64,
    run: forgejo::Run,
    waiting: Vec<forgejo::RunnerJob>,
    /// When each waiting job could run, by its ID: its run's creation, or the end of the
    /// last job it needs; zero when that can't be told.
    ready: HashMap<i64, Time>,
}

/// Prints the jobs waiting for a runner on the home Forgejo, whose they are and how long
/// each has waited.
pub fn ci_queue(w: &mut dyn Write) -> Result<()> {
    let c = forgejo::Client::new()?;
    ci_queue_on(&c, &Zone::local(), &Time::now(), w)
}

pub(crate) fn ci_queue_on(
    c: &forgejo::Client,
    zone: &Zone,
    now: &Time,
    w: &mut dyn Write,
) -> Result<()> {
    let orgs = c.orgs()?;
    let mut runs: Vec<QueuedRun> = Vec::new();
    let mut running = 0;
    for org in &orgs {
        let jobs = c
            .runner_jobs(org)
            .map_err(|e| Error::from(e).wrap(format!("{org}'s jobs: ")))?;
        for j in jobs {
            if j.status == "running" {
                running += 1;
            }
            if j.status != "waiting" {
                continue;
            }
            let Some(m) = submatch(run_url(), &j.html_url) else {
                return Err(Error::new(format!(
                    "job {}'s page {} names no run",
                    j.id,
                    gostrings::strconv::quote(&j.html_url)
                )));
            };
            let n = atoi(&m[2]);
            let i = match runs.iter().position(|r| r.repo == m[1] && r.number == n) {
                Some(i) => i,
                None => {
                    runs.push(QueuedRun {
                        repo: m[1].clone(),
                        number: n,
                        ..Default::default()
                    });
                    runs.len() - 1
                }
            };
            runs[i].waiting.push(j);
        }
    }
    if runs.is_empty() {
        say!(w, "no job is waiting for a runner; {running} running\n");
        return Ok(());
    }
    // One run's reads wait on Forgejo, so several runs are read at once, eight at most.
    let mut errs: Vec<Option<Error>> = vec![None; runs.len()];
    for (chunk, errs) in runs.chunks_mut(8).zip(errs.chunks_mut(8)) {
        std::thread::scope(|s| {
            for (r, e) in chunk.iter_mut().zip(errs.iter_mut()) {
                s.spawn(move || *e = r.read(c).err());
            }
        });
    }
    let joined: Vec<String> = errs.iter().flatten().map(|e| e.to_string()).collect();
    if !joined.is_empty() {
        return Err(Error::new(joined.join("\n")));
    }
    write_queue(&mut runs, running, zone, now, w);
    Ok(())
}

impl QueuedRun {
    /// Fills in the run and when each of its waiting jobs became ready to run.
    fn read(&mut self, c: &forgejo::Client) -> Result<()> {
        let run = c
            .run(&self.repo, self.number)
            .map_err(|e| Error::from(e).wrap(format!("{} run {}: ", self.repo, self.number)))?;
        self.run = run.clone();
        let (created, _) = forgejo_time(&run.created);
        self.ready = HashMap::new();
        let mut needy = false;
        for j in &self.waiting {
            self.ready.insert(j.id, created.clone());
            needy = needy || !j.needs.is_empty();
        }
        if !needy || run.id == 0 {
            return Ok(());
        }
        // A job that needs others became ready when the last of them stopped, which only the
        // needed jobs' steps record.
        let listed = c.jobs(&self.repo, run.id).map_err(|e| {
            Error::from(e).wrap(format!("{} run {}'s jobs: ", self.repo, self.number))
        })?;
        let mut needed: HashSet<String> = HashSet::new();
        for j in &self.waiting {
            needed.extend(plain_needs(&j.needs));
        }
        let mut jobs: Vec<TimedJob> = Vec::with_capacity(listed.len());
        for l in &listed {
            let mut tj = TimedJob {
                job: l.clone(),
                ..Default::default()
            };
            let wanted = needed.iter().any(|n| needed_by(&l.name, n));
            if wanted && l.task_id != 0 {
                tj.job = c.job(&self.repo, l.id)?;
            }
            (tj.started, tj.stopped) = job_span(&tj.job);
            if unfinished(&tj.job.status) {
                tj.stopped = Time::default();
            }
            jobs.push(tj);
        }
        for (i, l) in listed.iter().enumerate() {
            if self.waiting.iter().any(|j| j.id == l.id) {
                self.ready.insert(l.id, ready_at(&jobs, i, &created, 0));
            }
        }
        Ok(())
    }

    /// When the longest-waiting job became ready, zero when none can be told.
    fn oldest(&self) -> Time {
        let mut at = Time::default();
        for t in self.ready.values() {
            if !t.is_zero() && (at.is_zero() || t.before(&at)) {
                at = t.clone();
            }
        }
        at
    }
}

/// Prints the totals, then each repo with the most waiting jobs first, its runs
/// longest-waiting first, and each run's waiting jobs.
fn write_queue(runs: &mut [QueuedRun], running: i64, zone: &Zone, now: &Time, w: &mut dyn Write) {
    struct RepoJobs {
        name: String,
        runs: Vec<usize>,
        jobs: i64,
    }
    let mut repos: Vec<RepoJobs> = Vec::new();
    let mut labels: HashMap<String, i64> = HashMap::new();
    let mut total = 0;
    for (k, r) in runs.iter().enumerate() {
        let i = match repos.iter().position(|p| p.name == r.repo) {
            Some(i) => i,
            None => {
                repos.push(RepoJobs {
                    name: r.repo.clone(),
                    runs: Vec::new(),
                    jobs: 0,
                });
                repos.len() - 1
            }
        };
        repos[i].runs.push(k);
        repos[i].jobs += r.waiting.len() as i64;
        total += r.waiting.len();
        for j in &r.waiting {
            *labels.entry(runs_on_text(&j.runs_on)).or_default() += 1;
        }
    }
    repos.sort_by(|a, b| {
        b.jobs
            .cmp(&a.jobs)
            .then_with(|| a.name.as_bytes().cmp(b.name.as_bytes()))
    });
    say!(
        w,
        "{total} jobs waiting for a runner, in {} runs of {} repos; {running} running\n",
        runs.len(),
        repos.len()
    );
    let mut needs: Vec<&String> = labels.keys().collect();
    needs.sort_by(|a, b| {
        labels[*b]
            .cmp(&labels[*a])
            .then_with(|| a.as_bytes().cmp(b.as_bytes()))
    });
    for l in needs {
        say!(w, "  {} need {l}\n", labels[l]);
    }
    for p in &mut repos {
        say!(w, "\n{}: {} waiting\n", p.name, p.jobs);
        p.runs.sort_by(|&a, &b| {
            let (x, y) = (runs[a].oldest(), runs[b].oldest());
            match (x.is_zero(), y.is_zero()) {
                (true, true) => runs[a].number.cmp(&runs[b].number),
                (true, false) => std::cmp::Ordering::Greater,
                (false, true) => std::cmp::Ordering::Less,
                _ => x.compare(&y),
            }
        });
        for &k in &p.runs {
            let r = &runs[k];
            say!(w, "  {}\n", run_heading(r, zone));
            let mut tw = gostrings::tabwriter::Writer::new(&mut *w, 0, 0, 2, b' ', 0);
            for j in &r.waiting {
                let mut waited = "-".to_string();
                if let Some(at) = r.ready.get(&j.id)
                    && !at.is_zero()
                {
                    waited = format!("waited {}", took(now.sub(at)));
                }
                say!(
                    &mut tw,
                    "    {}\t{waited}\tneeds {}\t\n",
                    shown_name(&j.name),
                    runs_on_text(&j.runs_on)
                );
            }
            let _ = tw.flush();
        }
    }
}

/// A run's line: its number, workflow, what started it on which ref, its title, when it was
/// created and its page.
fn run_heading(r: &QueuedRun, zone: &Zone) -> String {
    let mut s = format!("run {}", r.number);
    if !r.run.workflow.is_empty() {
        s += &format!(" {}", r.run.workflow);
    }
    let mut by = Vec::new();
    if !r.run.trigger.is_empty() {
        by.push(r.run.trigger.clone());
    }
    if !r.run.r#ref.is_empty() {
        by.push(format!("on {}", r.run.r#ref));
    }
    if !by.is_empty() {
        s += &format!(" ({})", by.join(" "));
    }
    if !r.run.title.is_empty() {
        s += &format!(": {}", gostrings::strconv::quote(&r.run.title));
    }
    let (created, ok) = forgejo_time(&r.run.created);
    if ok {
        s += &format!(", created {}", wall_clock(&created, zone));
    }
    format!(
        "{s}, https://{}/{}/actions/runs/{}",
        forgejo::HOST,
        r.repo,
        r.number
    )
}

/// The labels a job's runs-on names, or says it names none.
fn runs_on_text(runs_on: &[String]) -> String {
    if runs_on.is_empty() {
        return "no runner labels (no runner will take it)".to_string();
    }
    runs_on.join(", ")
}
