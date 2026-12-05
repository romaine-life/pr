//! What a run delivered (delivered.go; SO-4). A suite's job that does the work reports it
//! in its job output `delivered`: "applied" for a tofu apply that ran, "published <tag>"
//! for a release, image or site it published, "drafted <tag>" for a release draft another
//! run publishes, and "none" from the job that decided a push had nothing for it to
//! deliver. Every push run of a suite that can deliver reports one of them; a run that
//! reports nothing is a workflow that only checks. strip-owner reads these with the run's
//! jobs, and never infers a delivery from what the cluster runs or from a skipped job.

use crate::Result;
use crate::deliver::{FailedRun, Look, failed_runs, holders, run_page};
use crate::gh::short;
use crate::gore::trim;

const DELIVERED_OUTPUT: &str = "delivered";

/// A run with its jobs, as Forgejo's jobs list gives them.
#[derive(Clone, Debug, Default)]
struct RunFacts {
    repo: String,
    run: forgejo::Run,
    jobs: Vec<forgejo::Job>,
}

fn job_over(status: &str) -> bool {
    matches!(status, "success" | "failure" | "cancelled" | "skipped")
}

impl RunFacts {
    /// The run and each of its jobs have finished.
    fn over(&self) -> bool {
        self.run.over() && self.jobs.iter().all(|j| job_over(&j.status))
    }

    /// A job of the run failed or was cancelled, or the run itself did.
    fn broke(&self) -> bool {
        self.run.status == "failure"
            || self.run.status == "cancelled"
            || !self.unfinished().is_empty()
    }

    /// The run's jobs that failed or were cancelled: the work a run standing in for it has to
    /// have done.
    fn unfinished(&self) -> Vec<String> {
        self.jobs
            .iter()
            .filter(|j| j.status == "failure" || j.status == "cancelled")
            .map(|j| j.name.clone())
            .collect()
    }

    /// The run has a job of that name that succeeded, not skipped.
    fn succeeded(&self, name: &str) -> bool {
        self.jobs
            .iter()
            .any(|j| j.name == name && j.status == "success")
    }

    /// The delivered values its succeeded jobs reported, in job order.
    fn reports(&self) -> Vec<String> {
        let mut out = Vec::new();
        for j in &self.jobs {
            let v = j
                .outputs
                .as_ref()
                .and_then(|o| o.get(DELIVERED_OUTPUT))
                .map_or(String::new(), |v| trim(v));
            if !v.is_empty() && j.status == "success" {
                out.push(v);
            }
        }
        out
    }

    /// What the run delivered: its first report other than "none", "" where it reported
    /// nothing or only none.
    fn delivery(&self) -> String {
        self.reports()
            .into_iter()
            .find(|v| v != "none")
            .unwrap_or_default()
    }

    /// r as the delivered post names what stood in for a failed run.
    fn describe(&self, workflow: &str) -> String {
        let v = self.delivery();
        let did = if v.is_empty() {
            "passed".to_string()
        } else {
            v
        };
        format!(
            "{workflow}'s run {} on {}, which {did}",
            run_page(&self.repo, self.run.index),
            short(&self.run.commit_sha)
        )
    }
}

/// Whether r, a run of the same workflow as merge's failed or cancelled run m, carries what
/// m didn't deliver (SO-4).
fn carries(m: &RunFacts, r: &RunFacts, same_commit: bool) -> bool {
    if !r.over() || r.broke() {
        return false;
    }
    if same_commit || !r.delivery().is_empty() {
        return true;
    }
    if !r.reports().is_empty() {
        return false;
    }
    let need = m.unfinished();
    if need.is_empty() {
        // Cancelled before any job was made: no job of r can be matched to it.
        return false;
    }
    need.iter().all(|name| r.succeeded(name))
}

impl Look {
    fn run_facts(&self, repo: &str, run: forgejo::Run) -> Result<RunFacts> {
        let jobs = self.forge().jobs(repo, run.id)?;
        Ok(RunFacts {
            repo: repo.to_string(),
            run,
            jobs,
        })
    }

