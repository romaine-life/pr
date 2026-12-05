//! Waiting for a PR's CI (watch.go). A clean exit means CI ran on the head and passed, or
//! the repo has no CI to run.

use std::collections::{BTreeMap, HashSet};
use std::io::Write;
use std::sync::RwLock;
use std::time::{Duration, Instant};

use crate::apply::stamp;
use crate::forgejo_read::ForgejoCI;
use crate::gh::{CheckRun, Ref, gh_json, short};
use crate::github::{check_branch, check_sha};
use crate::gore::{cut, say};
use crate::note::note;
use crate::status::{CiResult, read};
use crate::workflows::expected_workflows;
use crate::{Error, Kind, Result};

/// The wait between polls on GitHub, and on Forgejo the longest pause while no check is
/// running; settable so tests needn't wait.
pub(crate) static POLL_EVERY: RwLock<Duration> = RwLock::new(Duration::from_secs(30));

pub(crate) fn poll_every() -> Duration {
    *POLL_EVERY.read().unwrap_or_else(|e| e.into_inner())
}

/// How long a head may show no check, on a repo that runs CI, before the wait says none is
/// coming.
const NO_CI_GRACE: Duration = Duration::from_secs(3 * 60);

/// How long the wait holds for a workflow run the repo's files say a push starts
/// (expected_workflows). GitHub created nudge#34's pull_request runs four and a half minutes
/// after the push, well after its scanners had reported.
const LATE_WORKFLOW_GRACE: Duration = Duration::from_secs(10 * 60);

const UNSETTLED: [&str; 5] = ["queued", "in_progress", "waiting", "pending", "requested"];

/// One poll of the PR's head.
#[derive(Clone, Debug, Default)]
pub(crate) struct HeadChecks {
    pub sha: String,
    pub title: String,
    pub url: String,
    pub total: i64,
    pub busy: bool,
    /// For the progress line.
    pub counts: String,
    /// Workflows expected on the head with no run yet.
    pub missing: Vec<String>,
}

/// What the wait reads from a host.
pub(crate) trait CiSource {
    fn poll(&mut self) -> Result<HeadChecks>;
    /// Whether a check should ever report on this head.
    fn expects_ci(&self, sha: &str) -> Result<bool>;
    /// The likeliest reason none did.
    fn why_no_ci(&self, sha: &str) -> String;
    /// Called before a read; pause returns once something may have changed since. busy
    /// says checks are running, so only news is worth waking for.
    fn mark(&self) -> Result<u64>;
    fn pause(&self, mark: u64, busy: bool, deadline: Instant) -> Result<()>;
}

impl CiSource for ForgejoCI {
    fn poll(&mut self) -> Result<HeadChecks> {
        ForgejoCI::poll(self)
    }
    fn expects_ci(&self, sha: &str) -> Result<bool> {
        ForgejoCI::expects_ci(self, sha)
    }
    fn why_no_ci(&self, sha: &str) -> String {
        ForgejoCI::why_no_ci(self, sha).to_string()
    }
    fn mark(&self) -> Result<u64> {
        ForgejoCI::mark(self)
    }
    fn pause(&self, mark: u64, busy: bool, deadline: Instant) -> Result<()> {
        ForgejoCI::pause(self, mark, busy, deadline)
    }
}

/// A span as Go's Duration.Round(time.Second).String() writes it.
fn go_round(d: Duration) -> String {
    gotime::Duration(d.as_nanos() as i64)
        .round(gotime::Duration::SECOND)
        .to_string()
}

/// Decides, poll by poll, when the wait is over. Settled is no check running, no expected
/// workflow still to start (until LATE_WORKFLOW_GRACE), and the count held across two polls
/// (late-registering checks; on Forgejo a pending status mark_abandoned has written off is
/// not running); no checks at all counts only on a repo that doesn't expect any, or stops as
/// Error::no_ci after NO_CI_GRACE. A head that moves restarts the wait for it.
pub(crate) struct Settle {
    pub timeout: Duration,
    pub deadline: Instant,
    pub sha: String,
    pub since: Instant,
    pub last: i64,
    pub expected: Option<bool>,
}

impl Settle {
    pub(crate) fn new(timeout: Duration, now: Instant) -> Settle {
        Settle {
            timeout,
            deadline: now + timeout,
            sha: String::new(),
            since: now,
            last: 0,
            expected: None,
        }
    }

