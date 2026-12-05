//! Which run is a commit's release run (releaserun.go; AGT-81, AGT-84). A commit's statuses
//! name only the runs a push or a pull request started: a run a workflow_dispatch started
//! (the release protocol's, strip-owner's) writes none, so the run that released phone
//! v0.1.8 (53) was missing from its commit while the run it replaced (52) was there. And a
//! run Forgejo cancelled before it started, because a newer run joined its concurrency group
//! (our Forgejo's patch 0008, queue replaces waiting runs), shows a failed status for each of
//! its jobs, though it is no failure of the change: the newer run, on the same commit or a
//! later one holding it, carries it. So the runs on a commit are read from Forgejo's runs
//! list as well as its statuses, and a cancelled run is never the one that failed, published
//! or delivered.

use crate::Result;
use crate::deliver::Look;
use crate::forgejo_read::{run_number, status_run};
use crate::gore::{atoi, submatch};

impl Look {
    /// Every run on sha, newest first: Forgejo's runs on the commit, a dispatched one
    /// included, and any run the statuses name that the list lacks. Each has its number.
    pub(crate) fn commit_runs(
        &self,
        repo: &str,
        sha: &str,
        statuses: &[forgejo::Status],
    ) -> Result<Vec<forgejo::Run>> {
        let mut runs = self.forge().commit_runs(repo, sha)?;
        for r in runs.iter_mut() {
            if r.index == 0 {
                r.index = page_number(&r.html_url);
            }
        }
        for s in statuses {
            let number = run_number(s);
            if number == 0 || runs.iter().any(|r| r.index == number) {
                continue;
            }
            let mut r = self.forge().run(repo, number)?;
            if r.id == 0 {
                continue;
            }
            r.index = number;
            runs.push(r);
        }
        runs.sort_by_key(|r| std::cmp::Reverse(r.index));
        Ok(runs)
    }

    /// Run number on repo: from runs where it is listed, else as Forgejo answers for it.
    pub(crate) fn run_state(
        &self,
        repo: &str,
        number: i64,
        runs: &[forgejo::Run],
    ) -> Result<forgejo::Run> {
        if let Some(r) = runs.iter().find(|r| r.index == number) {
            return Ok(r.clone());
        }
        self.forge().run(repo, number)
    }
}

/// The run number a run's page names, 0 for none.
pub(crate) fn page_number(page: &str) -> i64 {
    match submatch(status_run(), page) {
        Some(m) => atoi(&m[1]),
        None => 0,
    }
}
