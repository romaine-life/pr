//! Handing a PR over to land (land.go): merge-queue's label on Forgejo, the strip's land
//! record, and owning or giving a PR.

use std::io::Write;
use std::sync::Mutex;

use strip_protocol::{GiveRequest, OwnRequest, code, new_notice};

use crate::forgejo_read::{is_draft, pr_state, split_queue};
use crate::fresh::refresh;
use crate::gh::{Ref, short};
use crate::gore::{path_base, say};
use crate::hold::show_hold;
use crate::note::{FullRead, Note, current_session, record};
use crate::{Error, Result};

/// The queue label's colour where hand makes it: a neutral grey, since it says nothing is
/// wrong.
const QUEUE_COLOR: &str = "#bfbfbf";

/// Gives a PR over to land, and to strip-owner to follow. On Forgejo merge-queue lands it
/// (RLMQ-1): hand puts the queue label on it, and strip-owner holds the session, wakes it
/// with what merge-queue says stopped the PR, and follows the merge to delivered. The caller
/// stops, told what landing does (HANDED_OFF). One already merged is followed to delivered.
/// A draft or a stacked PR stays the session's, and says so.
pub fn hand(r: &Ref) -> Result<()> {
    hand_over(r)?;
    let mut out = HAND_OUT.lock().unwrap_or_else(|e| e.into_inner());
    match out.as_mut() {
        Some(buf) => say_handed_off(buf),
        None => say_handed_off(&mut std::io::stdout()),
    }
    Ok(())
}

/// Where hand says HANDED_OFF: stdout, or a test's buffer.
static HAND_OUT: Mutex<Option<Vec<u8>>> = Mutex::new(None);

/// Sends what hand says to a buffer, as Go's tests replace handOut; `false` puts stdout
/// back. Returns what the buffer held.
pub fn set_hand_out(capture: bool) -> Vec<u8> {
    let mut out = HAND_OUT.lock().unwrap_or_else(|e| e.into_inner());
    let held = out.take().unwrap_or_default();
    if capture {
        *out = Some(Vec::new());
    }
    held
}

/// hand saying nothing, for a caller that says HANDED_OFF after its own words.
pub(crate) fn hand_over(r: &Ref) -> Result<()> {
    if !r.on_forgejo() {
        return crate::github_land::github_hand(r);
    }
    let c = forgejo::Client::new()?;
    hand_on(&c, r)
}

/// Tells a session what its PR's landing does; a shell has no session to wake.
pub(crate) fn say_handed_off(w: &mut dyn Write) {
    if !current_session().is_empty() {
        say!(w, "{HANDED_OFF}\n");
    }
}

pub(crate) fn hand_on(c: &forgejo::Client, r: &Ref) -> Result<()> {
    let p = c.pr(&r.repo, r.number)?;
    if is_draft(&p) {
        return Err(Error::new("a draft isn't landed"));
    }
    let def = default_branch(c, &r.repo)?;
    if p.base.r#ref != def {
        return Err(Error::new(format!(
            "stacked on {}, so it isn't landed",
            p.base.r#ref
        )));
    }
    if p.merged {
        // Merged outside the queue, as by pull-request merge: it is still followed to delivered.
        refresh(r, false)?;
    } else {
        if pr_state(&p) == "OPEN" {
            enqueue(c, r, &p).map_err(|e| e.wrap("not in merge-queue: "))?;
        }
        record(
            r,
            "CI running",
            "handed over",
            &p.title,
            &p.html_url,
            &FullRead::default(),
        )?;
    }
    let mut listening = false;
    strip_protocol::call(
        "land",
        &Note {
            host: r.host.clone(),
            repo: r.repo.clone(),
            number: r.number,
            session: current_session(),
            ..Default::default()
        },
        &mut listening,
    )?;
    if !listening {
        return Err(Error::new(
            "strip-owner isn't listening for Forgejo's events: no ntfy token on this PC",
        ));
    }
    let doing = if p.merged { "delivering" } else { "landing" };
    show_hold(&format!("{doing} {} #{}", path_base(&r.repo), r.number));
    Ok(())
}