    pub(crate) fn step(
        &mut self,
        now: Instant,
        p: &HeadChecks,
        src: &dyn CiSource,
    ) -> (bool, Option<Error>) {
        if p.sha != self.sha {
            (self.sha, self.since, self.last, self.expected) = (p.sha.clone(), now, -1, None);
        }
        let waited = now.saturating_duration_since(self.since);
        if p.busy || !p.missing.is_empty() && waited < LATE_WORKFLOW_GRACE {
            self.last = -1;
        } else if p.total != self.last {
            self.last = p.total;
        } else if p.total > 0 {
            return (true, None);
        } else {
            if self.expected.is_none() {
                match src.expects_ci(&p.sha) {
                    Ok(e) => self.expected = Some(e),
                    Err(e) => return (true, Some(e)),
                }
            }
            if self.expected == Some(false) {
                return (true, None);
            }
            if waited >= NO_CI_GRACE {
                return (
                    true,
                    Some(Error::no_ci().then(format!(
                        " on {} after {}, though this repo runs CI: {}",
                        short(&p.sha),
                        go_round(waited),
                        src.why_no_ci(&p.sha)
                    ))),
                );
            }
        }
        if now >= self.deadline {
            return (
                true,
                Some(Error::new(format!(
                    "timed out after {}m: {} check(s) reported on {}, not settled",
                    (self.timeout.as_secs_f64() / 60.0) as i64,
                    p.total,
                    short(&p.sha)
                ))),
            );
        }
        (false, None)
    }
}

/// The exit: why the wait stopped, else whether the final read is green.
pub(crate) fn verdict(stopped: Option<Error>, ci: &CiResult) -> Result<()> {
    if let Some(e) = stopped {
        return Err(e);
    }
    if ci.failing > 0 || ci.pending > 0 {
        return Err(
            Error::not_green().then(format!(": {} failing, {} pending", ci.failing, ci.pending))
        );
    }
    Ok(())
}

/// Waits for the PR's head to settle (Settle), prints status (the only watcher run on a PR,
/// ending with the full read, not a count) and returns the verdict. Progress is one line per
/// poll.
pub fn watch(r: &Ref, local_dir: &str, timeout: Duration, w: &mut dyn Write) -> Result<()> {
    let mut src: Box<dyn CiSource> = if r.on_forgejo() {
        Box::new(ForgejoCI {
            c: forgejo::Client::new()?,
            r: r.clone(),
            base: String::new(),
        })
    } else {
        Box::new(GithubCi {
            r: r.clone(),
            expected_for: String::new(),
            expected: Vec::new(),
        })
    };
    let mut s = Settle::new(timeout, Instant::now());
    let stopped = loop {
        let mark = match src.mark() {
            Ok(m) => m,
            Err(e) => break Some(e),
        };
        let p = match src.poll() {
            Ok(p) => p,
            Err(e) => break Some(e),
        };
        if p.sha != s.sha {
            note(
                r,
                "CI running",
                &format!("head {}", short(&p.sha)),
                &p.title,
                &p.url,
            );
        }
        say!(
            w,
            "{} {r} head={} checks={} {}\n",
            stamp(),
            short(&p.sha),
            p.total,
            p.counts
        );
        let (done, err) = s.step(Instant::now(), &p, src.as_ref());
        if done {
            break err;
        }
        if let Err(e) = src.pause(mark, p.busy, s.deadline) {
            break Some(e);
        }
    };
    let ci = read(r, local_dir, true, w)?;
    if stopped.as_ref().is_some_and(|e| e.is(Kind::NoCi)) && ci.open {
        note(
            r,
            "CI failed",
            &format!("no CI reported on {}", short(&s.sha)),
            "",
            "",
        );
    }
    verdict(stopped, &ci)
}

/// The wait's source on GitHub. expected is expected_workflows for the head expected_for.
pub(crate) struct GithubCi {
    pub r: Ref,
    pub expected_for: String,
    pub expected: Vec<String>,
}

gojson::go_struct! {
    struct HeadBase as r#"struct { HeadRefOid string "json:\"headRefOid\""; BaseRefName string "json:\"baseRefName\"" }"# {
        pub head_ref_oid: String = "headRefOid" as "string",
        pub base_ref_name: String = "baseRefName" as "string",
    }
}

gojson::go_struct! {
    struct CheckPage as r#"struct { TotalCount int "json:\"total_count\""; CheckRuns []pr.checkRun "json:\"check_runs\"" }"# {
        pub total_count: i64 = "total_count" as "int",
        pub check_runs: Vec<CheckRun> = "check_runs" as "[]pr.checkRun",
    }
}

gojson::go_struct! {
    struct PathStatus as r#"struct { Path string "json:\"path\""; Status string "json:\"status\"" }"# {
        pub path: String = "path" as "string",
        pub status: String = "status" as "string",
    }
}

