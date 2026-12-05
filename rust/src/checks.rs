//! A PR's checks as the strip records them (checks.go): each Forgejo status or GitHub check
//! run as a records.Check, the head's CI run and a merge's release run as stages, and a
//! repo's recent timings.

use std::collections::HashSet;

use strip_protocol::{
    CHECK_FAILED, CHECK_NEVER_RAN, CHECK_PASSED, CHECK_RUNNING, CHECK_SKIPPED, CHECK_WAITING,
    CHECK_WARNING, Check, Note, Timing,
};

use crate::Result;
use crate::forgejo_read::{ABANDONED, head_statuses, run_number, split_queue, status_run, tally};
use crate::gh::CheckRun;
use crate::gore::{atoi, now_unix, parse_int, re, submatch, unix};
use crate::known::lookup_run;
use crate::note::Stages;

/// How Forgejo describes a running job, hard-coded there like BLOCKED_JOB.
const STARTED_JOB: &str = "Has started running";

/// How many merged PRs a repo's timings start from.
const BACKFILL_PRS: i64 = 20;

fn event_suffix() -> &'static regex::Regex {
    re!(r" \([a-z_]+\)$")
}

fn status_took() -> &'static regex::Regex {
    re!(r" in (?:([0-9]+)h)?(?:([0-9]+)m)?([0-9]+)s$")
}

/// A status's context without the event it ran for, so a check is one thing whichever
/// event started it.
pub(crate) fn check_name(context: &str) -> String {
    event_suffix().replace_all(context, "").into_owned()
}

/// How long a job took from its status ("Successful in 1m11s"), the time Forgejo's own
/// page shows.
pub(crate) fn took_seconds(description: &str) -> i64 {
    let Some(m) = submatch(status_took(), description) else {
        return 0;
    };
    let mut total: i64 = 0;
    for (i, unit) in [3600i64, 60, 1].into_iter().enumerate() {
        let n = parse_int(&m[i + 1]);
        total = total.wrapping_add(n.wrapping_mul(unit));
    }
    total
}

pub(crate) fn forgejo_checks(statuses: &[forgejo::Status]) -> Vec<Check> {
    let mut checks = Vec::with_capacity(statuses.len());
    for s in statuses {
        let mut c = Check {
            name: check_name(&s.context),
            url: s.target_url.clone(),
            ..Default::default()
        };
        if c.url.starts_with('/') {
            c.url = format!("https://{}{}", forgejo::HOST, c.url);
        }
        match s.status.as_str() {
            "success" => (c.state, c.took) = (CHECK_PASSED.into(), took_seconds(&s.description)),
            "warning" => (c.state, c.took) = (CHECK_WARNING.into(), took_seconds(&s.description)),
            "skipped" => c.state = CHECK_SKIPPED.into(),
            ABANDONED => c.state = CHECK_NEVER_RAN.into(),
            "pending" => {
                c.state = CHECK_WAITING.into();
                if s.description == STARTED_JOB {
                    (c.state, c.started) = (CHECK_RUNNING.into(), unix(&s.created));
                }
            }
            _ => (c.state, c.took) = (CHECK_FAILED.into(), took_seconds(&s.description)),
        }
        checks.push(c);
    }
    checks
}

pub(crate) fn github_checks(runs: &[CheckRun]) -> Vec<Check> {
    let mut checks = Vec::with_capacity(runs.len());
    for r in runs {
        let mut c = Check {
            name: r.name.clone(),
            url: r.url.clone(),
            ..Default::default()
        };
        if r.status == "in_progress" {
            (c.state, c.started) = (CHECK_RUNNING.into(), unix(&r.started));
        } else if r.status != "completed" {
            c.state = CHECK_WAITING.into();
        } else if r.conclusion == "skipped" {
            c.state = CHECK_SKIPPED.into();
        } else {
            c.state = CHECK_FAILED.into();
            if r.conclusion == "success" {
                c.state = CHECK_PASSED.into();
            } else if r.conclusion == "neutral" {
                c.state = CHECK_WARNING.into();
            }
            let took = unix(&r.completed) - unix(&r.started);
            if !r.started.is_empty() && !r.completed.is_empty() && took >= 0 {
                c.took = took;
            }
        }
        checks.push(c);
    }
    checks
}

/// How long after a merge its commit may show no run before the base is taken to run
/// nothing on a push, in seconds.
pub(crate) const RELEASE_WAIT: i64 = 5 * 60;

