//! A PR on the home Forgejo (forgejo.go): its read, its statuses, landing it, ready, and
//! keeping it fresh.

use std::io::Write;
use std::sync::RwLock;
use std::time::Duration;

use crate::checks::{forgejo_checks, read_stages};
use crate::gh::{Ref, short};
use crate::gore::{atoi, re, say, submatch, unix};
use crate::known::lookup_run;
use crate::note::{FullRead, note, note_read};
use crate::ready::{ReadyOptions, check_local, wait_for_head_to_move};
use crate::status::{
    CiResult, ReadyLines, clock, draft_detail, first_line, last, ready_block, scanner, status,
};
use crate::{Error, Kind, Result};

/// How Forgejo marks a draft: a title prefix.
const WIP_PREFIXES: [&str; 2] = ["WIP:", "[WIP]"];

pub(crate) fn is_draft(pr: &forgejo::Pr) -> bool {
    pr.draft
        || WIP_PREFIXES
            .iter()
            .any(|p| gostrings::strings::to_upper(&pr.title).starts_with(p))
}

/// GitHub's word for the PR's state, which the strip and callers use.
pub(crate) fn pr_state(pr: &forgejo::Pr) -> &'static str {
    if pr.merged {
        "MERGED"
    } else if pr.state == "closed" {
        "CLOSED"
    } else {
        "OPEN"
    }
}

/// Whether the branch conflicts with its base. Forgejo reports every WIP PR as not
/// mergeable, conflict or none, so a draft's conflict can't be told.
pub(crate) fn conflicted(pr: &forgejo::Pr) -> bool {
    !pr.mergeable && !is_draft(pr)
}

fn mergeable(pr: &forgejo::Pr) -> String {
    if is_draft(pr) {
        return "unknown (Forgejo says false for any draft)".into();
    }
    pr.mergeable.to_string()
}

/// Counts commit statuses the way the ready block does. Forgejo Actions reports each job
/// as one status; "warning" is non-blocking, and "skipped" is a job whose own condition left
/// it out.
pub(crate) fn tally(statuses: &[forgejo::Status]) -> (i64, i64, i64) {
    let (mut pending, mut failing, mut neutral) = (0, 0, 0);
    for s in statuses {
        match s.status.as_str() {
            "pending" => pending += 1,
            "success" | "skipped" => {}
            "warning" => neutral += 1,
            _ => failing += 1,
        }
    }
    (pending, failing, neutral)
}

/// Marks a status that will never leave pending. tally counts it as failing.
pub(crate) const ABANDONED: &str = "abandoned";

/// How Forgejo describes a job waiting on its needs. A job that has been picked up or is
/// ready to be says something else. Hard-coded there, not translated.
pub(crate) const BLOCKED_JOB: &str = "Blocked by required conditions";

pub(crate) fn status_run() -> &'static regex::Regex {
    re!(r"/actions/runs/([0-9]+)(/|$)")
}

/// The run number of a pending status, 0 for any other status or one that names no run,
/// like a third party's.
pub(crate) fn pending_run(s: &forgejo::Status) -> i64 {
    if s.status != "pending" {
        return 0;
    }
    run_number(s)
}

/// The run number a status names, 0 for one that names no run of the commit's own repo:
/// merge-queue's delivery status links a landing's batch run, which is
/// pipeline-templates' (BATCH_CONTEXT), never one of the repo whose commit it is on.
pub(crate) fn run_number(s: &forgejo::Status) -> i64 {
    if forgejo::is_queue_context(&s.context, crate::pcwords::BATCH_CONTEXT) {
        return 0;
    }
    match submatch(status_run(), &s.target_url) {
        Some(m) => atoi(&m[1]),
        None => 0,
    }
}