gojson::go_struct! {
    struct WorkflowRuns as r#"struct { WorkflowRuns []struct { Path string "json:\"path\""; Status string "json:\"status\"" } "json:\"workflow_runs\"" }"# {
        pub workflow_runs: Vec<PathStatus> = "workflow_runs" as r#"[]struct { Path string "json:\"path\""; Status string "json:\"status\"" }"#,
    }
}

gojson::go_struct! {
    struct PathState as r#"struct { Path string "json:\"path\""; State string "json:\"state\"" }"# {
        pub path: String = "path" as "string",
        pub state: String = "state" as "string",
    }
}

gojson::go_struct! {
    struct WorkflowList as r#"struct { Workflows []struct { Path string "json:\"path\""; State string "json:\"state\"" } "json:\"workflows\"" }"# {
        pub workflows: Vec<PathState> = "workflows" as r#"[]struct { Path string "json:\"path\""; State string "json:\"state\"" }"#,
    }
}

gojson::go_struct! {
    struct MergeableBase as r#"struct { Mergeable string "json:\"mergeable\""; BaseRefName string "json:\"baseRefName\"" }"# {
        pub mergeable: String = "mergeable" as "string",
        pub base_ref_name: String = "baseRefName" as "string",
    }
}

impl CiSource for GithubCi {
    fn mark(&self) -> Result<u64> {
        Ok(0)
    }

    /// GitHub can't reach a home PC, so a wait on it has to keep asking.
    fn pause(&self, _: u64, _: bool, _: Instant) -> Result<()> {
        std::thread::sleep(poll_every());
        Ok(())
    }

    fn poll(&mut self) -> Result<HeadChecks> {
        let pr: HeadBase = gh_json(&[
            "pr",
            "view",
            &self.r.n(),
            "--repo",
            &self.r.repo,
            "--json",
            "headRefOid,baseRefName",
        ])?;
        let sha = check_sha(&pr.head_ref_oid)?;
        check_branch(&pr.base_ref_name)?;
        if self.expected_for != sha {
            self.expected = expected_workflows(&self.r.repo, &sha, &pr.base_ref_name)?;
            self.expected_for = sha.clone();
        }
        let page: CheckPage = gh_json(&[
            "api",
            &format!(
                "repos/{}/commits/{sha}/check-runs?per_page=100",
                self.r.repo
            ),
        ])?;
        let mut counts: BTreeMap<String, i64> = BTreeMap::new();
        for run in &page.check_runs {
            *counts.entry(run.status.clone()).or_default() += 1;
        }
        let mut busy = false;
        let mut parts: Vec<String> = Vec::new();
        for (s, n) in &counts {
            parts.push(format!("{s}={n}"));
            busy = busy || UNSETTLED.contains(&s.as_str());
        }
        // A run is created before its jobs' checks, so a queued run is busy too.
        let runs: WorkflowRuns = gh_json(&[
            "api",
            &format!(
                "repos/{}/actions/runs?head_sha={sha}&per_page=100",
                self.r.repo
            ),
        ])?;
        let mut started: HashSet<String> = HashSet::new();
        for run in &runs.workflow_runs {
            let (path, _, _) = cut(&run.path, "@");
            started.insert(path.to_string());
            busy = busy || UNSETTLED.contains(&run.status.as_str());
        }
        let missing: Vec<String> = self
            .expected
            .iter()
            .filter(|w| !started.contains(*w))
            .cloned()
            .collect();
        if !missing.is_empty() {
            parts.push(format!("awaiting {}", missing.join(", ")));
        }
        Ok(HeadChecks {
            sha,
            total: page.total_count,
            busy,
            counts: parts.join(" "),
            missing,
            ..Default::default()
        })
    }

    /// Lists the repo's active workflows; GitHub's own dynamic ones (Dependabot) never run on
    /// a PR, and live outside .github/.
    fn expects_ci(&self, _: &str) -> Result<bool> {
        let list: WorkflowList = gh_json(&[
            "api",
            &format!("repos/{}/actions/workflows?per_page=100", self.r.repo),
        ])?;
        Ok(list
            .workflows
            .iter()
            .any(|w| w.path.starts_with(".github/") && w.state == "active"))
    }

    fn why_no_ci(&self, _: &str) -> String {
        if let Ok(pr) = gh_json::<MergeableBase>(&[
            "pr",
            "view",
            &self.r.n(),
            "--repo",
            &self.r.repo,
            "--json",
            "mergeable,baseRefName",
        ]) && pr.mergeable == "CONFLICTING"
        {
            return format!(
                "the PR conflicts with {}, and GitHub runs no pull_request workflow on a conflict",
                pr.base_ref_name
            );
        }
        "a path filter may be why".to_string()
    }
}