/// When the runs the statuses name started, the first of them, and, once every one is
/// over, when the last stopped. A commit can have several workflows' runs.
pub(crate) fn run_span(
    c: &forgejo::Client,
    repo: &str,
    statuses: &[forgejo::Status],
) -> Result<(i64, i64)> {
    let (mut started, mut stopped) = (0i64, 0i64);
    let mut seen = HashSet::new();
    let mut over = true;
    for s in statuses {
        let Some(m) = submatch(status_run(), &s.target_url) else {
            continue;
        };
        let index = atoi(&m[1]);
        if !seen.insert(index) {
            continue;
        }
        let run = lookup_run(c, repo, index)?;
        let t = unix(&run.started);
        if t > 0 && (started == 0 || t < started) {
            started = t;
        }
        match run.status.as_str() {
            "success" | "failure" | "cancelled" | "skipped" => {
                stopped = stopped.max(unix(&run.stopped))
            }
            _ => over = false,
        }
    }
    if !over {
        stopped = 0;
    }
    Ok((started, stopped))
}

/// The head's run and, for a merged PR, the release run on its merge commit. A failure
/// leaves the stages unread rather than failing the PR's read.
pub(crate) fn read_stages(
    c: &forgejo::Client,
    repo: &str,
    p: &forgejo::Pr,
    statuses: &[forgejo::Status],
) -> Stages {
    let mut st = Stages::default();
    if let Ok((a, b)) = run_span(c, repo, statuses) {
        (st.ci_started, st.ci_finished) = (a, b);
    }
    if !p.merged || p.merge_commit_sha.is_empty() {
        return st;
    }
    merge_stages(c, repo, &p.merge_commit_sha, unix(&p.merged_at), st)
}

/// The release run on a merge commit, merged at a moment, read into st: a merged PR's, or
/// a commit handed over with no PR (AGT-55).
pub(crate) fn merge_stages(
    c: &forgejo::Client,
    repo: &str,
    merge: &str,
    merged: i64,
    mut st: Stages,
) -> Stages {
    st.merge = merge.to_string();
    let released = match head_statuses(c, repo, merge) {
        Ok((released, _)) => released,
        Err(_) => {
            st.release = CHECK_WAITING.into();
            return st;
        }
    };
    let (pending, failing, _) = tally(&released);
    if released.is_empty() && now_unix() - merged < RELEASE_WAIT {
        st.release = CHECK_WAITING.into();
    } else if released.is_empty() {
        return st;
    } else if pending > 0 {
        st.release = CHECK_RUNNING.into();
    } else if failing > 0 {
        st.release = CHECK_FAILED.into();
    } else {
        st.release = CHECK_PASSED.into();
    }
    // Go assigns both on success only through the named results: an error leaves them 0.
    match run_span(c, repo, &released) {
        Ok((a, b)) => (st.release_started, st.released) = (a, b),
        Err(_) => (st.release_started, st.released) = (0, 0),
    }
    st.release_run = release_run(repo, &released);
    if st.release == CHECK_RUNNING && st.release_started == 0 {
        st.release = CHECK_WAITING.into();
    }
    st
}

/// The page of the run on a merge commit that its release waits on: a failed one first,
/// then one still going, else the first named.
pub(crate) fn release_run(repo: &str, statuses: &[forgejo::Status]) -> String {
    let (mut run, mut rank) = (0i64, 3);
    for s in statuses {
        let n = run_number(s);
        if n == 0 {
            continue;
        }
        let (pending, failing, _) = tally(std::slice::from_ref(s));
        let r = if failing > 0 {
            0
        } else if pending > 0 {
            1
        } else {
            2
        };
        if r < rank {
            (run, rank) = (n, r);
        }
    }
    if run == 0 {
        return String::new();
    }
    format!("https://{}/{repo}/actions/runs/{run}", forgejo::HOST)
}

/// Measures a Forgejo repo's recently merged PRs, so "usual" reads real runs from the first
/// PR a machine sees there rather than filling up as PRs land.
pub fn recent_timings(repo: &str) -> Result<Vec<Timing>> {
    let c = forgejo::Client::new()?;
    let closed = c.closed_prs(repo, BACKFILL_PRS)?;
    let mut times = Vec::new();
    for p in &closed {
        if !p.merged || p.head.sha.is_empty() {
            continue;
        }
        let all = c.statuses(repo, &p.head.sha)?;
        let (statuses, _) = split_queue(all);
        let st = read_stages(&c, repo, p, &statuses);
        times.extend(strip_protocol::finished(&Note {
            repo: repo.to_string(),
            number: p.number,
            state: "merged".into(),
            head: p.head.sha.clone(),
            checks: forgejo_checks(&statuses),
            opened: unix(&p.created),
            merged: unix(&p.merged_at),
            updated: unix(&p.merged_at),
            ci_started: st.ci_started,
            ci_finished: st.ci_finished,
            release: st.release,
            release_started: st.release_started,
            released: st.released,
            ..Default::default()
        }));
    }
    Ok(times)
}