/// Each run with a pending status on the commit, in the order first named, and whether
/// every one of its pending statuses is a job blocked on its needs, so nothing in it is
/// still going.
pub(crate) fn blocked_runs(statuses: &[forgejo::Status]) -> Vec<(i64, bool)> {
    let mut runs: Vec<(i64, bool)> = Vec::new();
    for s in statuses {
        let run = pending_run(s);
        if run == 0 {
            continue;
        }
        let blocked = s.description == BLOCKED_JOB;
        match runs.iter_mut().find(|(r, _)| *r == run) {
            Some((_, b)) => *b = *b && blocked,
            None => runs.push((run, blocked)),
        }
    }
    runs
}

/// Finds what a killed runner leaves behind: Forgejo fails the job but doesn't re-read
/// what needs it, so those jobs stay blocked and their statuses pending. Only a run with
/// nothing left but blocked jobs and something failed counts: a failed status of its own on
/// the commit, or else the run's state. Forgejo 17 reads such a run as blocked, not failed,
/// so the state alone misses it. run_state answers for a run number. (Go walks its map of
/// runs in no set order; this asks in the order the statuses first name them.)
pub(crate) fn mark_abandoned(
    mut statuses: Vec<forgejo::Status>,
    run_state: &mut dyn FnMut(i64) -> Result<String>,
) -> Result<Vec<forgejo::Status>> {
    let mut dead = blocked_runs(&statuses);
    let failed: Vec<i64> = statuses
        .iter()
        .filter(|s| tally(std::slice::from_ref(s)).1 > 0)
        .map(run_number)
        .collect();
    for (run, blocked) in dead.iter_mut() {
        if *blocked && !failed.contains(run) {
            let state = run_state(*run)?;
            *blocked = state == "failure" || state == "cancelled";
        }
    }
    for s in statuses.iter_mut() {
        let run = pending_run(s);
        if dead.iter().any(|(r, d)| *r == run && *d) {
            s.status = ABANDONED.into();
        }
    }
    Ok(statuses)
}

/// Takes merge-queue's own status out of a commit's statuses: it says where a queued PR
/// is in line or why it stopped, and is never CI.
pub(crate) fn split_queue(
    statuses: Vec<forgejo::Status>,
) -> (Vec<forgejo::Status>, Option<forgejo::Status>) {
    let mut ci = Vec::new();
    let mut queue = None;
    for s in statuses {
        // While it is renamed anvil (MQ-41) a head can carry its status under both names:
        // the newer says where the PR is.
        if forgejo::is_queue_context(&s.context, forgejo::QUEUE_CONTEXT) {
            if queue
                .as_ref()
                .is_none_or(|q: &forgejo::Status| forgejo::unix(&s.created) >= forgejo::unix(&q.created))
            {
                queue = Some(s);
            }
        } else {
            ci.push(s);
        }
    }
    (ci, queue)
}

/// The CI statuses on sha with the abandoned ones marked, so the wait, the read and
/// pull-request ready's refusal all see the same thing, and merge-queue's status apart.
pub(crate) fn head_statuses(
    c: &forgejo::Client,
    repo: &str,
    sha: &str,
) -> Result<(Vec<forgejo::Status>, Option<forgejo::Status>)> {
    let statuses = c.statuses(repo, sha)?;
    let (ci, queue) = split_queue(statuses);
    let ci = mark_abandoned(ci, &mut |run| Ok(lookup_run(c, repo, run)?.status))?;
    Ok((ci, queue))
}

