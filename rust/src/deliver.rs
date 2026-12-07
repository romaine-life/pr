//! Following a merged PR to delivered (deliver.go). A merged PR is delivered when every repo
//! it has to reach has a published release carrying it and, where at-update installs that
//! repo here, has installed it: its own repo's release that holds the merge commit, then
//! each repo whose dependency bump names a module released on the way, bumped to it and
//! released (AHT-69), and then run by every Argo CD app on the home cluster built from it
//! (AGENT-234), and applied by whatever applies it where it runs, as its topics on Forgejo
//! say: homesvc on the NAS for the nas topic (AHT-177), or another service by its activity
//! source, applier-avatars.home for avatar-pack's avatars/home (AVATARS-6). A repo whose
//! merge runs all pass without releasing it, and with no release to start, doesn't
//! release: it is reached when they pass (AHT-71), as is one whose release run passes
//! without releasing it (AGT-20). Whatever an agent used to start by hand, strip-owner
//! starts: a release workflow that only runs when dispatched, and the dependency bump of
//! each downstream repo off pipeline-templates' suites. Both are safe to start twice. A
//! downstream repo on the suites gets its bump from anvil, which writes it onto its
//! main once the release it takes is tagged (MQ-8), so strip-owner starts nothing for it and
//! waits for its main.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;

use strip_protocol::{
    CHECK_FAILED, CHECK_PASSED, Delivery, JOB_DELIVER, Note, Notice, STAGE_APPLY, STAGE_CLUSTER,
    STAGE_INSTALL, StepDone, Target, Timing, code, link, new_notice, with_claude,
};

use crate::forgejo_read::{ABANDONED, mark_abandoned, run_number, tally};
use crate::gh::short;
use crate::gore::{atoi, path_base, path_dir, path_join, re, submatch, text, trim};
use crate::pcs::PCReport;
use crate::releaserun::page_number;
use crate::status::first_line;
use crate::workflows::{indent, matches_any, on_events, unquote};
use crate::{Error, Result};