/// Puts the queue label on p, making the label in the repo first where it has none. A PR
/// already carrying it that merge-queue stopped has it taken off and put back, which asks
/// merge-queue for a fresh look: how a refused merge fixed outside the PR, with no push,
/// gets landed (RLAHT-3). One already in line keeps its place, which is when the label was
/// last added.
fn enqueue(c: &forgejo::Client, r: &Ref, p: &forgejo::Pr) -> Result<()> {
    if let Some(l) = p.labels.iter().find(|l| forgejo::is_queue_label(&l.name)) {
        if queue_failure(c, r, p)?.is_none() {
            return Ok(());
        }
        c.remove_label(&r.repo, r.number, l.id)?;
        return Ok(c.add_label(&r.repo, r.number, l.id)?);
    }
    // The label is being renamed `anvil` (MQ-41): the repo's `anvil` label is used where it
    // has one, and anvil takes either.
    let labels = c.labels(&r.repo)?;
    let mut id = 0;
    for l in &labels {
        if l.name == forgejo::NEW_QUEUE_LABEL || (id == 0 && l.name == forgejo::QUEUE_LABEL) {
            id = l.id;
        }
    }
    if id == 0 {
        let l = c.create_label(
            &r.repo,
            forgejo::QUEUE_LABEL,
            QUEUE_COLOR,
            "merge-queue lands this pull request (RLMQ-1)",
        )?;
        id = l.id;
    }
    Ok(c.add_label(&r.repo, r.number, id)?)
}

/// merge-queue's failure on p's head while it counts: written at or after the latest
/// addition of the queue label, as merge-queue reads it. None for none.
fn queue_failure(c: &forgejo::Client, r: &Ref, p: &forgejo::Pr) -> Result<Option<forgejo::Status>> {
    let statuses = c.statuses(&r.repo, &p.head.sha)?;
    let (_, own) = split_queue(statuses);
    let Some(own) = own.filter(|o| o.status == "failure") else {
        return Ok(None);
    };
    let events = c.timeline(&r.repo, r.number)?;
    let mut added = forgejo::unix(&p.created);
    for e in &events {
        if e.r#type == "label"
            && e.body == "1"
            && e.label
                .as_ref()
                .is_some_and(|l| forgejo::is_queue_label(&l.name))
        {
            added = added.max(forgejo::unix(&e.created));
        }
    }
    if forgejo::unix(&own.created) < added {
        return Ok(None);
    }
    Ok(Some(own))
}

/// One look at a Forgejo PR handed over: what merge-queue says stopped it, for its session
/// to fix, with the head it was found on, so a push past that head makes it moot. Nothing
/// while it is in line, landed or closed. Nelson reads it in the window as much as Claude
/// does, so it is a notice of what happened and what lands the PR. Answers (problem, head).
pub fn queue_problem(c: &forgejo::Client, r: &Ref) -> Result<(String, String)> {
    queue_stop(c, r).map(|s| (s.problem, s.head))
}

/// How anvil words a set member's stop when the set's test failed: the set is tested once, by
/// its root, and every member is judged by that test (merge-queue's ciPrefix + groupContext),
/// so every member stops for it at once.
pub const SET_TEST_FAILED: &str = "CI failed: merge-queue / group";

/// Whether a stop is the set's test failing, in merge-queue's words or anvil's after the
/// rename (MQ-41).
pub(crate) fn set_test_failed(description: &str) -> bool {
    description
        .strip_prefix("CI failed: ")
        .is_some_and(|c| forgejo::is_queue_context(c, "merge-queue / group"))
}

/// What merge-queue says stopped a Forgejo PR (queue_problem's problem and head) and, when
/// that is its set's test failing, the set (MQ-27): every member, the root first, then by
/// repository. The same failure stops every member at once, so whoever follows them tells it
/// once for the set, not once per member.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Stop {
    pub problem: String,
    pub head: String,
    pub set: Vec<Ref>,
}

/// queue_problem with the set its failure is, when it is the set's test.
pub fn queue_stop(c: &forgejo::Client, r: &Ref) -> Result<Stop> {
    let p = c.pr(&r.repo, r.number)?;
    if pr_state(&p) != "OPEN" {
        return Ok(Stop::default());
    }
    let Some(stopped) = queue_failure(c, r, &p)? else {
        return Ok(Stop::default());
    };
    if set_test_failed(&stopped.description)
        && let (Some(set), _) = c.set(&r.repo, &p)?
    {
        return Ok(set_stop(&set, &stopped));
    }
    let n = new_notice("Merge stopped", &p.title, &p.html_url)
        .text("commit", &short(&p.head.sha))
        .text("merge-queue", &stopped.description)
        .row(
            "waiting for",
            &format!(
                "CI passing on a newer push, or {} after a fix made outside the PR",
                code("pull-request ready")
            ),
        );
    Ok(Stop {
        problem: n.to_string(),
        head: p.head.sha,
        set: Vec::new(),
    })
}