    /// For each workflow with a run on the merge commit sha that failed or was cancelled,
    /// the run that carries it: (held, going, failed). held names them all, once every such
    /// workflow has one; going says a run that could carry one is still going; failed is the
    /// merge commit's failed runs, where a workflow has nothing to carry it and its run on
    /// sha failed rather than was cancelled (AGT-81).
    pub(crate) fn carried(
        &self,
        repo: &str,
        branch: &str,
        sha: &str,
        statuses: &[forgejo::Status],
    ) -> Result<(String, bool, Vec<FailedRun>)> {
        let runs = self.commit_runs(repo, sha, statuses)?; // newest first
        let failed_on_sha = failed_runs(repo, statuses);
        let dead = |number: i64| failed_on_sha.iter().any(|f| f.number == number && f.dead);
        let mut workflows: Vec<String> = Vec::new();
        for run in &runs {
            if (run.status == "failure" || run.status == "cancelled" || dead(run.index))
                && !workflows.contains(&run.workflow)
            {
                workflows.push(run.workflow.clone());
            }
        }
        if workflows.is_empty() {
            // The statuses say a run failed, and no run on sha shows it: nothing to carry.
            return Ok((String::new(), false, failed_on_sha));
        }
        let mut later: Option<Vec<String>> = None;
        let mut names: Vec<String> = Vec::new();
        let mut replaced_failed: Vec<FailedRun> = Vec::new(); // later runs that failed where the merge's was cancelled
        let mut waiting = true; // every workflow without a carrier had its run cancelled
        let mut going = false;
        for workflow in &workflows {
            let newest = runs
                .iter()
                .find(|r| &r.workflow == workflow)
                .expect("a run of the workflow")
                .clone();
            let m = self.run_facts(repo, newest.clone())?;
            if !dead(newest.index) {
                if !m.over() {
                    going = true;
                    continue;
                }
                if carries(&RunFacts::default(), &m, true) {
                    names.push(m.describe(workflow));
                    continue;
                }
            }
            if later.is_none() {
                let commits = self.forge().after(repo, branch, sha)?;
                later = Some(holders(&commits, sha));
            }
            let mut found = false;
            for c in later.as_ref().expect("read above") {
                let on = self.commit_runs(repo, c, &[])?;
                let Some(run) = on
                    .iter()
                    .find(|r| &r.workflow == workflow && r.status != "cancelled")
                else {
                    continue;
                };
                let r = self.run_facts(repo, run.clone())?;
                if !r.over() {
                    going = true;
                    break;
                }
                if carries(&m, &r, false) {
                    names.push(r.describe(workflow));
                    found = true;
                    break;
                }
                if r.broke() {
                    replaced_failed.push(FailedRun {
                        number: r.run.index,
                        url: run_page(repo, r.run.index),
                        dead: false,
                    });
                }
            }
            if !found && (newest.status != "cancelled" || dead(newest.index)) {
                waiting = false;
            }
            if !found {
                names.push(String::new());
            }
        }
        if names.iter().any(|n| n.is_empty()) || going && names.len() < workflows.len() {
            if !waiting {
                return Ok((String::new(), going, failed_on_sha));
            }
            if !replaced_failed.is_empty() && !going {
                // What replaced a cancelled run failed: that failure is the session's to hear.
                return Ok((String::new(), false, replaced_failed));
            }
            return Ok((String::new(), going, Vec::new()));
        }
        Ok((names.join(" and "), false, Vec::new()))
    }

    /// What the runs on the merge commit sha said they delivered, where no release carries
    /// the change: "applied", with the run that applied it; else "none", with a run that said
    /// it, where every report was none; else "", where they reported nothing. Each workflow's
    /// newest run on sha counts, a run it replaced not.
    pub(crate) fn main_delivered(&self, repo: &str, sha: &str) -> Result<(String, String)> {
        let runs = self.commit_runs(repo, sha, &[])?;
        let (mut delivered, mut page) = (String::new(), String::new());
        let mut seen = std::collections::HashSet::new();
        for run in runs {
            if !seen.insert(run.workflow.clone()) {
                continue;
            }
            let index = run.index;
            let f = self.run_facts(repo, run)?;
            for v in f.reports() {
                if v == "applied" {
                    return Ok(("applied".into(), run_page(repo, index)));
                } else if v == "none" && delivered.is_empty() {
                    (delivered, page) = ("none".into(), run_page(repo, index));
                } else if v != "none" {
                    // A release or image it published or drafted is the release's to name.
                    (delivered, page) = ("-".into(), String::new());
                }
            }
        }
        if delivered == "-" {
            return Ok((String::new(), String::new()));
        }
        Ok((delivered, page))
    }
}