/// What following a delivery reads and starts on Forgejo.
pub trait Forge: Send + Sync {
    fn releases(&self, repo: &str) -> Result<Vec<forgejo::Release>>;
    fn tags(&self, repo: &str) -> Result<Vec<forgejo::Tag>>;
    fn contains(&self, repo: &str, r#ref: &str, sha: &str) -> Result<bool>;
    fn after(&self, repo: &str, r#ref: &str, sha: &str) -> Result<Vec<forgejo::Commit>>;
    fn file(&self, repo: &str, r#ref: &str, path: &str) -> Result<Vec<u8>>;
    fn release_file(&self, repo: &str, tag: &str, name: &str) -> Result<Vec<u8>>;
    /// An owner's repos that aren't archived, each with its topics.
    fn repos(&self, owner: &str) -> Result<Vec<forgejo::Repo>>;
    /// A repo's topics; forgejo's NotFound when Forgejo has no such repo.
    fn topics(&self, repo: &str) -> Result<Vec<String>>;
    fn default_branch(&self, repo: &str) -> Result<String>;
    fn dispatch(&self, repo: &str, workflow: &str, r#ref: &str) -> Result<()>;
    fn runs(
        &self,
        repo: &str,
        workflow: &str,
        since: &gotime::Time,
    ) -> Result<Vec<forgejo::WorkflowRun>>;
    fn run(&self, repo: &str, index: i64) -> Result<forgejo::Run>;
    /// Every run on a commit, newest first, a dispatched one included.
    fn commit_runs(&self, repo: &str, sha: &str) -> Result<Vec<forgejo::Run>>;
    fn jobs(&self, repo: &str, run_id: i64) -> Result<Vec<forgejo::Job>>;
    /// One job with its latest attempt's steps.
    fn job(&self, repo: &str, id: i64) -> Result<forgejo::Job>;
    fn job_log(&self, repo: &str, id: i64, offset: i64) -> Result<Vec<u8>>;
    fn rerun(&self, repo: &str, id: i64) -> Result<()>;
    fn cancel(&self, repo: &str, id: i64) -> Result<()>;
    fn workflows(&self, repo: &str, r#ref: &str) -> Result<Vec<String>>;
    fn pr_by_head(&self, repo: &str, head: &str) -> Result<Option<forgejo::Pr>>;
    fn pr(&self, repo: &str, n: i64) -> Result<forgejo::Pr>;
    /// A PR's conversation comments, oldest first.
    fn comments(&self, repo: &str, n: i64) -> Result<Vec<forgejo::Comment>>;
    fn statuses(&self, repo: &str, sha: &str) -> Result<Vec<forgejo::Status>>;
    fn blocks_outdated(&self, repo: &str, branch: &str) -> Result<bool>;
    fn behind(&self, repo: &str, base: &str, head: &str) -> Result<i64>;
    fn update_branch(&self, repo: &str, n: i64) -> Result<()>;
}

impl Forge for forgejo::Client {
    fn releases(&self, repo: &str) -> Result<Vec<forgejo::Release>> {
        Ok(forgejo::Client::releases(self, repo)?)
    }
    fn tags(&self, repo: &str) -> Result<Vec<forgejo::Tag>> {
        Ok(forgejo::Client::tags(self, repo)?)
    }
    fn contains(&self, repo: &str, r#ref: &str, sha: &str) -> Result<bool> {
        Ok(forgejo::Client::contains(self, repo, r#ref, sha)?)
    }
    fn after(&self, repo: &str, r#ref: &str, sha: &str) -> Result<Vec<forgejo::Commit>> {
        Ok(forgejo::Client::after(self, repo, r#ref, sha)?)
    }
    fn file(&self, repo: &str, r#ref: &str, path: &str) -> Result<Vec<u8>> {
        Ok(forgejo::Client::file(self, repo, r#ref, path)?)
    }
    fn release_file(&self, repo: &str, tag: &str, name: &str) -> Result<Vec<u8>> {
        Ok(forgejo::Client::release_file(self, repo, tag, name)?)
    }
    fn repos(&self, owner: &str) -> Result<Vec<forgejo::Repo>> {
        Ok(forgejo::Client::repos(self, owner)?)
    }
    fn topics(&self, repo: &str) -> Result<Vec<String>> {
        Ok(forgejo::Client::topics(self, repo)?)
    }
    fn default_branch(&self, repo: &str) -> Result<String> {
        Ok(forgejo::Client::default_branch(self, repo)?)
    }
    fn dispatch(&self, repo: &str, workflow: &str, r#ref: &str) -> Result<()> {
        Ok(forgejo::Client::dispatch(self, repo, workflow, r#ref)?)
    }
    fn runs(
        &self,
        repo: &str,
        workflow: &str,
        since: &gotime::Time,
    ) -> Result<Vec<forgejo::WorkflowRun>> {
        let since = forgejo::gotime::Moment {
            secs: since.unix_secs(),
            nanos: since.nanosecond() as u32,
        };
        Ok(forgejo::Client::runs(self, repo, workflow, since)?)
    }
    fn run(&self, repo: &str, index: i64) -> Result<forgejo::Run> {
        Ok(forgejo::Client::run(self, repo, index)?)
    }
    fn commit_runs(&self, repo: &str, sha: &str) -> Result<Vec<forgejo::Run>> {
        Ok(forgejo::Client::commit_runs(self, repo, sha)?)
    }
    fn jobs(&self, repo: &str, run_id: i64) -> Result<Vec<forgejo::Job>> {
        Ok(forgejo::Client::jobs(self, repo, run_id)?)
    }
    fn job(&self, repo: &str, id: i64) -> Result<forgejo::Job> {
        Ok(forgejo::Client::job(self, repo, id)?)
    }
    fn job_log(&self, repo: &str, id: i64, offset: i64) -> Result<Vec<u8>> {
        Ok(forgejo::Client::job_log(self, repo, id, offset)?)
    }
    fn rerun(&self, repo: &str, id: i64) -> Result<()> {
        Ok(forgejo::Client::rerun(self, repo, id)?)
    }
    fn cancel(&self, repo: &str, id: i64) -> Result<()> {
        Ok(forgejo::Client::cancel(self, repo, id)?)
    }
    fn workflows(&self, repo: &str, r#ref: &str) -> Result<Vec<String>> {
        Ok(forgejo::Client::workflows(self, repo, r#ref)?)
    }
    fn pr_by_head(&self, repo: &str, head: &str) -> Result<Option<forgejo::Pr>> {
        Ok(forgejo::Client::pr_by_head(self, repo, head)?)
    }
    fn pr(&self, repo: &str, n: i64) -> Result<forgejo::Pr> {
        Ok(forgejo::Client::pr(self, repo, n)?)
    }
    fn comments(&self, repo: &str, n: i64) -> Result<Vec<forgejo::Comment>> {
        Ok(forgejo::Client::comments(self, repo, n)?)
    }
    fn statuses(&self, repo: &str, sha: &str) -> Result<Vec<forgejo::Status>> {
        Ok(forgejo::Client::statuses(self, repo, sha)?)
    }
    fn blocks_outdated(&self, repo: &str, branch: &str) -> Result<bool> {
        Ok(forgejo::Client::blocks_outdated(self, repo, branch)?)
    }
    fn behind(&self, repo: &str, base: &str, head: &str) -> Result<i64> {
        Ok(forgejo::Client::behind(self, repo, base, head)?)
    }
    fn update_branch(&self, repo: &str, n: i64) -> Result<()> {
        Ok(forgejo::Client::update_branch(self, repo, n)?)
    }
}

/// What following a delivery reads on GitHub, where a module a Forgejo repo takes up can
/// live (agent-tools, which at-home-tools builds).
pub trait Upstream: Send + Sync {
    fn file(&self, repo: &str, r#ref: &str, path: &str) -> Result<Vec<u8>>;
    fn contains(&self, repo: &str, r#ref: &str, sha: &str) -> Result<bool>;
    /// A PR's description.
    fn body(&self, repo: &str, number: i64) -> Result<String>;
}

gojson::go_struct! {
    /// An app at-update installs here from a repo, and its installed tag.
    pub struct Install as "pr.Install" {
        pub tool: String = "tool" as "string",
        pub repo: String = "repo" as "string",
        pub tag: String = "tag" as "string",
    }
}

/// What at-update installed here, by repo.
pub type InstalledFn = Arc<dyn Fn() -> Result<HashMap<String, Install>> + Send + Sync>;
/// A stage's usual seconds in a repo.
pub type UsualFn = Arc<dyn Fn(&str, &str) -> i64 + Send + Sync>;
/// The time now.
pub type NowFn = Arc<dyn Fn() -> gotime::Time + Send + Sync>;
/// Every Argo CD app on the home cluster, or why strip-owner can't say.
pub type ClusterFn = Arc<dyn Fn() -> Result<Vec<cluster::App>> + Send + Sync>;
/// An applier's reports, by its activity source, of applying repo since a moment.
pub type ReportsFn = Arc<dyn Fn(&str, &str, i64) -> Result<Vec<ApplyReport>> + Send + Sync>;
/// at-update's word of an app from every home PC since a moment.
pub type PCReportsFn = Arc<dyn Fn(&str, i64) -> Result<Vec<PCReport>> + Send + Sync>;

/// A rerun's answer: the delivery and what it started, or those beside why it stopped.
pub type RerunResult = std::result::Result<(Delivery, Vec<String>), (Delivery, Vec<String>, Error)>;

/// What one look at a delivery needs.
#[derive(Clone)]
pub struct Look {
    pub forge: Option<Arc<dyn Forge>>,
    /// What at-update installed here, by repo; None where it doesn't run.
    pub installed: Option<InstalledFn>,
    pub usual: UsualFn,
    pub now: NowFn,
    /// Every Argo CD app on the home cluster, or why strip-owner can't say; None where there
    /// is no cluster to wait for.
    pub cluster: Option<ClusterFn>,
    /// An applier's reports, by its activity source, of applying repo since a moment (Unix
    /// seconds), oldest first, or why strip-owner can't read them; None where there is no
    /// applier to wait for (AHT-177, AVATARS-6).
    pub reports: Option<ReportsFn>,
    /// Reads a GitHub PR's own repo, for advance_github.
    pub github: Option<Arc<dyn Upstream>>,
    /// at-update's word of an app from every home PC since a moment (Unix seconds, 0 for as
    /// far back as is kept), oldest first, which the install step waits on (pcs.rs); None
    /// where only this PC's install is waited for.
    pub pc_reports: Option<PCReportsFn>,
}

// Workflows strip-owner starts.
const RELEASE_WORKFLOW: &str = "release.yml";
const BUMP_WORKFLOW: &str = "dispatch.yml";
pub(crate) const WORKFLOW_DIR: &str = ".forgejo/workflows/";
/// A repo on pipeline-templates' suites (PIPT-12) keeps no workflows of its own: its
/// ci-<suite> topics name its suites, and Forgejo runs them from there as <suite>/<file>.
pub(crate) const SUITES_REPO: &str = "romaine-life/pipeline-templates";
/// The Go suite's take-up workflow, which strip-owner started before anvil wrote the
/// bumps: a target still recorded as following one is waited for on its main like any
/// other on the suites.
const OLD_SUITE_BUMP: &str = "go/dependencies.yml";
/// The default suite's run on a push, which holds the home PCs' home-sync run for a repo
/// with the home-sync-push topic (PIPT-85).
const DEFAULT_SUITE_PUSH: &str = "default/ci.yml";

// Topics a repo carries on Forgejo that strip-owner reads (PIPT-78).
/// Prefixes a suite the repo is on: ci-go is the go suite.
const SUITE_TOPIC: &str = "ci-";
/// homesvc on the NAS pulls the repo's main and applies it (AHT-177).
const NAS_TOPIC: &str = "nas";
/// Prefixes another service that applies the repo and reports so, by its activity source
/// with the slash a dot: applier-avatars.home is avatars/home (AVATARS-6).
const APPLIER_TOPIC: &str = "applier-";

/// What a repo's topics say: its suites, its other topics, and what applies it where it
/// runs.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct RepoTopics {
    pub suites: Vec<String>,
    pub topics: Vec<String>,
    pub nas: bool,
    pub applier: String,
}

/// Sorts a repo's topics into what they say.
pub(crate) fn read_topics(topics: &[String]) -> RepoTopics {
    let mut e = RepoTopics::default();
    for t in topics {
        if let Some(suite) = t.strip_prefix(SUITE_TOPIC) {
            e.suites.push(suite.to_string());
            continue;
        }
        e.topics.push(t.clone());
        if t == NAS_TOPIC {
            e.nas = true;
        } else if let Some(source) = t.strip_prefix(APPLIER_TOPIC)
            && let Some((service, place)) = source.split_once('.')
            && e.applier.is_empty()
        {
            e.applier = format!("{service}/{place}");
        }
    }
    e
}

impl RepoTopics {
    fn has_suite(&self, s: &str) -> bool {
        self.suites.iter().any(|x| x == s)
    }
    fn has_topic(&self, s: &str) -> bool {
        self.topics.iter().any(|x| x == s)
    }

    /// The job of the repo's release run that delivers it to the home PCs, "" where the run
    /// delivers to none: on the release suite, which a module's release doesn't run, the app
    /// topic's deliver (AHT-231).
    pub(crate) fn delivery_job(&self) -> String {
        if !self.has_suite("release") || self.has_topic("release-module") || !self.has_topic("app")
        {
            return String::new();
        }
        JOB_DELIVER.to_string()
    }

    /// Whether any of a repo's suites is one of PUSH_SUITES.
    pub(crate) fn pushes(&self) -> bool {
        self.suites
            .iter()
            .any(|s| PUSH_SUITES.contains(&s.as_str()))
    }

    /// The suite workflow that releases a repo on the suites on a push of its default
    /// branch, "" where none does.
    pub(crate) fn publisher(&self) -> String {
        for suite in ["release", "cluster-service", "web-app"] {
            if self.has_suite(suite) {
                return format!("{suite}/ci.yml");
            }
        }
        String::new()
    }
}

/// The suites that run on a push of the default branch: the ones that publish, apply or
/// release. The rest check pull requests only.
const PUSH_SUITES: [&str; 5] = ["release", "cluster-service", "web-app", "tofu", "docs"];

/// Says a check is a skipped job of one of PUSH_SUITES: a PR's own commits skip what those
/// suites publish, apply or release, which runs on the merge commit instead.
pub fn main_only(c: &strip_protocol::Check) -> bool {
    if c.state != strip_protocol::CHECK_SKIPPED {
        return false;
    }
    PUSH_SUITES
        .iter()
        .any(|suite| c.name.starts_with(&format!("Suite {suite} / ")))
}

/// How long past its usual time a step may take before the strip shows it late. A run that
/// never ends sends nothing, so only time can tell (AGENT-226).
pub fn late_after(usual: i64) -> i64 {
    if usual <= 0 {
        return 30 * 60;
    }
    (3 * usual).max(10 * 60)
}

fn work_package() -> &'static regex::Regex {
    re!(r"https://openproject\.home\.romaine\.life/wp/[A-Z][A-Z0-9]*-[0-9]+")
}

fn version_tag() -> &'static regex::Regex {
    re!(r"^v[0-9]+\.[0-9]+\.[0-9]+")
}

fn commit_tag() -> &'static regex::Regex {
    re!(r"^[0-9a-f]{7,40}$")
}

fn pseudo_commit() -> &'static regex::Regex {
    re!(r"-([0-9a-f]{12})$")
}

fn next_trigger() -> &'static regex::Regex {
    re!(r"(?m)^  [a-z_]+:")
}

pub(crate) fn module_line() -> &'static regex::Regex {
    re!(r"(?m)^module[\t\n\f\r ]+([^\t\n\f\r ]+)")
}

pub(crate) fn go_mod_path() -> &'static regex::Regex {
    re!(r#"(?m)^[\t\n\f\r ]*go-mod-path:[\t\n\f\r ]*['"]?([^'"\t\n\f\r #]+)"#)
}

fn facts_of(t: &Target) -> Vec<[String; 2]> {
    t.facts()
}

/// A problem with a target's facts for Claude under it.
fn with_facts(problem: &str, t: &Target) -> String {
    let facts = facts_of(t);
    let rows: Vec<[&str; 2]> = facts
        .iter()
        .map(|[a, b]| [a.as_str(), b.as_str()])
        .collect();
    with_claude(problem, &rows)
}

fn not_found(e: &Error) -> bool {
    e.is_forgejo(forgejo::Kind::NotFound)
}

/// A run's page on the home Forgejo.
pub(crate) fn run_page(repo: &str, number: i64) -> String {
    format!("https://{}/{repo}/actions/runs/{number}", forgejo::HOST)
}

/// The workflow a run's status belongs to: Forgejo names each job's status "<workflow> /
/// <job> (<event>)".
pub(crate) fn workflow_of(s: &forgejo::Status) -> String {
    s.context
        .split_once(" / ")
        .map_or(s.context.clone(), |(w, _)| w.to_string())
}

/// A run on a commit with a failed job, and whether a killed runner left it with jobs
/// blocked for good (mark_abandoned).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct FailedRun {
    pub number: i64,
    pub url: String,
    pub dead: bool,
}

/// The runs the statuses name with a failed job, by number.
pub(crate) fn failed_runs(repo: &str, statuses: &[forgejo::Status]) -> Vec<FailedRun> {
    let mut runs: Vec<FailedRun> = Vec::new();
    for s in statuses {
        let number = run_number(s);
        let (_, failing, _) = tally(std::slice::from_ref(s));
        if number == 0 || failing == 0 {
            continue;
        }
        let i = match runs.iter().position(|r| r.number == number) {
            Some(i) => i,
            None => {
                runs.push(FailedRun {
                    number,
                    url: run_page(repo, number),
                    dead: false,
                });
                runs.len() - 1
            }
        };
        runs[i].dead = runs[i].dead || s.status == ABANDONED;
    }
    gostrings::slices::sort_func(&mut runs, |a, b| a.number.wrapping_sub(b.number).cmp(&0));
    runs
}

/// Names failed runs by number, each linked to its page.
pub(crate) fn run_links(runs: &[FailedRun]) -> String {
    runs.iter()
        .map(|r| link(&format!("run {}", r.number), &r.url))
        .collect::<Vec<_>>()
        .join(", ")
}

/// Lists, oldest first, the commits that hold sha among those a branch gained after it,
/// which come newest first.
pub(crate) fn holders(commits: &[forgejo::Commit], sha: &str) -> Vec<String> {
    let mut parents: HashMap<&str, Vec<&str>> = HashMap::new();
    for c in commits {
        for p in &c.parents {
            parents.entry(&c.sha).or_default().push(&p.sha);
        }
    }
    let mut holds: HashMap<String, bool> = HashMap::from([(sha.to_string(), true)]);
    fn hold(
        c: &str,
        parents: &HashMap<&str, Vec<&str>>,
        holds: &mut HashMap<String, bool>,
    ) -> bool {
        if let Some(&h) = holds.get(c) {
            return h;
        }
        holds.insert(c.to_string(), false);
        for p in parents.get(c).cloned().unwrap_or_default() {
            if hold(p, parents, holds) {
                holds.insert(c.to_string(), true);
                break;
            }
        }
        holds[c]
    }
    let mut out = Vec::new();
    for c in commits.iter().rev() {
        if hold(&c.sha, &parents, &mut holds) {
            out.push(c.sha.clone());
        }
    }
    out
}

/// A notice of a run strip-owner started for t that ended some way it can't carry on from;
/// how says what happened.
fn own_run(n: &Note, t: &Target, how: &str) -> Notice {
    new_notice(&format!("Run {how}"), &n.title, &n.url).row(
        "run",
        &format!(
            "{} {}, started by strip-owner",
            path_base(&t.repo),
            code(&t.run)
        ),
    )
}

/// A notice that strip-owner couldn't start repo's workflow.
fn couldnt_start(n: &Note, repo: &str, workflow: &str, err: &Error) -> String {
    new_notice("Couldn't start run", &n.title, &n.url)
        .row("run", &format!("{} {}", path_base(repo), code(workflow)))
        .text("Forgejo", &err.to_string())
        .to_string()
}

/// The command a session runs to have strip-owner rerun n's release, for a fault outside
/// the change (AHT-139).
fn rerun_command(n: &Note) -> String {
    code(&format!(
        "strip-owner rerun {} --reason \"<what failed>\"",
        n.url
    ))
}

/// Whether a workflow's push trigger has a paths filter.
pub(crate) fn push_path_filtered(workflow: &str) -> bool {
    let Some(events) = on_events(workflow) else {
        return false;
    };
    let filters = events.get("push").cloned().unwrap_or_default();
    filters.contains_key("paths") || filters.contains_key("paths-ignore")
}

/// The name Forgejo gives a workflow's statuses: its top-level name:, or else its file's
/// name.
pub(crate) fn workflow_title(workflow: &str, file: &str) -> String {
    for line in workflow.split('\n') {
        if let Some((key, rest)) = line.split_once(':')
            && indent(line) == 0
            && unquote(key) == "name"
        {
            let rest = rest.find(" #").map_or(rest, |i| &rest[..i]);
            let title = unquote(rest);
            if !title.is_empty() {
                return title;
            }
        }
    }
    file.to_string()
}

/// Whether a push to branch runs the workflow: one whose push trigger is for another
/// branch, or only for tags, doesn't (tuimail's full build runs on a push to release alone,
/// AGENT-244). A trigger on_events can't read counts as running.
pub(crate) fn push_runs_on(workflow: &str, branch: &str) -> bool {
    let Some(events) = on_events(&workflow.replace('\r', "")) else {
        return triggers(workflow).contains("push");
    };
    let Some(filters) = events.get("push") else {
        return false;
    };
    if filters.contains_key("?") {
        return true;
    }
    if let Some(branches) = filters.get("branches") {
        let (hit, known) = matches_any(branches, branch);
        return !known || hit;
    }
    if let Some(branches) = filters.get("branches-ignore") {
        let (hit, known) = matches_any(branches, branch);
        return !known || !hit;
    }
    !filters.contains_key("tags") && !filters.contains_key("tags-ignore")
}

/// A workflow's `on:` block.
pub(crate) fn triggers(workflow: &str) -> String {
    let text = workflow.replace('\r', "");
    let mut out: Vec<&str> = Vec::new();
    let mut inside = false;
    for line in text.split('\n') {
        if line.starts_with("on:") {
            inside = true;
            out.push(line);
        } else if inside && !line.is_empty() && !line.starts_with(' ') && !line.starts_with('#') {
            return out.join("\n");
        } else if inside {
            out.push(line);
        }
    }
    out.join("\n")
}

/// Whether a workflow names module itself, not a longer path beginning with it.
pub(crate) fn names(workflow: &str, module: &str) -> bool {
    regex::Regex::new(&format!(
        r#"(^|[\t\n\f\r '"]){}($|[\t\n\f\r '",@])"#,
        regex::escape(module)
    ))
    .is_ok_and(|r| r.is_match(workflow))
}

/// The version a go.mod requires module at, "" for none.
pub(crate) fn required(gomod: &str, module: &str) -> String {
    let Ok(r) = regex::Regex::new(&format!(
        r"(?m)^[\t\n\f\r ]*(?:require[\t\n\f\r ]+)?{}[\t\n\f\r ]+(v[^\t\n\f\r ]+)",
        regex::escape(module)
    )) else {
        return String::new();
    };
    submatch(&r, gomod).map_or(String::new(), |m| m[1].clone())
}

/// Compares release tags, vMAJOR.MINOR.PATCH and any further parts.
pub(crate) fn at_least(have: &str, want: &str) -> bool {
    let (a, b) = (parts(have), parts(want));
    for i in 0..a.len().max(b.len()) {
        let (x, y) = (part(&a, i), part(&b, i));
        if x != y {
            return x > y;
        }
    }
    true
}

/// A version tag's numbers, as many as it has: v0.25.1.3 is four (AGT-29).
fn parts(tag: &str) -> Vec<i64> {
    let tag = tag.strip_prefix('v').unwrap_or(tag);
    let tag = tag.split_once('-').map_or(tag, |(a, _)| a);
    tag.split('.').map(atoi).collect()
}

/// The i'th number of a version, 0 past its end: v1.2 is v1.2.0.
fn part(v: &[i64], i: usize) -> i64 {
    v.get(i).copied().unwrap_or(0)
}

/// Compares module versions as Go does, where a pre-release or a pseudo-version comes before
/// the release it leads to; a tag Go can't read as a version (v0.25.1.3, AGT-29) by its
/// numbers.
pub(crate) fn go_at_least(have: &str, want: &str) -> bool {
    if crate::gosemver::is_valid(have) && crate::gosemver::is_valid(want) {
        return crate::gosemver::compare(have, want) != std::cmp::Ordering::Less;
    }
    at_least(have, want)
}

/// A version as a notice names it: a commit by its short form.
pub(crate) fn shown_version(version: &str) -> String {
    if commit_tag().is_match(version) {
        short(version)
    } else {
        version.to_string()
    }
}

fn targeted(have: &[Target], repo: &str) -> bool {
    have.iter().any(|t| t.repo == repo)
}

/// An image an app built from t's repo may run, and the release it should run it at or
/// later, "" when that isn't known.
#[derive(Clone, Debug, Default)]
struct Image {
    name: String,
    release: String,
}

/// Where the web-app suite publishes a web-image repo's image.
const WEB_REGISTRY: &str = "romainecr.azurecr.io";

/// An applier's word on applying a repo where it runs, from the activity topic
/// (at.activity/v1, the applier's source: homesvc/nas, avatars/home): applied or failed,
/// why it failed, the commit it applied (in full), and when.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ApplyReport {
    pub action: String,
    pub reason: String,
    pub to: String,
    pub at: i64,
}

/// The actions an ApplyReport names.
pub const REPORT_APPLIED: &str = "applied";
pub const REPORT_FAILED: &str = "failed";

/// homesvc on the NAS, which applies each push to the default branch of a repo carrying the
/// nas topic (AHT-177).
const NAS_APPLIER: &str = "homesvc/nas";

/// homesvc's own repo: homesvc updates itself on the NAS from its release, and reports that
/// as an apply whose commit is the release's (AHT-177, AHT-254). It is ordos/homesvc until the
/// move to the ix organization, ix/homesvc after; both are taken while it moves.
const HOMESVC_REPOS: [&str; 2] = ["ordos/homesvc", "ix/homesvc"];

/// What anvil says on the PR it landed when the change bumps no Go user of its
/// library (MQ-14).
/// (after anvil's name, or merge-queue's while anvil switches from merge-queue's names (MQ-41; forgejo-api's rollout readers): forgejo::queue_said).
const NO_BUMP_SAID: &str = "writes no dependency bump for this change.";

/// How old a take-up PR is before an unmergeable one is a conflict: Forgejo calls a PR
/// unmergeable while it checks a newly pushed head.
const CONFLICT_SETTLE: i64 = 60;

impl Look {
    pub(crate) fn forge(&self) -> &dyn Forge {
        self.forge.as_deref().expect("a Look with a Forge")
    }

    fn now_unix(&self) -> i64 {
        (self.now)().unix_secs()
    }

    /// What repo's topics say, and whether it is on the suites: has a ci- topic. A repo
    /// Forgejo doesn't have is on none.
    pub(crate) fn suites(&self, repo: &str) -> Result<(RepoTopics, bool)> {
        match self.forge().topics(repo) {
            Err(e) if not_found(&e) => Ok((RepoTopics::default(), false)),
            Err(e) => Err(e),
            Ok(topics) => {
                let e = read_topics(&topics);
                let listed = !e.suites.is_empty();
                Ok((e, listed))
            }
        }
    }

    /// Takes one look at a merged PR's delivery and moves it on: it records what has
    /// arrived, starts what nobody else will, and says what, if anything, the session has to
    /// hear. Times are the steps that finished, for "usual". On an error the delivery as far
    /// as it got is answered beside it, as Go returns it.
    pub fn advance(
        &self,
        n: &Note,
        d: Delivery,
    ) -> std::result::Result<(Delivery, String, Vec<Timing>), (Delivery, Error)> {
        let mut d = d;
        let now = self.now_unix();
        if d.targets.is_empty() {
            d.targets = vec![Target {
                repo: n.repo.clone(),
                since: n.merged.max(1),
                ..Default::default()
            }];
        }
        let mut installed: HashMap<String, Install> = HashMap::new();
        if let Some(f) = &self.installed {
            match f() {
                Ok(i) => installed = i,
                Err(e) => return Err((d, e)),
            }
        }
        let mut problems: Vec<String> = Vec::new();
        let mut times: Vec<Timing> = Vec::new();
        // Records a target's step as finished now: in its steps, which the delivered post
        // lists, and, where it took time of ours, in the times "usual" is read from.
        let mut finish = |t: &mut Target, stage: &str, timed: bool| {
            let mut took = 0;
            if timed && now > t.since {
                took = now - t.since;
                times.push(Timing {
                    repo: t.repo.clone(),
                    name: stage.to_string(),
                    source: format!("{} {}", n.key(), t.tag),
                    seconds: took,
                    at: now,
                });
            }
            t.steps.push(StepDone {
                stage: stage.to_string(),
                at: now,
                took,
            });
            t.since = now;
        };
        let mut i = 0;
        while i < d.targets.len() {
            let mut t = d.targets[i].clone();
            if t.done {
                i += 1;
                continue;
            }
            match self.no_take_up(n, &d.targets, &t) {
                Err(e) => return Err((d, e)),
                Ok(true) => {
                    d.targets.remove(i);
                    continue;
                }
                Ok(false) => {}
            }
            if !t.released {
                let (e, listed) = match self.suites(&t.repo) {
                    Ok(x) => x,
                    Err(err) => return Err((d, err)),
                };
                t.job = String::new();
                if listed {
                    t.job = e.delivery_job();
                }
                t.delivers = !t.job.is_empty();
                // A downstream repo on the suites takes the module up by anvil's bump on
                // its main (MQ-8), which its step's words say; set on each look, so a target
                // kept before the field says it too.
                t.queue_bumps = listed && !t.needs.is_empty();
                let problem = match self.release(n, &mut t, now) {
                    Ok(p) => p,
                    Err(err) => return Err((d, err)),
                };
                if !problem.is_empty() {
                    problems.push(with_facts(&problem, &t));
                }
                if t.released {
                    // A downstream repo off the suites that already carried it took no time of
                    // ours. One on the suites waits for anvil's bump, which comes after
                    // the release that listed it, so its wait to a release is the step's;
                    // settled on the look that listed it, it took none. A run that released
                    // nothing, or a take-up nothing released, gives no release time.
                    let (_, stage) = d.targets[i].step();
                    let timed =
                        (t.needs.is_empty() || t.started > 0 || listed && !t.tag.is_empty())
                            && t.unreleased.is_empty();
                    finish(&mut t, &stage, timed);
                }
            }
            if t.released && !t.followed {
                let more = match self.downstream(&t, &d.targets, now) {
                    Ok(m) => m,
                    Err(err) => return Err((d, err)),
                };
                d.targets.extend(more);
                t.followed = true;
            }
            if t.released && t.followed && !t.deployed {
                let problem = match self.deployed(n, &mut t) {
                    Ok(p) => p,
                    Err(err) => return Err((d, err)),
                };
                if !problem.is_empty() {
                    problems.push(with_facts(&problem, &t));
                }
                if t.deployed && !t.apps.is_empty() {
                    finish(&mut t, STAGE_CLUSTER, true);
                }
            }
            if t.released && t.followed && t.deployed && !t.applied {
                let problem = match self.on_applier(n, &mut t) {
                    Ok(p) => p,
                    Err(err) => return Err((d, err)),
                };
                if !problem.is_empty() {
                    problems.push(with_facts(&problem, &t));
                }
                if t.applied && !t.applier.is_empty() {
                    finish(&mut t, STAGE_APPLY, true);
                }
            }
            if t.released && t.followed && t.deployed && t.applied {
                // A release its run delivers to the PCs is waited for on them whether or not
                // this PC has the app yet: a first release, or one this PC never installed,
                // isn't delivered by publishing it (AGT-84).
                let found = installed.get(&t.repo).cloned();
                if (found.is_some() || t.delivers) && !t.tag.is_empty() {
                    let inst = found.clone().unwrap_or_default();
                    t.tool = inst.tool.clone();
                    if t.tool.is_empty() {
                        t.tool = self.tool_of(&t.repo, &t.tag);
                    }
                    let mut done = found.is_some() && at_least(&inst.tag, &t.tag);
                    if self.pc_reports.is_some() || t.delivers {
                        match self.on_pcs(n, &mut t) {
                            Ok((on, problem)) => {
                                done = on;
                                if !problem.is_empty() {
                                    problems.push(with_facts(&problem, &t));
                                }
                            }
                            Err(err) => return Err((d, err)),
                        }
                    }
                    if done {
                        finish(&mut t, STAGE_INSTALL, true);
                        t.done = true;
                    }
                } else {
                    t.done = true;
                }
            }
            d.targets[i] = t;
            i += 1;
        }
        d.done = true;
        for t in d.targets.iter_mut() {
            t.late = 0;
            if t.done {
                continue;
            }
            d.done = false;
            let (_, stage) = t.step();
            // A late step is the strip's to show, never a wake (AGT-83). Late keeps the limit
            // it passed, not the time so far, so a step that stays late changes nothing on
            // later looks (AHT-71).
            let limit = late_after((self.usual)(&t.repo, &stage));
            if now - t.since > limit {
                t.late = limit;
            }
        }
        if d.done {
            d.ticket = self.ticket(n);
            return Ok((d, String::new(), times));
        }
        // Each problem is a post of its own.
        Ok((d, problems.join("\n\n"), times))
    }

    /// The work package a PR's description links, on Forgejo or GitHub, which the delivered
    /// post names (ATC-155); "" for a description linking none, or one that can't be read.
    fn ticket(&self, n: &Note) -> String {
        match self.ticket_of(n) {
            Ok(t) => t,
            Err(e) => {
                crate::log::warn("work package read failed", &[("pr", &n.key()), ("err", &e)]);
                String::new()
            }
        }
    }

    /// The work package a PR's description links, "" for none, or why its description
    /// couldn't be read: strip-owner closes a work package only once none of the PRs in
    /// flight links it (AGT-83), so a PR it can't read isn't taken as linking none.
    pub fn ticket_of(&self, n: &Note) -> Result<String> {
        if n.commit() {
            // A commit has no description to link one.
            return Ok(String::new());
        }
        let body = if n.host == forgejo::HOST && self.forge.is_some() {
            self.forge().pr(&n.repo, n.number)?.body
        } else if n.host.is_empty()
            && let Some(g) = &self.github
        {
            g.body(&n.repo, n.number)?
        } else {
            return Err(Error::new(format!("no sign-in to read {}", n.key())));
        };
        Ok(work_package()
            .find(&body)
            .map_or(String::new(), |m| m.as_str().to_string()))
    }

    /// Looks for the release that carries the change into t's repo, and starts it where
    /// nothing else will.
    fn release(&self, n: &Note, t: &mut Target, now: i64) -> Result<String> {
        let (mut module, mut version) = (String::new(), String::new());
        if !t.needs.is_empty() {
            let (m, v) = t.needs.split_once(' ').unwrap_or((&t.needs, ""));
            (module, version) = (m.to_string(), v.to_string());
        }
        let releases = self.forge().releases(&t.repo)?;
        if module.is_empty() {
            if let Some(found) = self.holding(&t.repo, &n.merge, n.merged, &releases)? {
                (t.tag, t.release_url, t.released) =
                    (found.tag.clone(), found.html_url.clone(), !found.draft);
                if found.draft {
                    return self.draft_release(n, t, &found);
                }
                return Ok(String::new());
            }
        } else if let Some(newest) = releases.first()
            && self.carries(&t.repo, &newest.tag, &t.mod_path, &module, &version)?
        {
            (t.tag, t.release_url, t.released) =
                (newest.tag.clone(), newest.html_url.clone(), !newest.draft);
            if newest.draft {
                return self.draft_release(n, t, newest);
            }
            return Ok(String::new());
        }
        let branch = self.forge().default_branch(&t.repo)?;
        if t.run == OLD_SUITE_BUMP {
            // Started before anvil wrote the bumps: main is what is waited for now.
            (t.started, t.run, t.retried, t.retook, t.updated) = (
                0,
                String::new(),
                String::new(),
                String::new(),
                String::new(),
            );
        }
        if t.started > 0 {
            return self.started(n, t, &branch, &module, &version, now);
        }
        let mut release = n.release.clone();
        if module.is_empty() && release == CHECK_FAILED {
            let statuses = self.merge_statuses(&n.repo, &n.merge)?;
            // A failed or cancelled run is carried only by a run of its workflow that did its
            // work (SO-4); a run cancelled because a newer one replaced it failed nothing
            // (AGT-81).
            let (held, _, failed) = self.carried(&n.repo, &branch, &n.merge, &statuses)?;
            if held.is_empty() {
                if !failed.is_empty() {
                    return Ok(self.release_failed(n, t, &branch, &failed));
                }
                // Still going, or nothing has replaced a cancelled run yet.
                return Ok(String::new());
            }
            // What holds it stands in for the failed run, as if that had passed now.
            (t.held, t.since, release) = (held, now, CHECK_PASSED.to_string());
        }
        // A repo on the suites whose suites run nothing on a push, and that keeps no
        // workflow of its own that does, has nothing to release: its merge is the delivery.
        if module.is_empty() {
            let (e, listed) = self.suites(&t.repo)?;
            if listed && !e.pushes() {
                let (_, own) = self.push_workflow(&t.repo, &branch)?;
                if !own {
                    // Nothing ran, so the time from the merge to this look is no step's.
                    (t.released, t.followed, t.since) = (true, true, now);
                    return Ok(String::new());
                }
            }
        }
        let mut start = String::new();
        if !module.is_empty() {
            let (_, listed) = self.suites(&t.repo)?;
            let on_main = self.carries(&t.repo, &branch, &t.mod_path, &module, &version)?;
            if listed {
                // A repo on the suites takes the module up by anvil's bump (MQ-8), read
                // on each look.
                if on_main {
                    return self.took_up(n, t, &branch, "", now);
                }
                return self.bump_refused(n, t, &branch, &module, &version);
            }
            start = BUMP_WORKFLOW.to_string();
            if on_main {
                // The bump is in; only its release is missing.
                start = RELEASE_WORKFLOW.to_string();
            } else {
                let (copied, missing) = self.copied(&module, &version)?;
                if !copied {
                    if !missing.is_empty() {
                        return Ok(new_notice("Forgejo copy missing", &n.title, &n.url)
                            .text("repo", &format!("{missing}, not on Forgejo"))
                            .text("version", &short(&version))
                            .row(
                                "waiting for",
                                &format!(
                                    "a Forgejo copy of {}, which the take-up reads from",
                                    code(&missing)
                                ),
                            )
                            .to_string());
                    }
                    return Ok(String::new());
                }
            }
        } else {
            let hand_run = self.hand_run(&t.repo, &branch)?;
            if hand_run {
                start = RELEASE_WORKFLOW.to_string();
            } else if release == CHECK_PASSED {
                // Every run the merge started passed and none released it, and no release waits
                // to be started: the repo doesn't release, so its main CI passing is the
                // delivery (AHT-71), once every run of its own has shown (AGT-57).
                if t.held.is_empty() && !n.merge.is_empty() {
                    let unseen = self.unseen_push_run(&t.repo, &branch, &n.merge)?;
                    if !unseen.is_empty() {
                        return Ok(String::new());
                    }
                    // What the runs said they delivered (SO-4).
                    let (delivered, run) = self.main_delivered(&t.repo, &n.merge)?;
                    (t.delivered, t.delivered_run) = (delivered, run);
                }
                (t.released, t.followed) = (true, true);
                return Ok(String::new());
            } else if release.is_empty() && !n.merge.is_empty() {
                // Its merge commit got no run in the time one starts. Where a push runs a
                // workflow, the runner dropped it (TMUX-114), and that workflow, started again
                // on the branch, runs as the push would have. Where nothing runs on a push,
                // the merge is the delivery.
                let (workflow, pushes) = self.push_workflow(&t.repo, &branch)?;
                if !pushes {
                    (t.released, t.followed, t.since) = (true, true, now);
                    return Ok(String::new());
                }
                start = workflow;
            }
        }
        if start.is_empty() {
            return Ok(String::new());
        }
        if let Err(e) = self.forge().dispatch(&t.repo, &start, &branch) {
            return Ok(couldnt_start(n, &t.repo, &start, &e));
        }
        (t.started, t.run) = (now, start);
        Ok(String::new())
    }

    /// What a release still a draft waits on: its run publishing it, or, when that run
    /// failed, the failure, which no event will move on from (FORGEJO-56).
    fn draft_release(&self, n: &Note, t: &Target, r: &forgejo::Release) -> Result<String> {
        if r.commit.is_empty() {
            return Ok(String::new());
        }
        let statuses = self.merge_statuses(&t.repo, &r.commit)?;
        let (pending, _, _) = tally(&statuses);
        if pending > 0 {
            return Ok(String::new());
        }
        // The run publishing it can be one a workflow_dispatch started, which leaves no
        // status on the commit, and a run a newer one replaced is no failure (AGT-81).
        let mut runs = self.forge().commit_runs(&t.repo, &r.commit)?;
        for run in runs.iter_mut() {
            if run.index == 0 {
                run.index = page_number(&run.html_url);
            }
        }
        let mut failed = failed_runs(&t.repo, &statuses);
        for run in &runs {
            let dead = failed.iter().any(|f| f.number == run.index && f.dead);
            if run.status == "cancelled" || dead {
            } else if !run.over() {
                return Ok(String::new());
            } else if run.status == "failure" && !failed.iter().any(|f| f.number == run.index) {
                failed.push(FailedRun {
                    number: run.index,
                    url: run_page(&t.repo, run.index),
                    dead: false,
                });
            }
        }
        let mut kept = Vec::new();
        for f in &failed {
            let state = self.run_state(&t.repo, f.number, &runs)?;
            if f.dead || state.status != "cancelled" {
                kept.push(f.clone());
            }
        }
        let mut failed = kept;
        if failed.is_empty() {
            return Ok(self.batch_unpublished(n, t, r, &statuses));
        }
        gostrings::slices::sort_func(&mut failed, |a, b| a.number.wrapping_sub(b.number).cmp(&0));
        let mut x = new_notice("Release unpublished", &n.title, &n.url)
            .row(
                "release",
                &format!(
                    "{} {}, still a draft",
                    path_base(&t.repo),
                    link(&r.tag, &r.html_url)
                ),
            )
            .text("commit", &short(&r.commit))
            .row("failed", &run_links(&failed))
            .row("waiting for", "a published release holding the change")
            .claude(
                "log",
                &code(&format!("pull-request logs {}", failed[0].url)),
            );
        if t.repo == n.repo && r.commit == n.merge {
            // strip-owner reruns the failed runs on the PR's own merge commit (rerun).
            x = x.claude(
                "rerun",
                &format!(
                    "{}, for a fault outside the change, such as Forgejo's or a runner's",
                    rerun_command(n)
                ),
            );
        } else {
            x = x.claude(
                "rerun",
                "the failed run, run again on Forgejo, for a fault outside the change, such as Forgejo's or a runner's",
            );
        }
        Ok(x.to_string())
    }

    /// What a complete draft whose runs all passed waits on where a landing's batch was to
    /// publish it: nothing while anvil's delivery status holds it, and where that
    /// status failed, the batch's word. Without the status, nothing.
    fn batch_unpublished(
        &self,
        n: &Note,
        t: &Target,
        r: &forgejo::Release,
        statuses: &[forgejo::Status],
    ) -> String {
        let Some(s) = crate::pcwords::batch_status(statuses) else {
            return String::new();
        };
        if s.status == "pending" || s.status == "success" {
            return String::new();
        }
        let mut x = new_notice("Release unpublished", &n.title, &n.url)
            .row(
                "release",
                &format!(
                    "{} {}, still a draft",
                    path_base(&t.repo),
                    link(&r.tag, &r.html_url)
                ),
            )
            .text("commit", &short(&r.commit))
            .row("batch", &crate::pcwords::batch_link(&s))
            .text("anvil", &s.description)
            .row("waiting for", "a published release holding the change");
        let number = crate::pcwords::batch_run(&s);
        if number != 0 {
            x = x.claude(
                "log",
                &code(&format!(
                    "pull-request logs {} --job {JOB_DELIVER}",
                    run_page(SUITES_REPO, number)
                )),
            );
        }
        x.claude(
            "rerun",
            "its release run, run again on Forgejo, which publishes and delivers it itself now that anvil no longer holds it, for a fault outside the change",
        )
        .to_string()
    }

    /// What the session hears of a failed run on the merge commit (AHT-139). A failure read
    /// from before strip-owner's rerun is the rerun's to settle.
    fn release_failed(&self, n: &Note, t: &Target, branch: &str, failed: &[FailedRun]) -> String {
        if t.reran > 0 && n.released < t.reran {
            return String::new();
        }
        let head = if t.reran > 0 {
            "Release failed again"
        } else {
            "Release failed"
        };
        let mut x = new_notice(head, &n.title, &n.url)
            .text("commit", &short(&n.merge))
            .row("failed", &run_links(failed));
        if t.reran > 0 {
            x = x.text("reran for", &t.rerun_why);
        }
        x = x.row(
            "waiting for",
            &format!(
                "a release holding the change, or a run on {} passing at a commit holding it",
                code(branch)
            ),
        );
        if let Some(f) = failed.first() {
            x = x.claude("log", &code(&format!("pull-request logs {}", f.url)));
        }
        x.claude(
            "rerun",
            &format!(
                "{}, for a fault outside the change, such as a runner's",
                rerun_command(n)
            ),
        )
        .claude("fix", "a new PR, for a fault in the change")
        .to_string()
    }

    /// A workflow of repo's own that a push to branch runs and that has no job on sha yet,
    /// "" for none (AGT-57); the default suite's push run is waited for the same way
    /// (PIPT-85). A workflow with a paths filter may rightly not run, so it isn't waited for.
    fn unseen_push_run(&self, repo: &str, branch: &str, sha: &str) -> Result<String> {
        for run in self.forge().commit_runs(repo, sha)? {
            if run.workflow == DEFAULT_SUITE_PUSH && run.event == "push" && !run.over() {
                return Ok(run.workflow);
            }
        }
        let names = match self.forge().workflows(repo, branch) {
            Err(e) if not_found(&e) => return Ok(String::new()),
            r => r?,
        };
        let mut statuses: Vec<forgejo::Status> = Vec::new();
        let mut read = false;
        for name in &names {
            let data = self
                .forge()
                .file(repo, branch, &format!("{WORKFLOW_DIR}{name}"))?;
            let body = text(&data).replace('\r', "");
            if !push_runs_on(&body, branch) || push_path_filtered(&body) {
                continue;
            }
            if !read {
                statuses = self.forge().statuses(repo, sha)?;
                read = true;
            }
            let shown = workflow_title(&body, name);
            let bare = gostrings::strings::trim_suffix(
                gostrings::strings::trim_suffix(name, ".yml"),
                ".yaml",
            );
            if !statuses.iter().any(|s| {
                let w = workflow_of(s);
                w == shown || w == *name || w == bare
            }) {
                return Ok(name.clone());
            }
        }
        Ok(String::new())
    }

    /// The statuses on a merge commit, with the runs a killed runner left blocked for good
    /// marked abandoned (mark_abandoned).
    pub(crate) fn merge_statuses(&self, repo: &str, sha: &str) -> Result<Vec<forgejo::Status>> {
        let statuses = self.forge().statuses(repo, sha)?;
        mark_abandoned(statuses, &mut |run| Ok(self.forge().run(repo, run)?.status))
    }

    /// Runs a merged PR's failed release again, on the session's word that it failed outside
    /// the change, which it gives as why (AGT-23). Where the default branch hasn't moved
    /// past the merge commit, each failed run runs all its jobs again there; where it has,
    /// the failed run's workflow starts afresh on the default branch. The delivery is then
    /// followed from scratch, from now. It names what it started, and records it even when a
    /// later one fails to start; on an error the delivery and what started are answered
    /// beside it.
    pub fn rerun(&self, n: &Note, d: Delivery, why: &str) -> RerunResult {
        let mut d = d;
        if d.targets.is_empty() {
            d.targets = vec![Target {
                repo: n.repo.clone(),
                since: n.merged.max(1),
                ..Default::default()
            }];
        }
        let t = &d.targets[0];
        let refuse = if n.host != forgejo::HOST {
            Some("strip-owner reruns only a Forgejo PR's release".to_string())
        } else if trim(why).is_empty() {
            Some("say why it failed outside the change".to_string())
        } else if n.merge.is_empty() {
            Some("it has no merge commit: nothing to rerun".to_string())
        } else if t.released && !t.tag.is_empty() {
            Some(format!(
                "{}'s release {} already holds the change",
                path_base(&n.repo),
                t.tag
            ))
        } else if t.reran > 0 && n.released < t.reran {
            Some("strip-owner already reran it, and the rerun hasn't finished".to_string())
        } else {
            None
        };
        if let Some(why) = refuse {
            return Err((d, Vec::new(), Error::new(why)));
        }
        let branch = match self.forge().default_branch(&n.repo) {
            Ok(b) => b,
            Err(e) => return Err((d, Vec::new(), e)),
        };
        let statuses = match self.merge_statuses(&n.repo, &n.merge) {
            Ok(s) => s,
            Err(e) => return Err((d, Vec::new(), e)),
        };
        let failed = failed_runs(&n.repo, &statuses);
        if failed.is_empty() {
            return self.start_unreleased(n, d, &branch, &statuses, why);
        }
        // Whether the branch has moved past the merge commit decides how.
        let after = match self.forge().after(&n.repo, &branch, &n.merge) {
            Ok(a) => a,
            Err(e) => return Err((d, Vec::new(), e)),
        };
        let (ran, mut err) = if holders(&after, &n.merge).is_empty() {
            self.rerun_failed(&n.repo, &statuses)
        } else {
            self.start_failed_on(&n.repo, &branch, &failed)
        };
        if !ran.is_empty() {
            d.targets[0] = Target {
                repo: n.repo.clone(),
                ..Default::default()
            };
            d.done = false;
        }
        self.reran(&mut d.targets[0], &ran, why);
        if err.is_none() && ran.is_empty() {
            err = Some(Error::new(format!(
                "the failed runs on its merge commit {} haven't finished: nothing to rerun yet",
                short(&n.merge)
            )));
        }
        match err {
            Some(e) => Err((d, ran, e)),
            None => Ok((d, ran)),
        }
    }

    /// Starts the repo's release workflow on branch for a merged PR whose runs all passed and
    /// released nothing of it (PIPT-37). The run is followed as one strip-owner started.
    fn start_unreleased(
        &self,
        n: &Note,
        mut d: Delivery,
        branch: &str,
        statuses: &[forgejo::Status],
        why: &str,
    ) -> RerunResult {
        let (pending, _, _) = tally(statuses);
        if statuses.is_empty() || pending > 0 {
            let e = Error::new(format!(
                "no failed run on its merge commit {} to rerun",
                short(&n.merge)
            ));
            return Err((d, Vec::new(), e));
        }
        let workflow = match self.push_workflow(&n.repo, branch) {
            Ok((w, _)) => w,
            Err(e) => return Err((d, Vec::new(), e)),
        };
        if workflow.is_empty() {
            let e = Error::new(format!(
                "{} has no release workflow to start",
                path_base(&n.repo)
            ));
            return Err((d, Vec::new(), e));
        }
        if let Err(e) = self.forge().dispatch(&n.repo, &workflow, branch) {
            return Err((
                d,
                Vec::new(),
                e.wrap(format!("starting {workflow} on {branch}: ")),
            ));
        }
        let ran = vec![format!("{workflow} on {branch}")];
        d.targets[0] = Target {
            repo: n.repo.clone(),
            started: self.now_unix(),
            run: workflow,
            ..Default::default()
        };
        d.done = false;
        self.reran(&mut d.targets[0], &ran, why);
        Ok((d, ran))
    }

    /// Starts each failed run's workflow afresh on branch, once per workflow.
    fn start_failed_on(
        &self,
        repo: &str,
        branch: &str,
        failed: &[FailedRun],
    ) -> (Vec<String>, Option<Error>) {
        let mut ran = Vec::new();
        let mut started: HashSet<String> = HashSet::new();
        for r in failed {
            let run = match self.forge().run(repo, r.number) {
                Ok(run) => run,
                Err(e) => return (ran, Some(e)),
            };
            if run.workflow.is_empty() {
                return (
                    ran,
                    Some(Error::new(format!(
                        "{} names no workflow to start again",
                        r.url
                    ))),
                );
            }
            if started.contains(&run.workflow) {
                continue;
            }
            if let Err(e) = self.forge().dispatch(repo, &run.workflow, branch) {
                return (
                    ran,
                    Some(e.wrap(format!("starting {} on {branch}: ", run.workflow))),
                );
            }
            started.insert(run.workflow.clone());
            ran.push(format!("{} on {branch}", run.workflow));
        }
        (ran, None)
    }

    /// Reads a PR strip-owner isn't following: merged, it comes back filled in as a merged
    /// note, so its release can be rerun and followed (AGT-23).
    pub fn merged_note(&self, n: &Note) -> Result<(Note, bool)> {
        let p = self.forge().pr(&n.repo, n.number)?;
        let mut n = n.clone();
        if !p.merged || p.merge_commit_sha.is_empty() {
            return Ok((n, false));
        }
        (n.state, n.merge, n.url, n.title) =
            ("merged".into(), p.merge_commit_sha, p.html_url, p.title);
        if let Ok(at) = gotime::parse(gotime::RFC3339, &p.merged_at) {
            n.merged = at.unix_secs();
        }
        Ok((n, true))
    }

    /// Runs an open PR's failed CI again on its head commit, on the session's word that it
    /// failed outside the change, which it gives as why (AHT-154). It names what it started,
    /// beside an error too.
    pub fn rerun_open(
        &self,
        n: &Note,
        why: &str,
    ) -> std::result::Result<Vec<String>, (Vec<String>, Error)> {
        if n.host != forgejo::HOST {
            return Err((
                Vec::new(),
                Error::new("strip-owner reruns only a Forgejo PR's runs"),
            ));
        }
        if trim(why).is_empty() {
            return Err((
                Vec::new(),
                Error::new("say why it failed outside the change"),
            ));
        }
        let p = self
            .forge()
            .pr(&n.repo, n.number)
            .map_err(|e| (Vec::new(), e))?;
        if p.merged {
            return Err((
                Vec::new(),
                Error::new(
                    "it is merged, and strip-owner reruns the release only of a merged PR handed over to it",
                ),
            ));
        }
        if p.state != "open" {
            return Err((Vec::new(), Error::new("it is closed: nothing to rerun")));
        }
        let statuses = self
            .merge_statuses(&n.repo, &p.head.sha)
            .map_err(|e| (Vec::new(), e))?;
        let (ran, err) = self.rerun_failed(&n.repo, &statuses);
        if let Some(e) = err {
            return Err((ran, e));
        }
        if ran.is_empty() {
            return Err((
                ran,
                Error::new(format!(
                    "no failed run on its head {} to rerun",
                    short(&p.head.sha)
                )),
            ));
        }
        Ok(ran)
    }

    /// Runs every failed run the statuses name again, all its jobs on the same commit. One a
    /// killed runner left with jobs blocked for good hasn't finished, and Forgejo reruns only
    /// a finished run, so it is cancelled first. It names the runs it started again, those
    /// before a failure included.
    fn rerun_failed(
        &self,
        repo: &str,
        statuses: &[forgejo::Status],
    ) -> (Vec<String>, Option<Error>) {
        let mut ran = Vec::new();
        for r in failed_runs(repo, statuses) {
            let mut result = self.forge().run(repo, r.number);
            if let Ok(run) = &result
                && run.status != "failure"
                && run.status != "cancelled"
            {
                if !r.dead {
                    continue;
                }
                if let Err(e) = self.forge().cancel(repo, run.id) {
                    result = Err(e);
                }
            }
            let outcome = result.and_then(|run| self.forge().rerun(repo, run.id));
            if let Err(e) = outcome {
                return (ran, Some(e.wrap(format!("rerunning {}: ", r.url))));
            }
            ran.push(r.url.clone());
        }
        (ran, None)
    }

    fn reran(&self, t: &mut Target, ran: &[String], why: &str) {
        if !ran.is_empty() {
            let now = self.now_unix();
            (t.reran, t.rerun_why, t.since) = (now, why.to_string(), now);
        }
    }

    /// Looks at what the home cluster runs from t's repo (AGENT-234). Every Argo CD app built
    /// from it has to have synced a commit holding the change, be Synced and Healthy, and run
    /// the repo's own images at the releases they were built at or later.
    fn deployed(&self, n: &Note, t: &mut Target) -> Result<String> {
        let Some(cluster) = &self.cluster else {
            t.deployed = true;
            return Ok(String::new());
        };
        let apps = match cluster() {
            Ok(a) => a,
            Err(e) => {
                t.cluster = e.to_string();
                return Ok(String::new());
            }
        };
        let want = self.change(n, t)?;
        let images = self.images(t)?;
        let (mut names, mut waits, mut problems) = (Vec::new(), Vec::new(), Vec::new());
        for a in &apps {
            if !a.from(&t.repo) {
                continue;
            }
            names.push(a.name.clone());
            let (wait, problem) = self.app_runs(n, t, a, &want, &images)?;
            if !problem.is_empty() {
                problems.push(problem);
            } else if !wait.is_empty() {
                waits.push(wait);
            }
        }
        (t.apps, t.cluster) = (names, waits.join("; "));
        if !problems.is_empty() {
            return Ok(problems.join("\n\n"));
        }
        t.deployed = waits.is_empty();
        Ok(String::new())
    }

    /// The images t's repo publishes, each named after it: the cluster-service suite's on
    /// Forgejo's registry (PIPT-30) and the web-app suite's on ACR (ROLAT-6). A release whose
    /// image inputs are unchanged carries the image it last built on, and says so in its
    /// image.txt (AGT-35).
    fn images(&self, t: &Target) -> Result<Vec<Image>> {
        let mut carried = String::new();
        if !t.tag.is_empty() {
            match self.forge().release_file(&t.repo, &t.tag, "image.txt") {
                Ok(pin) => carried = trim(&text(&pin)),
                Err(e) if not_found(&e) => {}
                Err(e) => return Err(e),
            }
        }
        let pinned = cluster::App {
            images: Some(vec![carried]),
            ..Default::default()
        };
        let mut out = Vec::new();
        for name in [
            format!("{}/{}", forgejo::HOST, t.repo),
            format!("{WEB_REGISTRY}/{}", path_base(&t.repo)),
        ] {
            let mut img = Image {
                name: name.clone(),
                release: t.tag.clone(),
            };
            let tag = pinned.tag(&name);
            if version_tag().is_match(tag) {
                img.release = tag.to_string();
            }
            out.push(img);
        }
        Ok(out)
    }

    /// The commit that carries the change into t's repo: the merge commit in the PR's own,
    /// the release's commit in a repo that took it up.
    fn change(&self, n: &Note, t: &Target) -> Result<String> {
        if t.needs.is_empty() {
            return Ok(n.merge.clone());
        }
        let releases = self.forge().releases(&t.repo)?;
        Ok(releases
            .iter()
            .find(|r| r.tag == t.tag)
            .map_or(String::new(), |r| r.commit.clone()))
    }

    /// Whether ref, a commit of repo, holds want, the change's commit; any does where that
    /// commit isn't known.
    fn holds(&self, repo: &str, r#ref: &str, want: &str) -> Result<bool> {
        if want.is_empty() {
            return Ok(true);
        }
        if r#ref.is_empty() {
            return Ok(false);
        }
        if r#ref == want {
            return Ok(true);
        }
        self.forge().contains(repo, r#ref, want)
    }

    /// What applies repo where it runs, "" for nothing, and whether it applies the repo's
    /// releases rather than each push.
    fn applier_of(&self, repo: &str) -> (String, bool, Option<Error>) {
        if HOMESVC_REPOS.contains(&repo) {
            return (NAS_APPLIER.into(), true, None);
        }
        let (e, err) = match self.suites(repo) {
            Ok((e, _)) => (e, None),
            Err(err) => (RepoTopics::default(), Some(err)),
        };
        let source = if e.nas {
            NAS_APPLIER.to_string()
        } else if !e.applier.is_empty() {
            e.applier.clone()
        } else {
            String::new()
        };
        let on_release = !source.is_empty() && e.has_suite("release");
        (source, on_release, err)
    }

    /// Looks at what t's repo's applier runs of it, where something applies it (AHT-177).
    fn on_applier(&self, n: &Note, t: &mut Target) -> Result<String> {
        let Some(reports) = &self.reports else {
            t.applied = true;
            return Ok(String::new());
        };
        let (source, on_release, err) = self.applier_of(&t.repo);
        if let Some(e) = err {
            return Err(e);
        }
        if source.is_empty() || on_release && t.tag.is_empty() {
            t.applied = true;
            return Ok(String::new());
        }
        t.applier = source.clone();
        let reports = match reports(&source, &t.repo, n.merged) {
            Ok(r) => r,
            Err(e) => {
                t.applying = e.to_string();
                return Ok(String::new());
            }
        };
        let Some(r) = reports.last() else {
            t.applying = format!("no word from {source} since the merge");
            return Ok(String::new());
        };
        let want = self.change(n, t)?;
        let held = self.holds(&t.repo, &r.to, &want)?;
        let name = path_base(&t.repo);
        if !held && r.action == REPORT_FAILED {
            t.applying = format!(
                "{source} failed to apply {name} at {}, before the change",
                short(&r.to)
            );
        } else if !held {
            t.applying = format!("{source} has {name} at {}, before the change", short(&r.to));
        } else if r.action == REPORT_APPLIED {
            (t.applied, t.applied_commit, t.applying) = (true, r.to.clone(), String::new());
        } else if r.action == REPORT_FAILED {
            return Ok(new_notice("Apply failed", &n.title, &n.url)
                .text("repo", &name)
                .text("commit", &short(&r.to))
                .text(&source, &first_line(&r.reason))
                .row(
                    "waiting for",
                    &format!("{source} applying a commit holding the change"),
                )
                .claude("fix", "a new PR, for a fault in the change")
                .to_string());
        } else {
            t.applying = format!(
                "{source} said {} of {name} at {}",
                gostrings::strconv::quote(&r.action),
                short(&r.to)
            );
        }
        Ok(String::new())
    }

    /// What app a still waits for before it runs the change, or what went wrong: (wait,
    /// problem).
    fn app_runs(
        &self,
        n: &Note,
        t: &Target,
        a: &cluster::App,
        want: &str,
        images: &[Image],
    ) -> Result<(String, String)> {
        let holds = |r: &str| self.holds(&t.repo, r, want);
        if a.operation == "Failed" || a.operation == "Error" {
            let failed = holds(&a.operation_revision);
            if failed.as_ref().is_err() || *failed.as_ref().unwrap_or(&false) {
                let notice = new_notice(
                    &format!(
                        "Cluster sync {}",
                        gostrings::strings::to_lower(&a.operation)
                    ),
                    &n.title,
                    &n.url,
                )
                .text("app", &a.name)
                .text("commit", &short(&a.operation_revision))
                .text("Argo CD", &first_line(&a.operation_message))
                .row("waiting for", "the cluster running a fix, from a new PR")
                .to_string();
                failed?;
                return Ok((String::new(), notice));
            }
        }
        let revision = a.revision(&t.repo).to_string();
        if !holds(&revision)? {
            return Ok((
                format!(
                    "Argo CD has {} at {}, before the change",
                    a.name,
                    short(&revision)
                ),
                String::new(),
            ));
        }
        if let Some(first) = a.errors.first() {
            return Ok((
                String::new(),
                new_notice("Cluster can't apply", &n.title, &n.url)
                    .text("app", &a.name)
                    .text("commit", &short(&revision))
                    .text("Argo CD", &first_line(first))
                    .row("waiting for", "the cluster running a fix, from a new PR")
                    .to_string(),
            ));
        }
        if a.sync != "Synced" {
            return Ok((format!("{} is {}", a.name, a.sync), String::new()));
        }
        if a.health == "Degraded" || a.health == "Missing" {
            return Ok((
                String::new(),
                new_notice("Cluster unhealthy", &n.title, &n.url)
                    .text("app", &a.name)
                    .text("commit", &short(&revision))
                    .text("health", &a.health)
                    .text("Argo CD", &first_line(&a.health_message))
                    .row("waiting for", "the app Healthy")
                    .to_string(),
            ));
        }
        if a.health != "Healthy" {
            return Ok((format!("{} is {}", a.name, a.health), String::new()));
        }
        for r in a.images.iter().flatten() {
            let wait = self.component(t, a, r, &holds)?;
            if !wait.is_empty() {
                return Ok((wait, String::new()));
            }
        }
        for image in images {
            let tag = a.tag(&image.name);
            if tag.is_empty() {
            } else if version_tag().is_match(tag)
                && !image.release.is_empty()
                && !at_least(tag, &image.release)
            {
                return Ok((
                    format!(
                        "{} runs {}:{tag}, not {} yet",
                        a.name,
                        path_base(&image.name),
                        image.release
                    ),
                    String::new(),
                ));
            } else if commit_tag().is_match(tag) && !holds(tag)? {
                return Ok((
                    format!(
                        "{} runs {}:{tag}, built before the change",
                        a.name,
                        path_base(&image.name)
                    ),
                    String::new(),
                ));
            }
        }
        Ok((String::new(), String::new()))
    }

    /// What an image a, the app, runs still waits for, where the image is one of t's repo's
    /// components: its tag, prefixed with the image's name, is a tag of the repo (AHT-148).
    fn component(
        &self,
        t: &Target,
        a: &cluster::App,
        r: &str,
        holds: &dyn Fn(&str) -> Result<bool>,
    ) -> Result<String> {
        let r = r.split_once('@').map_or(r, |(x, _)| x);
        let Some(rest) = r.strip_prefix(&format!("{}/", forgejo::HOST)) else {
            return Ok(String::new());
        };
        let Some((name, tag)) = rest.split_once(':') else {
            return Ok(String::new());
        };
        if path_dir(name) != path_dir(&t.repo) || !version_tag().is_match(tag) {
            return Ok(String::new());
        }
        let base = path_base(name);
        let tags = self.forge().tags(&t.repo)?;
        let (mut running, mut newest) = (String::new(), String::new());
        for g in &tags {
            let Some(version) = g.name.strip_prefix(&format!("{base}-")) else {
                continue;
            };
            if !version_tag().is_match(version) {
                continue;
            }
            if newest.is_empty() {
                newest = g.commit.sha.clone();
            }
            if version == tag {
                running = g.commit.sha.clone();
            }
        }
        if running.is_empty() {
            return Ok(String::new());
        }
        if !holds(&newest)? {
            return Ok(String::new());
        }
        if holds(&running)? {
            return Ok(String::new());
        }
        Ok(format!(
            "{} runs {base}:{tag}, built before the change",
            a.name
        ))
    }

    /// Follows a workflow strip-owner started for t. A failed run is started once more
    /// (AGENT-240), and a second failure, or a cancelled run, is the session's to hear. A bump
    /// that found the module already bumped still needs its release.
    fn started(
        &self,
        n: &Note,
        t: &mut Target,
        branch: &str,
        module: &str,
        version: &str,
        now: i64,
    ) -> Result<String> {
        let since = gotime::Time::unix(t.started - 60, 0);
        let all = self.forge().runs(&t.repo, &t.run, &since)?;
        let runs: Vec<&forgejo::WorkflowRun> =
            all.iter().filter(|r| r.html_url != t.retried).collect();
        let Some(run) = runs.first() else {
            return Ok(String::new());
        };
        match run.status.as_str() {
            "failure" => {
                if t.retried.is_empty() {
                    if let Err(e) = self.forge().dispatch(&t.repo, &t.run, branch) {
                        return Ok(own_run(n, t, "failed and couldn't restart")
                            .row("failed", &link("run", &run.html_url))
                            .text("Forgejo", &e.to_string())
                            .to_string());
                    }
                    (t.retried, t.started) = (run.html_url.clone(), now);
                    return Ok(String::new());
                }
                Ok(own_run(n, t, "failed twice")
                    .row(
                        "failed",
                        &format!(
                            "{}, {}",
                            link("first run", &t.retried),
                            link("second run", &run.html_url)
                        ),
                    )
                    .to_string())
            }
            "cancelled" => Ok(own_run(n, t, "cancelled")
                .row("cancelled", &link("run", &run.html_url))
                .to_string()),
            "success" => {
                if t.run != BUMP_WORKFLOW {
                    if !module.is_empty() {
                        return Ok(String::new());
                    }
                    self.passed(n, t, run)?;
                    return Ok(String::new());
                }
                let on_main = self.carries(&t.repo, branch, &t.mod_path, module, version)?;
                if !on_main {
                    return self.take_up(n, t, run, branch, now);
                }
                let url = run.html_url.clone();
                self.took_up(n, t, branch, &url, now)
            }
            _ => Ok(String::new()),
        }
    }

    /// Settles a target whose main carries the module, once its take-up landed (AGT-66,
    /// FORGEJO-56). unreleased is the take-up run strip-owner started, "" where none was
    /// ours.
    fn took_up(
        &self,
        n: &Note,
        t: &mut Target,
        branch: &str,
        unreleased: &str,
        now: i64,
    ) -> Result<String> {
        if !self.hand_run(&t.repo, branch)? {
            let (_, pushes) = self.push_workflow(&t.repo, branch)?;
            if !pushes {
                (t.released, t.followed, t.unreleased) = (true, true, unreleased.to_string());
            }
            return Ok(String::new());
        }
        if let Err(e) = self.forge().dispatch(&t.repo, RELEASE_WORKFLOW, branch) {
            return Ok(couldnt_start(n, &t.repo, RELEASE_WORKFLOW, &e));
        }
        (t.started, t.run, t.retried) = (now, RELEASE_WORKFLOW.to_string(), String::new());
        Ok(String::new())
    }

    /// What a target on the suites hears while its main doesn't carry the module: nothing,
    /// until anvil says on the PR it landed that it couldn't write the repo's bump.
    fn bump_refused(
        &self,
        n: &Note,
        t: &Target,
        branch: &str,
        module: &str,
        version: &str,
    ) -> Result<String> {
        if n.host != forgejo::HOST || n.commit() {
            return Ok(String::new());
        }
        let comments = self.forge().comments(&n.repo, n.number)?;
        // In anvil's name or merge-queue's while anvil switches from merge-queue's names (MQ-41; forgejo-api's rollout readers).
        let prefix = format!(
            "couldn't write {}'s dependency bump for this change, so it doesn't take it yet: ",
            t.repo
        );
        let mut why: Option<String> = None;
        for c in &comments {
            if let Some(rest) = forgejo::queue_said(&c.body).and_then(|s| s.strip_prefix(&prefix))
                && forgejo::is_queue_user(&c.user.login)
            {
                why = Some(rest.to_string());
            }
        }
        let Some(why) = why else {
            return Ok(String::new());
        };
        let (name, wants) = (
            path_base(&t.repo),
            format!("{} {}", path_base(module), shown_version(version)),
        );
        Ok(new_notice("Dependency bump failed", &n.title, &n.url)
            .text("repo", &name)
            .text("version", &wants)
            .text("anvil", &why)
            .row("waiting for", &format!("{} of {name} requiring {wants} or newer", code(branch)))
            .claude(
                "fix",
                &format!("a PR of {name}'s own moving its go.mod to {module} {version}, for what anvil's go command refused"),
            )
            .to_string())
    }

    /// Says t, a repo on the suites listed to take a module up, is no target, as no bump will
    /// ever come for it (SO-8).
    fn no_take_up(&self, n: &Note, targets: &[Target], t: &Target) -> Result<bool> {
        if !t.queue_bumps || t.released || t.needs.is_empty() {
            return Ok(false);
        }
        if self.no_bump(n, targets, t)? {
            return Ok(true);
        }
        self.left_module(t)
    }

    /// Says t's repo no longer requires the module it was listed to take up (ATT-52).
    fn left_module(&self, t: &Target) -> Result<bool> {
        let branch = self.forge().default_branch(&t.repo)?;
        let data = match self
            .forge()
            .file(&t.repo, &branch, &path_join(&t.mod_path, "go.mod"))
        {
            Err(e) if not_found(&e) => return Ok(true),
            r => r?,
        };
        let module = t.needs.split_once(' ').map_or(t.needs.as_str(), |(m, _)| m);
        Ok(required(&text(&data), module).is_empty())
    }

    /// Says t, a repo on the suites listed to take up the PR's own module at its release, is
    /// no target: anvil said on the PR that it writes no repo's bump for the change.
    fn no_bump(&self, n: &Note, targets: &[Target], t: &Target) -> Result<bool> {
        if !t.queue_bumps || t.released || n.host != forgejo::HOST || n.commit() {
            return Ok(false);
        }
        let Some(own) = targets
            .iter()
            .find(|o| o.repo == n.repo && o.needs.is_empty())
        else {
            return Ok(false);
        };
        if own.tag.is_empty() {
            return Ok(false);
        }
        let (module, version) = t.needs.split_once(' ').unwrap_or((&t.needs, ""));
        if version != own.tag {
            return Ok(false);
        }
        let comments = self.forge().comments(&n.repo, n.number)?;
        if !comments.iter().any(|c| {
            forgejo::is_queue_user(&c.user.login)
                && forgejo::queue_said(&c.body).is_some_and(|s| s.starts_with(NO_BUMP_SAID))
        }) {
            return Ok(false);
        }
        let gomod = match self.forge().file(&own.repo, &own.tag, "go.mod") {
            Err(e) if not_found(&e) => return Ok(false),
            r => r?,
        };
        Ok(submatch(module_line(), &text(&gomod)).is_some_and(|m| m[1] == module))
    }

    /// Settles a release run strip-owner started that passed (AGT-20).
    fn passed(&self, n: &Note, t: &mut Target, run: &forgejo::WorkflowRun) -> Result<()> {
        let releases = self.forge().releases(&t.repo)?;
        if let Some(found) = self.holding(&t.repo, &n.merge, n.merged, &releases)? {
            (t.tag, t.release_url, t.released) =
                (found.tag.clone(), found.html_url.clone(), !found.draft);
            return Ok(());
        }
        (t.released, t.followed, t.unreleased) = (true, true, run.html_url.clone());
        Ok(())
    }

    /// Follows the PR the take-up run of a repo off the suites opened on deps/<run id>
    /// (PIPT-3), until its merge puts the module on main (FORGEJO-5).
    fn take_up(
        &self,
        n: &Note,
        t: &mut Target,
        run: &forgejo::WorkflowRun,
        branch: &str,
        now: i64,
    ) -> Result<String> {
        let Some(pr) = self
            .forge()
            .pr_by_head(&t.repo, &format!("deps/{}", run.id))?
        else {
            return Ok(String::new());
        };
        if pr.state != "open" {
            // Closed by a newer take-up, or merged: main carries it on a later look.
            return Ok(String::new());
        }
        let name = path_base(&t.repo);
        let take_up = |head: &str| {
            new_notice(head, &n.title, &n.url).row(
                "update PR",
                &format!("{name} {}", link(&pr.title, &pr.html_url)),
            )
        };
        if !pr.mergeable && now - forgejo::unix(&pr.created) > CONFLICT_SETTLE {
            if !t.retook.is_empty() {
                return Ok(take_up("Dependency update conflicts again")
                    .text("base", branch)
                    .row(
                        "before",
                        &format!(
                            "{}, which conflicted too",
                            link("the update PR before it", &t.retook)
                        ),
                    )
                    .to_string());
            }
            if let Err(e) = self.forge().dispatch(&t.repo, &t.run, branch) {
                return Ok(take_up("Dependency update conflicts")
                    .text("base", branch)
                    .text(
                        "restart",
                        &format!("strip-owner couldn't start another: {e}"),
                    )
                    .to_string());
            }
            (t.retook, t.started) = (pr.html_url.clone(), now);
            return Ok(String::new());
        }
        let statuses = self.forge().statuses(&t.repo, &pr.head.sha)?;
        let failed: Vec<&str> = statuses
            .iter()
            .filter(|s| s.status == "failure" || s.status == "error")
            .map(|s| s.context.as_str())
            .collect();
        if !failed.is_empty() {
            return Ok(take_up("Dependency update failed")
                .text("failed", &failed.join(", "))
                .row(
                    "waiting for",
                    &format!(
                        "{} carrying the update, with {name}'s fix in a PR of its own",
                        code(branch)
                    ),
                )
                .to_string());
        }
        if t.updated == pr.head.sha {
            return Ok(String::new());
        }
        if !self.forge().blocks_outdated(&t.repo, branch)? {
            return Ok(String::new());
        }
        if self.forge().behind(&t.repo, branch, &pr.head.sha)? == 0 {
            return Ok(String::new());
        }
        if let Err(e) = self.forge().update_branch(&t.repo, pr.number) {
            // Merged or closed since it was read: its branch is gone, and so is the need.
            match self.forge().pr_by_head(&t.repo, &pr.head.r#ref) {
                Err(rerr) => return Err(rerr),
                Ok(again) if again.as_ref().is_none_or(|p| p.state != "open") => {
                    return Ok(String::new());
                }
                Ok(_) => {}
            }
            return Ok(take_up("Dependency update behind")
                .text(
                    "base",
                    &format!("{branch}, which merges only a PR level with it"),
                )
                .text(
                    "update",
                    &format!("strip-owner couldn't bring it level: {e}"),
                )
                .to_string());
        }
        t.updated = pr.head.sha.clone();
        Ok(String::new())
    }

    /// The oldest release whose commit holds sha: the first to carry the change.
    fn holding(
        &self,
        repo: &str,
        sha: &str,
        merged: i64,
        releases: &[forgejo::Release],
    ) -> Result<Option<forgejo::Release>> {
        for r in releases.iter().rev() {
            if sha.is_empty() || forgejo::unix(&r.created) < merged - 60 {
                continue;
            }
            if r.commit == sha || self.forge().contains(repo, &r.commit, sha)? {
                return Ok(Some(r.clone()));
            }
        }
        Ok(None)
    }

    /// Whether the go.mod in mod_path at ref requires module at version or newer, compared as
    /// Go compares module versions.
    fn carries(
        &self,
        repo: &str,
        r#ref: &str,
        mod_path: &str,
        module: &str,
        version: &str,
    ) -> Result<bool> {
        let data = match self
            .forge()
            .file(repo, r#ref, &path_join(mod_path, "go.mod"))
        {
            Err(e) if not_found(&e) => return Ok(false),
            r => r?,
        };
        let have = required(&text(&data), module);
        if have.is_empty() {
            return Ok(false);
        }
        if commit_tag().is_match(version) {
            return self.pinned(module, &have, version);
        }
        Ok(go_at_least(&have, version))
    }

    /// Whether a pseudo-version of a GitHub module, have, names a commit holding sha.
    fn pinned(&self, module: &str, have: &str, sha: &str) -> Result<bool> {
        let (Some(repo), Some(m), Some(g)) = (
            module.strip_prefix("github.com/"),
            submatch(pseudo_commit(), have),
            &self.github,
        ) else {
            return Ok(false);
        };
        if sha.starts_with(m[1].as_str()) {
            return Ok(true);
        }
        g.contains(repo, &m[1], sha)
    }

    /// Whether Forgejo's copy of a GitHub module taken up by commit holds that commit on its
    /// default branch (FORGEJO-29); where Forgejo has no copy, the GitHub repo it lacks.
    fn copied(&self, module: &str, version: &str) -> Result<(bool, String)> {
        let Some(repo) = module
            .strip_prefix("github.com/")
            .filter(|_| commit_tag().is_match(version))
        else {
            return Ok((true, String::new()));
        };
        let branch = match self.forge().default_branch(repo) {
            Err(e) if not_found(&e) => return Ok((false, repo.to_string())),
            r => r?,
        };
        Ok((
            self.forge().contains(repo, &branch, version)?,
            String::new(),
        ))
    }

    /// Whether a repo's release workflow only runs when started: one with no push trigger,
    /// or one whose push trigger only some paths start (AGT-30).
    fn hand_run(&self, repo: &str, branch: &str) -> Result<bool> {
        let data =
            match self
                .forge()
                .file(repo, branch, &format!("{WORKFLOW_DIR}{RELEASE_WORKFLOW}"))
            {
                Err(e) if not_found(&e) => return Ok(false),
                r => r?,
            };
        let on = triggers(&text(&data));
        if !on.contains("workflow_dispatch") {
            return Ok(false);
        }
        let Some(push) = on.find("push:") else {
            return Ok(true);
        };
        let mut rest = &on[push..];
        if let Some(next) = next_trigger().find(&rest["push:".len()..]) {
            rest = &rest[.."push:".len() + next.start()];
        }
        Ok(rest.contains("paths"))
    }

    /// The workflow a push to branch runs that can also be started: the one that would have
    /// released the merge, "" for none; and whether a push runs any workflow at all.
    fn push_workflow(&self, repo: &str, branch: &str) -> Result<(String, bool)> {
        let (e, listed) = self.suites(repo)?;
        if listed && !e.publisher().is_empty() {
            return Ok((e.publisher(), true));
        }
        let names = match self.forge().workflows(repo, branch) {
            Err(e) if not_found(&e) => return Ok((String::new(), false)),
            r => r?,
        };
        let mut pushes = false;
        for name in &names {
            let data = text(
                &self
                    .forge()
                    .file(repo, branch, &format!("{WORKFLOW_DIR}{name}"))?,
            );
            if !push_runs_on(&data, branch) {
                continue;
            }
            pushes = true;
            if triggers(&data).contains("workflow_dispatch") {
                return Ok((name.clone(), true));
            }
        }
        Ok((String::new(), pushes))
    }

    /// One look at a merged GitHub PR's delivery (AGENT-236). Its own repo is reached as
    /// github_delivery says; where a Forgejo repo of the same owner bumps the module its repo
    /// makes, the change is then followed into that repo, released and installed.
    pub fn advance_github(
        &self,
        n: &Note,
        d: Delivery,
    ) -> std::result::Result<(Delivery, String, Vec<Timing>), (Delivery, Error)> {
        let mut d = d;
        if d.targets.is_empty() {
            let (mut own, problem) = crate::github_land::github_delivery(n);
            if !own.done || !problem.is_empty() {
                return Ok((own, problem, Vec::new()));
            }
            // Delivered here at once: its post names its work package, as advance's does.
            own.ticket = self.ticket(n);
            if self.forge.is_none() {
                return Ok((own, String::new(), Vec::new()));
            }
            let gomod = match self
                .github
                .as_ref()
                .expect("a Look with GitHub")
                .file(&n.repo, &n.merge, "go.mod")
            {
                Err(e) if not_found(&e) => return Ok((own, String::new(), Vec::new())),
                Err(e) => return Err((d, e)),
                Ok(g) => g,
            };
            let now = self.now_unix();
            let more = match self.takers(&n.repo, &text(&gomod), &n.merge, &[], now) {
                Ok(m) => m,
                Err(e) => return Err((own, e)),
            };
            if more.is_empty() {
                return Ok((own, String::new(), Vec::new()));
            }
            let me = Target {
                repo: n.repo.clone(),
                since: now,
                released: true,
                followed: true,
                deployed: true,
                done: true,
                ..Default::default()
            };
            let mut targets = vec![me];
            targets.extend(more);
            d = Delivery {
                applied: own.applied,
                targets,
                ..Default::default()
            };
        }
        self.advance(n, d)
    }

    /// The repos that take t's release up.
    fn downstream(&self, t: &Target, have: &[Target], now: i64) -> Result<Vec<Target>> {
        if t.tag.is_empty() {
            return Ok(Vec::new());
        }
        let gomod = match self.forge().file(&t.repo, &t.tag, "go.mod") {
            Err(e) if not_found(&e) => return Ok(Vec::new()),
            r => r?,
        };
        self.takers(&t.repo, &text(&gomod), &t.tag, have, now)
    }

    /// The Forgejo repos of repo's owner that take up version of the module gomod declares:
    /// each on the Go suite whose go.mod requires the module (PIPT-34), or, off the suites,
    /// whose own dispatch.yml names it.
    fn takers(
        &self,
        repo: &str,
        gomod: &str,
        version: &str,
        have: &[Target],
        now: i64,
    ) -> Result<Vec<Target>> {
        let Some(module) = submatch(module_line(), gomod) else {
            return Ok(Vec::new());
        };
        let module = &module[1];
        let repos = match self.forge().repos(&path_dir(repo)) {
            // A person's repos, not an organisation's: nothing bumps from them.
            Err(e) if not_found(&e) => return Ok(Vec::new()),
            r => r?,
        };
        let mut out = Vec::new();
        for r in &repos {
            let taker = &r.full_name;
            if taker == repo || targeted(have, taker) {
                continue;
            }
            let e = read_topics(&r.topics);
            let listed = !e.suites.is_empty();
            // A no-take-up repo's requirements move only by hand (AHT-257).
            if listed && (!e.has_suite("go") || e.has_topic("no-take-up")) {
                continue;
            }
            let branch = self.forge().default_branch(taker)?;
            if listed {
                let gomod = match self.forge().file(taker, &branch, "go.mod") {
                    Err(e) if not_found(&e) => continue,
                    r => r?,
                };
                if !required(&text(&gomod), module).is_empty() {
                    out.push(Target {
                        repo: taker.clone(),
                        needs: format!("{module} {version}"),
                        mod_path: ".".into(),
                        queue_bumps: true,
                        since: now,
                        ..Default::default()
                    });
                }
                continue;
            }
            let bump =
                match self
                    .forge()
                    .file(taker, &branch, &format!("{WORKFLOW_DIR}{BUMP_WORKFLOW}"))
                {
                    Err(e) if not_found(&e) => continue,
                    r => text(&r?),
                };
            if !names(&bump, module) {
                continue;
            }
            let mod_path = submatch(go_mod_path(), &bump).map_or(".".to_string(), |m| m[1].clone());
            out.push(Target {
                repo: taker.clone(),
                needs: format!("{module} {version}"),
                mod_path,
                since: now,
                ..Default::default()
            });
        }
        Ok(out)
    }
}

/// at-update's program, in its current folder under Program Files.
pub fn at_update_program() -> String {
    let files = std::env::var("ProgramFiles").unwrap_or_else(|_| r"C:\Program Files".into());
    gopath::join(&[&files, "at-home", "at-update", "current", "at-update.exe"])
}

/// What is installed on this PC, by repo, as at-update answers `at-update list` (AU-11;
/// its record is its own store, which nothing else reads). A machine without at-update
/// installs nothing.
pub fn read_installed() -> Result<HashMap<String, Install>> {
    let exe = at_update_program();
    if std::fs::metadata(&exe).is_err() {
        return Ok(HashMap::new());
    }
    let mut cmd = std::process::Command::new(&exe);
    cmd.arg("list").stdin(std::process::Stdio::null());
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x0800_0000); // CREATE_NO_WINDOW
    }
    let out = cmd
        .output()
        .map_err(|e| Error::new(format!("at-update list: {e}")))?;
    if !out.status.success() {
        return Err(Error::new(format!(
            "at-update list: {}: {}",
            out.status,
            String::from_utf8_lossy(&out.stderr).trim()
        )));
    }
    parse_list(&String::from_utf8_lossy(&out.stdout))
}

/// `at-update list`'s answer, by repo: each app's name, repo and tag.
pub fn parse_list(text: &str) -> Result<HashMap<String, Install>> {
    let table: toml::Table = text
        .parse()
        .map_err(|e: toml::de::Error| Error::new(format!("at-update list: {}", e.message())))?;
    let mut out = HashMap::new();
    for (tool, app) in table {
        let field = |k: &str| {
            app.get(k)
                .and_then(toml::Value::as_str)
                .unwrap_or("")
                .to_string()
        };
        let i = Install {
            repo: field("repo"),
            tag: field("tag"),
            tool,
        };
        out.insert(i.repo.clone(), i);
    }
    Ok(out)
}

#[cfg(test)]
mod list_tests {
    /// at-update v0.1.87's answer, cut to two apps.
    #[test]
    fn reads_at_update_list() {
        let text = r#"[at-claude]
repo = "ordos/at-claude"
tag = "v0.1.420"
kind = "program"
entry = "at-claude.exe"
folder = 'C:\Program Files\at-home\at-claude\current'

[[at-claude.logs]]
app = "at-claude"
path = '%LOCALAPPDATA%\at-claude\at-claude.log'

[spirelens]
repo = "romaine-life/spirelens"
tag = "v0.5.16"
kind = "sts2-mod"
"#;
        let got = super::parse_list(text).unwrap();
        assert_eq!(got.len(), 2);
        let a = &got["ordos/at-claude"];
        assert_eq!((a.tool.as_str(), a.tag.as_str()), ("at-claude", "v0.1.420"));
        assert_eq!(got["romaine-life/spirelens"].tag, "v0.5.16");
        assert!(super::parse_list("").unwrap().is_empty());
        assert!(super::parse_list("[x\n").is_err());
    }
}