/// read for a PR on the home Forgejo: the same fixed read and ready block, from Forgejo's
/// API.
pub(crate) fn forgejo_read(r: &Ref, local_dir: &str, w: &mut dyn Write) -> Result<CiResult> {
    let c = forgejo::Client::new()?;
    let pr = c.pr(&r.repo, r.number)?;
    let behind = c
        .behind(&r.repo, &pr.base.r#ref, &pr.head.sha)
        .map_or("?".to_string(), |n| n.to_string());
    let reviews = c.reviews(&r.repo, r.number)?;
    let mut decision = "NONE";
    let mut verdicts = Vec::new();
    for rv in &reviews {
        match rv.state.as_str() {
            "APPROVED" => decision = "APPROVED",
            "REQUEST_CHANGES" => decision = "CHANGES_REQUESTED",
            _ => {}
        }
        if rv.state != "PENDING" {
            verdicts.push(format!("{}={}", rv.user.login, rv.state));
        }
    }
    let requested: Vec<String> = pr
        .requested_reviewers
        .iter()
        .map(|u| u.login.clone())
        .collect();

    say!(w, "PR {r} — {}\n", pr.title);
    say!(w, "  {}\n", pr.html_url);
    say!(
        w,
        "  state={} draft={} review={decision} head={} ({} -> {}) behind={behind} mergeable={}\n",
        pr_state(&pr),
        is_draft(&pr),
        short(&pr.head.sha),
        pr.head.r#ref,
        pr.base.r#ref,
        mergeable(&pr)
    );
    if !verdicts.is_empty() {
        say!(w, "  reviews: {}\n", verdicts.join(", "));
    }
    if !requested.is_empty() {
        say!(w, "  review requested from: {}\n", requested.join(", "));
    }

    let (mut statuses, queue) = head_statuses(&c, &r.repo, &pr.head.sha)?;
    gostrings::slices::sort_func(&mut statuses, |a, b| a.context.cmp(&b.context));
    let (pending, failing, neutral) = tally(&statuses);
    let (mut scanners, mut scan_bad) = (0, 0);
    say!(
        w,
        "\nCHECKS ({}) on {}:\n",
        statuses.len(),
        short(&pr.head.sha)
    );
    for s in &statuses {
        let verdict = match s.status.as_str() {
            "warning" => "WARNING (non-blocking; read the check)".to_string(),
            ABANDONED => "NEVER RAN".to_string(),
            other => gostrings::strings::to_upper(other),
        };
        if scanner(&s.context) {
            scanners += 1;
            if s.status != "success" {
                scan_bad += 1;
            }
        }
        say!(w, "  {verdict:<12} {}\n", s.context);
    }
    if statuses.is_empty() {
        say!(w, "  none: no CI has reported on the head\n");
    }
    crate::logs::write_failures(&c, &r.repo, &statuses, w);
    if let Some(q) = &queue {
        say!(w, "  merge-queue: {}, {}\n", q.status, q.description);
    }
    if pr.state == "open" {
        set_lines(&c, &r.repo, &pr, w);
    }

    let mut review_comments = Vec::new();
    for rv in &reviews {
        for cm in c.review_comments(&r.repo, r.number, rv.id)? {
            review_comments.push(format!(
                "  {}  {}:{}  {}",
                cm.user.login,
                cm.path,
                cm.line,
                first_line(&cm.body)
            ));
        }
    }
    let conversation: Vec<String> = c
        .comments(&r.repo, r.number)?
        .iter()
        .map(|cm| format!("  {}  {}", cm.user.login, first_line(&cm.body)))
        .collect();
    say!(w, "\nREVIEW COMMENTS ({}):\n", review_comments.len());
    for l in last(&review_comments, 10) {
        say!(w, "{l}\n");
    }
    say!(w, "CONVERSATION ({}):\n", conversation.len());
    for l in last(&conversation, 5) {
        say!(w, "{l}\n");
    }

    let (s, mut d) = if pr.merged {
        (
            "merged".to_string(),
            format!("merged {}", clock(&pr.merged_at)),
        )
    } else if pr.state == "closed" {
        ("closed".into(), "closed without merge".into())
    } else if pending > 0 {
        ("CI running".into(), format!("{pending} check(s) pending"))
    } else if failing > 0 {
        ("CI failed".into(), format!("{failing} check(s) failed"))
    } else if conflicted(&pr) {
        ("conflict".into(), format!("rebase onto {}", pr.base.r#ref))
    } else if is_draft(&pr) {
        (
            "draft".into(),
            draft_detail(statuses.len() as i64).to_string(),
        )
    } else if decision == "CHANGES_REQUESTED" {
        ("changes req.".into(), "changes requested".into())
    } else if decision == "APPROVED" {
        ("APPROVED".into(), "approved".into())
    } else {
        ("awaiting".into(), "no review required".into())
    };
    if let Ok(n) = gostrings::strconv::atoi(&behind)
        && n > 0
        && pr.state == "open"
    {
        d = format!("{d} · {n} behind {}", pr.base.r#ref);
    }
    let mut read = FullRead {
        head: pr.head.sha.clone(),
        checks: forgejo_checks(&statuses),
        opened: unix(&pr.created),
        merged: unix(&pr.merged_at),
        stages: read_stages(&c, &r.repo, &pr, &statuses),
        ..Default::default()
    };
    if let Some(q) = &queue
        && q.status == "pending"
        && pr.state == "open"
    {
        // Where merge-queue has it ("2nd in line, behind #41: its title", linking #41); why
        // it stopped is the session's to hear from strip-owner, which reads whether that
        // still counts.
        d = format!("{d} · {}", q.description);
        read.queue = q.description.clone();
        read.ahead = q.target_url.clone();
    }
    note_read(r, &s, &d, &pr.title, &pr.html_url, &read);
    if pr.merged {
        say!(
            w,
            "\nmerged into {} as {}, {}\n",
            pr.base.r#ref,
            short(&pr.merge_commit_sha),
            clock(&pr.merged_at)
        );
    } else {
        ready_block(
            w,
            &pr.base.r#ref,
            &behind,
            &pr.head.r#ref,
            local_dir,
            statuses.len() as i64,
            failing,
            pending,
            neutral,
            scanners,
            scan_bad,
            &ReadyLines::default(),
        );
    }
    Ok(CiResult {
        open: pr.state == "open",
        failing,
        pending,
        ..Default::default()
    })
}

/// The ci source of a wait, on Forgejo.
pub(crate) struct ForgejoCI {
    pub c: forgejo::Client,
    pub r: Ref,
    pub base: String,
}

gojson::go_struct! {
    struct HasActions as "struct { HasActions bool \"json:\\\"has_actions\\\"\" }" {
        pub has_actions: bool = "has_actions" as "bool",
    }
}

impl ForgejoCI {
    pub(crate) fn mark(&self) -> Result<u64> {
        let mut m = strip_protocol::Mark::default();
        strip_protocol::call("mark", &self.r.repo, &mut m)?;
        if !m.listening {
            return Err(Error::new(
                "strip-owner isn't listening for Forgejo's events: no ntfy token on this PC",
            ));
        }
        Ok(m.seq)
    }

    /// Waits for Forgejo's next event on the repo. With no check running there may be no
    /// event to come (a late check, or a repo that runs none), so it looks again after
    /// POLL_EVERY; while one runs, its finishing is the event.
    pub(crate) fn pause(&self, mark: u64, busy: bool, deadline: std::time::Instant) -> Result<()> {
        let mut wait = deadline.saturating_duration_since(std::time::Instant::now());
        if !busy {
            wait = wait.min(crate::watch::poll_every());
        }
        let seconds = wait.as_secs() as i64 + 1;
        let req = strip_protocol::WaitRequest {
            repo: self.r.repo.clone(),
            seq: mark,
            seconds,
        };
        Ok(strip_protocol::call_for_discard(
            wait + Duration::from_secs(60),
            "wait",
            &req,
        )?)
    }

    pub(crate) fn poll(&mut self) -> Result<crate::watch::HeadChecks> {
        let pr = self.c.pr(&self.r.repo, self.r.number)?;
        self.base = pr.base.r#ref.clone();
        let (statuses, _) = head_statuses(&self.c, &self.r.repo, &pr.head.sha)?;
        let (pending, failing, neutral) = tally(&statuses);
        Ok(crate::watch::HeadChecks {
            sha: pr.head.sha,
            title: pr.title,
            url: pr.html_url,
            total: statuses.len() as i64,
            busy: pending > 0,
            counts: format!("pending={pending} failing={failing} warning={neutral}"),
            ..Default::default()
        })
    }

    /// Looks at the base as well as the head: Forgejo reads a PR's workflows from its head,
    /// so a head that dropped them runs nothing on a repo that does run CI.
    pub(crate) fn expects_ci(&self, sha: &str) -> Result<bool> {
        let repo: HasActions = self.c.get(&format!("/repos/{}", self.r.repo))?;
        if !repo.has_actions {
            return Ok(false);
        }
        for rf in [sha, self.base.as_str()] {
            let has = self.c.has_workflows(&self.r.repo, rf)?;
            if has {
                return Ok(true);
            }
        }
        Ok(false)
    }

    pub(crate) fn why_no_ci(&self, sha: &str) -> &'static str {
        if let Ok(false) = self.c.has_workflows(&self.r.repo, sha) {
            return "the head has no workflow files, and Forgejo reads a pull request's workflows from its head";
        }
        "a path filter may be why"
    }
}

/// How long land keeps asking. After a push to the base Forgejo rechecks every open PR
/// against it, seconds of work (AHT-22), and refuses a merge until that ends. No event tells
/// a client when it has, so the retry is the only route. Settable so tests needn't wait.
pub(crate) static LAND_TRIES: RwLock<u32> = RwLock::new(10);
pub(crate) static LAND_EVERY: RwLock<Duration> = RwLock::new(Duration::from_secs(3));

/// Squash-merges head and deletes the branch, and when it returns Ok both are done.
/// Forgejo refuses it while a required check hasn't passed.
pub fn land(c: &forgejo::Client, r: &Ref, head: &str) -> Result<()> {
    land_with(c, r, head, false)
}

/// land past required checks, whatever they say: pull-request merge, for "skip the checks"
/// (AHT-58, AGENT-237). Only an admin's token may.
pub fn force_land(c: &forgejo::Client, r: &Ref, head: &str) -> Result<()> {
    land_with(c, r, head, true)
}

fn land_with(c: &forgejo::Client, r: &Ref, head: &str, force: bool) -> Result<()> {
    let tries = *LAND_TRIES.read().unwrap_or_else(|e| e.into_inner());
    let mut tr = 1;
    loop {
        let err = match c.merge(&r.repo, r.number, head, force) {
            Ok(()) => return Ok(()),
            Err(e) => crate::Error::from(e),
        };
        if !err.is_forgejo(forgejo::Kind::TryLater) {
            return Err(err);
        }
        if tr == tries {
            return Err(err.then(format!(
                " after {tr} tries: the branch conflicts with its base, or Forgejo is still checking it"
            )));
        }
        std::thread::sleep(*LAND_EVERY.read().unwrap_or_else(|e| e.into_inner()));
        tr += 1;
    }
}

/// land, except that a refusal on a PR that has merged some other way is no failure: it
/// reports that as elsewhere. A refusal it can't read past stays the error.
pub(crate) fn land_or_merged(c: &forgejo::Client, r: &Ref, head: &str) -> Result<bool> {
    match land(c, r, head) {
        Ok(()) => Ok(false),
        Err(e) => {
            if let Ok(pr) = c.pr(&r.repo, r.number)
                && pr.merged
            {
                return Ok(true);
            }
            Err(e)
        }
    }
}

/// ready for Forgejo. With auto_merge, a PR into the default branch is handed over (hand),
/// as pull-request create hands one, so merge-queue lands it in its repo's order and
/// strip-owner follows it to delivered: merging it here left a release that only runs when
/// started unstarted (AHT-112). Handing over one already handed over asks merge-queue for a
/// fresh look at it (RLAHT-3). Otherwise (a stacked PR, or auto_merge off) it refuses
/// unpushed local commits, brings the branch up to date with its base, waits for CI, refuses
/// a failed check, drops the WIP prefix and, with auto_merge, lands the verified head. That
/// path ends on a read of the PR whatever the merge did, and a refused merge is its error
/// unless the PR merged some other way meanwhile.
pub(crate) fn forgejo_ready(r: &Ref, opt: &ReadyOptions, w: &mut dyn Write) -> Result<()> {
    let c = forgejo::Client::new()?;
    ready_on(&c, r, opt, w, &crate::land::hand_over)
}

pub(crate) fn ready_on(
    c: &forgejo::Client,
    r: &Ref,
    opt: &ReadyOptions,
    w: &mut dyn Write,
    hand: &dyn Fn(&Ref) -> Result<()>,
) -> Result<()> {
    let pr = c.pr(&r.repo, r.number)?;
    let def = crate::land::default_branch(c, &r.repo)?;
    let to_default = pr.base.r#ref == def;
    let state = pr_state(&pr);
    if state == "MERGED" && to_default {
        return Err(Error::new(format!(
            "{r} is MERGED: pull-request merge {} follows it to its release",
            pr.html_url
        )));
    } else if state != "OPEN" {
        return Err(Error::new(format!("{r} is {state}")));
    }
    if !opt.local_dir.is_empty() {
        check_local(&opt.local_dir, &pr.head.r#ref)?;
    }
    let act = |w: &mut dyn Write, what: &str, f: &mut dyn FnMut() -> Result<()>| -> Result<()> {
        if opt.dry_run {
            say!(w, "would {what}\n");
            return Ok(());
        }
        f()
    };
    let drop_wip = |w: &mut dyn Write, pr: &forgejo::Pr| -> Result<()> {
        if !is_draft(pr) {
            return Ok(());
        }
        let mut title = pr.title.clone();
        for p in WIP_PREFIXES {
            if gostrings::strings::to_upper(&title).starts_with(p) {
                title = gostrings::strings::trim_space(&title[p.len()..]).to_string();
            }
        }
        act(w, "drop the WIP prefix", &mut || {
            Ok(c.set_title(&r.repo, r.number, &title)?)
        })
    };
    if opt.auto_merge && to_default {
        drop_wip(w, &pr)?;
        act(w, "hand it to merge-queue", &mut || hand(r))
            .map_err(|e| e.wrap("not handed over, so nothing lands it: "))?;
        if !opt.dry_run {
            say!(
                w,
                "merge-queue lands this PR once CI passes, and strip-owner follows it to its release: nothing to wait for\n"
            );
            crate::land::say_handed_off(w);
        }
        return Ok(());
    }
    let behind = c.behind(&r.repo, &pr.base.r#ref, &pr.head.sha)?;
    if behind > 0 {
        act(
            w,
            &format!("update the branch from {}", pr.base.r#ref),
            &mut || update_branch(c, &r.repo, r.number, &pr.base.r#ref),
        )?;
        if !opt.dry_run {
            wait_for_head_to_move(r, &pr.head.sha);
        }
    }
    if !opt.dry_run
        && let Err(e) =
            crate::watch::watch(r, "", Duration::from_secs(30 * 60), &mut std::io::sink())
        && !e.is(Kind::NotGreen)
    {
        return Err(e);
    }
    let pr = c.pr(&r.repo, r.number)?;
    let (statuses, _) = head_statuses(c, &r.repo, &pr.head.sha)?;
    require_settled_forgejo_checks(&statuses)?;
    drop_wip(w, &pr)?;
    let mut landed: Option<Error> = None;
    let mut elsewhere = false;
    if opt.auto_merge {
        landed = act(
            w,
            "squash-merge the verified head and delete the branch",
            &mut || {
                elsewhere = land_or_merged(c, r, &pr.head.sha)?;
                Ok(())
            },
        )
        .err();
    }
    if let Err(e) = status(r, &opt.local_dir, w) {
        // Go's errors.Join: each error that isn't nil, a line apiece.
        return Err(match landed {
            Some(l) => Error::new(format!("{l}\n{e}")),
            None => e,
        });
    }
    if let Some(l) = landed {
        return Err(l.wrap("merge: "));
    }
    if opt.dry_run {
    } else if elsewhere {
        say!(
            w,
            "\nalready merged into {} while this waited: nothing left to run\n",
            pr.base.r#ref
        );
    } else if opt.auto_merge {
        say!(
            w,
            "\nlanded on {}, branch deleted: nothing left to run\n",
            pr.base.r#ref
        );
    } else {
        say!(w, "\nleft open: --no-auto-merge\n");
    }
    Ok(())
}

pub(crate) fn require_settled_forgejo_checks(statuses: &[forgejo::Status]) -> Result<()> {
    let (pending, failing, _) = tally(statuses);
    if statuses.is_empty() || pending > 0 || failing > 0 {
        return Err(Error::new(format!(
            "current head is not verified: checks={} pending={pending} failing={failing}; not marking ready or merging",
            statuses.len()
        )));
    }
    Ok(())
}

/// Starts a fork's branch of our changes on an upstream version, such as
/// nelsong6/forgejo-source's ours/v17.0.1: one commit per change, never a merge commit, which
/// the fork's CI refuses (FORGEJO-75).
const OURS_PREFIX: &str = "ours/";

/// Brings a pull request level with its base: the base merged in, except into an ours/
/// branch, whose commits are rebased onto it instead, as merge-queue does.
pub(crate) fn update_branch(c: &forgejo::Client, repo: &str, n: i64, base: &str) -> Result<()> {
    if base.starts_with(OURS_PREFIX) {
        return Ok(c.request(
            "POST",
            &format!("/repos/{repo}/pulls/{n}/update?style=rebase"),
            None,
        )?);
    }
    Ok(c.update_branch(repo, n)?)
}

/// One pass over a Forgejo PR: record a merge or close, bring a branch behind its base up
/// to date, flag a conflict. It reports whether the PR is still open.
pub(crate) fn forgejo_fresh(r: &Ref, w: &mut dyn Write, stamp: &dyn Fn() -> String) -> bool {
    let c = match forgejo::Client::new() {
        Ok(c) => c,
        Err(e) => {
            say!(w, "{} {r}: {e}, keeping\n", stamp());
            return true;
        }
    };
    let Ok(pr) = c.pr(&r.repo, r.number) else {
        say!(w, "{} {r}: could not read, keeping\n", stamp());
        return true;
    };
    match pr_state(&pr) {
        "MERGED" => {
            note(
                r,
                "merged",
                &format!("merged as {}", short(&pr.merge_commit_sha)),
                &pr.title,
                &pr.html_url,
            );
            say!(w, "{} {r} merged\n", stamp());
            return false;
        }
        "CLOSED" => {
            note(r, "closed", "closed without merge", &pr.title, &pr.html_url);
            say!(w, "{} {r} closed\n", stamp());
            return false;
        }
        _ => {}
    }
    if is_draft(&pr) {
        return true;
    }
    if conflicted(&pr) {
        say!(
            w,
            "{} {r} conflicts with {}: needs a rebase\n",
            stamp(),
            pr.base.r#ref
        );
        note(
            r,
            "conflict",
            &format!("rebase onto {}", pr.base.r#ref),
            &pr.title,
            &pr.html_url,
        );
        return true;
    }
    if let Ok(behind) = c.behind(&r.repo, &pr.base.r#ref, &pr.head.sha)
        && behind > 0
    {
        let repo: std::result::Result<crate::fresh::DefaultBranch, _> =
            c.get(&format!("/repos/{}", r.repo));
        if repo
            .as_ref()
            .map_or(true, |repo| pr.base.r#ref != repo.default_branch)
        {
            say!(
                w,
                "{} {r} behind {}, stacked: left alone\n",
                stamp(),
                pr.base.r#ref
            );
            return true;
        }
        say!(w, "{} {r} behind {}: updating\n", stamp(), pr.base.r#ref);
        if let Err(e) = update_branch(&c, &r.repo, r.number, &pr.base.r#ref) {
            eprintln!("{} {r}: {e}", stamp());
            return true;
        }
        say!(w, "{} {r} updated\n", stamp());
    }
    true
}

/// The set the PR is in (MQ-13, MQ-27), as anvil reads it: each member with its state, whether
/// it is in merge-queue's line, its head, what it depends on, the set's test as anvil writes it
/// on that head (merge-queue / group) and what merge-queue says of it; then each link anvil
/// doesn't follow. A PR of a repository without anvil-sets has no set: its open links are
/// listed as what Forgejo holds it on. Nothing for a PR with no links; a read that fails says
/// so in place of the section.
pub(crate) fn set_lines(c: &forgejo::Client, repo: &str, pr: &forgejo::Pr, w: &mut dyn Write) {
    if let Err(e) = write_set(c, repo, pr, w) {
        say!(w, "\nSET: not read: {e}\n");
    }
}

/// The set's test: the status anvil writes on every member's head (merge-queue's groupContext).
pub(crate) const SET_TEST_CONTEXT: &str = "merge-queue / group";

fn write_set(c: &forgejo::Client, repo: &str, pr: &forgejo::Pr, w: &mut dyn Write) -> Result<()> {
    if !c.sets_on(repo)? {
        let mut links = Vec::new();
        for (kind, word) in [("dependencies", "depends on"), ("blocks", "depended on by")] {
            let rel = if kind == "dependencies" {
                c.dependencies(repo, pr.number)?
            } else {
                c.blocks(repo, pr.number)?
            };
            for d in rel {
                if d.pull_request.is_some() && d.state == "open" {
                    links.push(format!("  {word} {}  {}", d.id(), d.title));
                }
            }
        }
        if !links.is_empty() {
            say!(
                w,
                "\nLINKS ({}), no set: {repo} lacks {}, so each lands alone, Forgejo holding a PR until what it depends on lands or closes:\n",
                links.len(),
                forgejo::SET_TOPIC
            );
            for l in links {
                say!(w, "{l}\n");
            }
        }
        return Ok(());
    }
    let (set, outside) = c.set(repo, pr)?;
    if let Some(set) = &set {
        let root = set.root();
        say!(
            w,
            "\nSET ({}), lands as one from its root {}; its test is {SET_TEST_CONTEXT} on every head:\n",
            set.members.len(),
            root.id()
        );
        let mut order = vec![root];
        order.extend(set.members.iter().filter(|m| m.id() != root.id()));
        for m in order {
            let on = if m.upstream.is_empty() {
                "root".to_string()
            } else {
                format!("on {}", m.upstream.join(", "))
            };
            let queued = m.pr.labels.iter().any(|l| forgejo::is_queue_label(&l.name));
            let line = if is_draft(&m.pr) {
                "draft, not in line"
            } else if queued {
                "in line"
            } else {
                "not handed over"
            };
            let statuses = c.statuses(&m.repo, &m.pr.head.sha)?;
            let test = statuses
                .iter()
                .find(|s| forgejo::is_queue_context(&s.context, SET_TEST_CONTEXT))
                .map_or("not run".to_string(), |s| {
                    gostrings::strings::to_upper(&s.status)
                });
            say!(
                w,
                "  {} ({on})  {}  head={}  {line}  set's test: {test}  {}\n",
                m.id(),
                pr_state(&m.pr),
                short(&m.pr.head.sha),
                m.pr.title
            );
            if let Some(q) = statuses
                .iter()
                .find(|s| forgejo::is_queue_context(&s.context, forgejo::QUEUE_CONTEXT))
            {
                say!(w, "      merge-queue: {}, {}\n", q.status, q.description);
            }
        }
    }
    if set.is_none() && !outside.is_empty() {
        say!(w, "\nSET: none\n");
    }
    for l in &outside {
        // anvil's words for the link (merge-queue setqueue.go's outsideLink.why): to a
        // repository without anvil-sets, or across a world's edge (MQ-31).
        say!(w, "  not in the set: {}\n", l.why());
    }
    Ok(())
}

#[cfg(test)]
pub(crate) fn write_set_for_test(
    c: &forgejo::Client,
    repo: &str,
    pr: &forgejo::Pr,
    w: &mut dyn Write,
) {
    set_lines(c, repo, pr, w)
}
