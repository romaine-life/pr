//! Forgejo's CI load (ciload.go): the jobs waiting and running in each organization, the
//! PRs in merge-queue's line, and the runners.

use std::collections::HashSet;

use strip_protocol::{CIJob, CILoad, CIRunner, QueuedPR};

use crate::Result;
use crate::forgejo_read::is_draft;

/// Reads Forgejo's CI load (AGT-43): every job waiting and running in each organization
/// the sign-in is in, and the PRs in merge-queue's line. Each PR new to the line has its
/// timeline read for its place, when the queue label was last added; one held already
/// keeps the place held knew. A draft carrying the label is left out: merge-queue refuses
/// it until it is marked ready, so it waits on its author, not the line. On a failure the
/// load held is answered beside the error, as Go returns it.
#[allow(clippy::result_large_err)]
pub fn read_ci_load(
    c: &forgejo::Client,
    held: &CILoad,
    now: &gotime::Time,
) -> std::result::Result<CILoad, (CILoad, crate::Error)> {
    let fail = |e: forgejo::Error| (held.clone(), e.into());
    let orgs = c.orgs().map_err(fail)?;
    let mut jobs = Vec::new();
    for org in &orgs {
        for j in c.runner_jobs(org).map_err(fail)? {
            jobs.push(CIJob {
                id: j.id,
                repo: job_repo(&j.html_url),
                name: j.name,
                status: j.status,
                runs_on: j.runs_on,
                url: j.html_url,
                ..Default::default()
            });
        }
    }
    let issues = c.queued_prs().map_err(fail)?;
    let known = held.known();
    let mut queue = Vec::new();
    for i in issues {
        if i.pull_request.draft {
            continue;
        }
        let mut q = QueuedPR {
            repo: i.repository.full_name,
            number: i.number,
            title: i.title,
            since: known.get(&i.html_url).copied().unwrap_or(0),
            url: i.html_url,
        };
        if q.since == 0 {
            q.since = c.queued_since(&q.repo, q.number).map_err(fail)?;
        }
        queue.push(q);
    }
    Ok(held.next(now.unix_secs(), &jobs, &queue))
}

/// The owner/name a job's page is under: /{owner}/{repo}/actions/runs/... The page's path
/// is read as Go's url.Parse reads an absolute URL's: after the host, before its query and
/// fragment, unescaped; "" where Go can't parse it.
pub(crate) fn job_repo(page: &str) -> String {
    let Some(path) = url_path(page) else {
        return String::new();
    };
    let parts: Vec<&str> = path.trim_matches('/').split('/').collect();
    if parts.len() < 2 {
        return String::new();
    }
    format!("{}/{}", parts[0], parts[1])
}

/// Go's `url.Parse(raw).Path` for the URLs Forgejo writes; None for an error.
fn url_path(raw: &str) -> Option<String> {
    if raw.bytes().any(|c| c < 0x20 || c == 0x7f) {
        return None;
    }
    let (rest, _) = raw.split_once('#').unwrap_or((raw, ""));
    let (rest, _) = rest.split_once('?').unwrap_or((rest, ""));
    let rest = match rest.find(':') {
        Some(i)
            if rest[..i]
                .chars()
                .next()
                .is_some_and(|c| c.is_ascii_alphabetic())
                && rest[..i]
                    .chars()
                    .all(|c| c.is_ascii_alphanumeric() || "+-.".contains(c)) =>
        {
            &rest[i + 1..]
        }
        _ => rest,
    };
    let path = match rest.strip_prefix("//") {
        Some(after) => after.find('/').map_or("", |i| &after[i..]),
        None => rest,
    };
    path_unescape(path)
}

/// Go's `url.PathUnescape`: %XX decoded, `+` kept; None for a bad escape.
fn path_unescape(s: &str) -> Option<String> {
    let b = s.as_bytes();
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        if b[i] == b'%' {
            let hex = |c: u8| (c as char).to_digit(16);
            let (h, l) = (
                b.get(i + 1).copied().and_then(hex)?,
                b.get(i + 2).copied().and_then(hex)?,
            );
            out.push((h * 16 + l) as u8);
            i += 3;
        } else {
            out.push(b[i]);
            i += 1;
        }
    }
    Some(String::from_utf8_lossy(&out).into_owned())
}

/// Reads one PR to say whether it is in merge-queue's line: open, not a draft, carrying the
/// queue label. Its place is known's when the line already held it, else read from its
/// timeline. A pull request event says only that the PR changed, so this is the one read a
/// label change costs (AGT-43). On a failure reading its place, the PR is answered beside
/// the error, as Go returns it.
#[allow(clippy::result_large_err)]
pub fn read_queued(
    c: &forgejo::Client,
    repo: &str,
    number: i64,
    known: i64,
) -> std::result::Result<(QueuedPR, bool), (QueuedPR, crate::Error)> {
    let p = c
        .pr(repo, number)
        .map_err(|e| (QueuedPR::default(), e.into()))?;
    let labelled = p.labels.iter().any(|l| forgejo::is_queue_label(&l.name));
    if !labelled || p.state != "open" || p.merged || is_draft(&p) {
        return Ok((
            QueuedPR {
                repo: repo.to_string(),
                number,
                url: p.html_url,
                ..Default::default()
            },
            false,
        ));
    }
    let mut q = QueuedPR {
        repo: repo.to_string(),
        number,
        title: p.title.clone(),
        url: p.html_url.clone(),
        since: known,
    };
    if q.since == 0 {
        match c.queued_since(repo, number) {
            Ok(s) => q.since = s,
            Err(e) => {
                q.since = 0;
                return Err((q, e.into()));
            }
        }
    }
    Ok((q, true))
}

/// Reads the runners each organization the sign-in is in can use, each once (AGT-75): what
/// says whether a waiting job's runner is up, since no event does.
pub fn read_runners(c: &forgejo::Client) -> Result<Vec<CIRunner>> {
    let orgs = c.orgs()?;
    let mut seen = HashSet::new();
    let mut runners = Vec::new();
    for org in &orgs {
        for r in c.org_runners(org)? {
            if !seen.insert(r.id) {
                continue;
            }
            runners.push(CIRunner {
                name: r.name,
                status: r.status,
                labels: r.labels,
                ..Default::default()
            });
        }
    }
    Ok(runners)
}
