//! A commit handed over (commit.go). A commit made straight to a Forgejo repo's default
//! branch, with no PR before it, is handed over like a merged PR (AGT-55): an at menu edit,
//! which fzt-frontend commits to romaine-life/at main. strip-owner follows it from the run on
//! the commit to delivered, holds the session meanwhile, and wakes it with what stops it,
//! with the same posts a PR gets; delivered, it wakes nobody and its window is alerted
//! (AGT-83). Its record has no number; its merge commit is the commit.

use crate::checks::merge_stages;
use crate::gh::short;
use crate::gore::{cut, now_unix, path_base, re, submatch, trim, unix};
use crate::hold::show_hold;
use crate::note::{Note, Stages, current_session};
use crate::world::session_pane;
use crate::{Error, Result};

/// Gives repo's commit sha over to strip-owner to follow to delivered. The caller stops.
pub fn hand_commit(repo: &str, sha: &str) -> Result<()> {
    let c = forgejo::Client::new()?;
    let mut n = read_commit(&c, repo, sha)?;
    n.updated = now_unix();
    n.session = current_session();
    n.pane = session_pane(&n.session);
    strip_protocol::call_discard("note", &n)?;
    let mut listening = false;
    let land = Note {
        host: n.host.clone(),
        repo: n.repo.clone(),
        merge: n.merge.clone(),
        session: n.session.clone(),
        ..Default::default()
    };
    strip_protocol::call("land", &land, &mut listening)?;
    if !listening {
        return Err(Error::new(
            "strip-owner isn't listening for Forgejo's events: no ntfy token on this PC",
        ));
    }
    show_hold(&format!("delivering {} {}", path_base(repo), short(sha)));
    Ok(())
}

/// Reads a commit handed over again for the strip: the run on it.
pub fn refresh_commit(n: &Note) -> Result<()> {
    let c = forgejo::Client::new()?;
    let mut read = read_commit(&c, &n.repo, &n.merge)?;
    read.updated = now_unix();
    Ok(strip_protocol::call_discard("note", &read)?)
}

/// A commit's record: merged when it was committed, titled by its subject, with the run on
/// it as its release.
pub(crate) fn read_commit(c: &forgejo::Client, repo: &str, sha: &str) -> Result<Note> {
    let info = c.commit_of(repo, sha)?;
    if info.sha.is_empty() {
        return Err(Error::new(format!("{repo} has no commit {sha}")));
    }
    let committed = unix(&info.commit.committer.date);
    let title = cut(&trim(&info.commit.message), "\n").0.to_string();
    let st = merge_stages(c, repo, &info.sha, committed, Stages::default());
    Ok(Note {
        host: forgejo::HOST.to_string(),
        repo: repo.to_string(),
        title,
        url: info.html_url.clone(),
        state: "merged".into(),
        detail: format!("committed as {}", short(&info.sha)),
        head: info.sha.clone(),
        merged: committed,
        merge: st.merge,
        release: st.release,
        release_started: st.release_started,
        released: st.released,
        release_run: st.release_run,
        ..Default::default()
    })
}

fn commit_url() -> &'static regex::Regex {
    re!(&format!(
        r"^https://{}/([^/]+/[^/]+)/commit/([0-9a-f]{{40}})$",
        regex::escape(forgejo::HOST)
    ))
}

/// Reads a commit handed over from its page, the first argument: a record that names it,
/// with no number.
pub fn parse_commit(args: &[String]) -> Option<Note> {
    let first = args.first()?;
    let m = submatch(commit_url(), first)?;
    Some(Note {
        host: forgejo::HOST.to_string(),
        repo: m[1].clone(),
        merge: m[2].clone(),
        url: first.clone(),
        ..Default::default()
    })
}
