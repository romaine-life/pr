//! Rerunning a run's jobs (rerun.go).

use std::collections::HashSet;
use std::io::Write;

use crate::gore::say;
use crate::logs::{LogOptions, LogTarget, chosen, list_jobs, target_runs};
use crate::{Error, Result};

/// Reruns jobs of the target's runs: the job a URL or --job names, or else each failed job
/// that no other failed job comes before, since Forgejo reruns a job with every job that
/// depends on it (AGT-53). The run numbers and job places the web page shows are looked up
/// here, so no caller builds an API path from them.
pub fn rerun(t: &LogTarget, job: &str, w: &mut dyn Write) -> Result<()> {
    let c = forgejo::Client::new()?;
    rerun_on(&c, t, job, w)
}

pub(crate) fn rerun_on(
    c: &forgejo::Client,
    t: &LogTarget,
    job: &str,
    w: &mut dyn Write,
) -> Result<()> {
    let runs = target_runs(c, t)?;
    let jobs = list_jobs(c, &t.repo, &runs)?;
    let picked = if t.job >= 0 || !job.is_empty() {
        chosen(
            &jobs,
            t,
            &LogOptions {
                job: job.to_string(),
                ..Default::default()
            },
        )?
    } else {
        let first = first_failures(&jobs);
        if first.is_empty() {
            return Err(Error::new(
                "nothing failed there; name a job with --job, or give its URL, to rerun one that didn't",
            ));
        }
        first
    };
    for j in &picked {
        c.rerun_job(&t.repo, j.id)
            .map_err(|e| Error::from(e).wrap(format!("rerunning {} ({}): ", j.name, j.status)))?;
        let mut line = format!("reran {}", j.name);
        let after = dependents(&jobs, j);
        if !after.is_empty() {
            line += &format!(", with {} after it", after.join(", "));
        }
        say!(w, "{line}: {}\n", run_link(j));
    }
    say!(w, "follow it with pull-request logs <that URL> --follow\n");
    Ok(())
}

/// The failed jobs no other failed job is needed by: rerunning them reruns the rest.
pub(crate) fn first_failures(jobs: &[forgejo::Job]) -> Vec<forgejo::Job> {
    jobs.iter()
        .filter(|j| j.status == "failure")
        .filter(|j| {
            !j.needs.iter().any(|need| {
                jobs.iter()
                    .any(|k| k.status == "failure" && is_need(need, &k.name))
            })
        })
        .cloned()
        .collect()
}

/// The jobs that need j, directly or through another, which Forgejo reruns with it.
pub(crate) fn dependents(jobs: &[forgejo::Job], j: &forgejo::Job) -> Vec<String> {
    let mut seen: HashSet<String> = HashSet::from([j.name.clone()]);
    let mut out = Vec::new();
    let mut grew = true;
    while grew {
        grew = false;
        for k in jobs {
            if seen.contains(&k.name) {
                continue;
            }
            if k.needs
                .iter()
                .any(|need| seen.iter().any(|name| is_need(need, name)))
            {
                seen.insert(k.name.clone());
                grew = true;
                out.push(k.name.clone());
            }
        }
    }
    out
}

/// Whether a job's need is the job called name. A job from a reusable workflow is needed
/// under its namespace: "__namespace.<hash>.pcs".
pub(crate) fn is_need(need: &str, name: &str) -> bool {
    need == name || need.ends_with(&format!(".{name}"))
}

/// The web page of j's run, without the attempt a rerun makes stale.
pub(crate) fn run_link(j: &forgejo::Job) -> String {
    match j.html_url.find("/jobs/") {
        Some(i) => j.html_url[..i].to_string(),
        None => j.html_url.clone(),
    }
}