/// The stop of a set whose test failed, the same whichever member it is read from: one notice
/// naming every member at its head, found on the root's head, where the set's test runs.
pub(crate) fn set_stop(set: &forgejo::Set, stopped: &forgejo::Status) -> Stop {
    let root = set.root();
    let mut order = vec![root];
    order.extend(set.members.iter().filter(|m| m.id() != root.id()));
    let mut n = new_notice("Set stopped", &root.pr.title, &root.pr.html_url)
        .text("merge-queue", &stopped.description);
    for m in &order {
        n = n.text(
            &m.id(),
            &format!("{} {}", short(&m.pr.head.sha), m.pr.title),
        );
    }
    let n = n.row(
        "waiting for",
        &format!(
            "the set's test passing on a newer push of any of its pull requests, or {} on {} after a fix made outside them",
            code("pull-request ready"),
            root.id()
        ),
    );
    Stop {
        problem: n.to_string(),
        head: root.pr.head.sha.clone(),
        set: order
            .iter()
            .map(|m| Ref {
                repo: m.repo.clone(),
                number: m.pr.number,
                host: forgejo::HOST.to_string(),
            })
            .collect(),
    }
}

gojson::go_struct! {
    struct RepoDefault as r#"struct { DefaultBranch string "json:\"default_branch\"" }"# {
        pub default_branch: String = "default_branch" as "string",
    }
}

pub(crate) fn default_branch(c: &forgejo::Client, repo: &str) -> Result<String> {
    let r: RepoDefault = c.get(&format!("/repos/{repo}"))?;
    Ok(r.default_branch)
}

/// Makes this session the owner of a PR it opened and left open (pull-request create
/// --hold), so it hears what stops the PR landing whoever hands it over. A PR someone owns
/// stays theirs.
pub fn own(r: &Ref) -> Result<()> {
    refresh(r, false)?;
    Ok(strip_protocol::call_discard(
        "own",
        &OwnRequest {
            note: Note {
                host: r.host.clone(),
                repo: r.repo.clone(),
                number: r.number,
                ..Default::default()
            },
            session: current_session(),
        },
    )?)
}

/// Hands this session's PR to session to, or with to "" frees it for the next session to
/// hand it over. Only the owner can give a PR.
pub fn give(r: &Ref, to: &str) -> Result<()> {
    Ok(strip_protocol::call_discard(
        "give",
        &GiveRequest {
            note: Note {
                host: r.host.clone(),
                repo: r.repo.clone(),
                number: r.number,
                ..Default::default()
            },
            from: current_session(),
            to: to.to_string(),
        },
    )?)
}

/// What a session reads once its PR is handed over (AGT-83): a clean landing closes the
/// work package and wakes nobody, so the session's notes go on it now and, where the
/// release finishing means the work is done, it ends quietly. A session with more to do
/// afterwards chooses to continue itself (ATC-295), naming the PR, so a continue never
/// outlives what it was for (SES-465).
pub const HANDED_OFF: &str = "strip-owner wakes this session only for what stops the PR landing or delivering, or if it closes without landing. \
A clean landing doesn't wake it: strip-owner comments the release record on the work package the PR links and closes it once none of its PRs is in flight, \
so put this session's notes on the work package now, and where the release finishing means the work is done, end quietly. \
If this session has more to do once this PR lands, run `strip-owner continue <PR URL>` naming it: it is woken once every PR it named has landed, with their release records, and the work package stays open; a PR it didn't name lands without waking it.";

/// What strip-owner give says of the PR's landing for the session given it.
pub const GIVEN_LANDING: &str = "a clean landing doesn't wake it: strip-owner comments the release record on the work package the PR links and closes it once none of its PRs is in flight, \
unless that session continues on it (strip-owner continue <PR URL>); a continue the giver chose doesn't go with the PR.";
