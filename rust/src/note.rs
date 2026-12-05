//! One PR's row in the strip, held by strip-owner (note.go).

use strip_protocol::Check;

use crate::Result;
use crate::gh::{Ref, gh_json};
use crate::gore::{now_unix, re};
use crate::world::session_pane;

/// One PR's row in the strip, held by strip-owner.
pub type Note = strip_protocol::Note;

#[allow(dead_code)]
pub(crate) fn session_name(s: &str) -> bool {
    re!(r"^[A-Za-z0-9_-]{1,128}$").is_match(s)
}

/// What makes a tool's record link to a session (its pane is read only with one). A
/// process that isn't one, whatever it inherited, clears them before it reads a PR.
pub const IDENTITIES: [&str; 3] = [
    "CODEX_THREAD_ID",
    "CODEX_SESSION_ID",
    "CLAUDE_CODE_SESSION_ID",
];

/// This process's conversation, Codex's identity before a Claude id inherited by its
/// long-lived host.
pub fn current_session() -> String {
    for key in [
        "CODEX_THREAD_ID",
        "CODEX_SESSION_ID",
        "CLAUDE_CODE_SESSION_ID",
    ] {
        if let Ok(v) = std::env::var(key)
            && !v.is_empty()
        {
            return v;
        }
    }
    String::new()
}

/// Which agent current_session's conversation is: codex or claude.
pub fn current_agent() -> &'static str {
    let set = |k: &str| std::env::var(k).is_ok_and(|v| !v.is_empty());
    if set("CODEX_THREAD_ID") || set("CODEX_SESSION_ID") {
        return "codex";
    }
    "claude"
}

/// Records the state for the strip. Title and URL come from gh when not given. A tool's
/// answer doesn't depend on the strip, so a failure here is said, not returned.
pub(crate) fn note(r: &Ref, state: &str, detail: &str, title: &str, url: &str) {
    note_read(r, state, detail, title, url, &FullRead::default());
}

/// What only a read of the whole PR knows.
#[derive(Clone, Debug, Default)]
pub(crate) struct FullRead {
    pub head: String,
    pub checks: Vec<Check>,
    pub opened: i64,
    pub merged: i64,
    pub stages: Stages,
    /// merge-queue's place for a PR waiting in line, and the PR it links.
    pub queue: String,
    pub ahead: String,
}

/// The head's CI run and, once merged, the release run on the merge commit.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct Stages {
    pub ci_started: i64,
    pub ci_finished: i64,
    pub merge: String,
    pub release: String,
    pub release_started: i64,
    pub released: i64,
    pub release_run: String,
}

/// note from a read of the whole PR, which replaces its checks and times.
pub(crate) fn note_read(
    r: &Ref,
    state: &str,
    detail: &str,
    title: &str,
    url: &str,
    read: &FullRead,
) {
    if let Err(e) = record(r, state, detail, title, url, read) {
        eprintln!("the strip didn't get {r}: {e}");
    }
}

gojson::go_struct! {
    struct TitleURL as "struct { Title string; URL string }" {
        pub title: String = "Title" as "string",
        pub url: String = "URL" as "string",
    }
}

pub(crate) fn record(
    r: &Ref,
    state: &str,
    detail: &str,
    title: &str,
    url: &str,
    read: &FullRead,
) -> Result<()> {
    let (mut title, mut url) = (title.to_string(), url.to_string());
    if (title.is_empty() || url.is_empty()) && r.on_forgejo() {
        let c = forgejo::Client::new()?;
        let p = c.pr(&r.repo, r.number)?;
        title = p.title;
        url = p.html_url;
    }
    if title.is_empty() || url.is_empty() {
        let v: TitleURL = gh_json(&[
            "pr",
            "view",
            &r.n(),
            "--repo",
            &r.repo,
            "--json",
            "url,title",
        ])?;
        title = v.title;
        url = v.url;
    }
    let session = current_session();
    let n = Note {
        host: r.host.clone(),
        repo: r.repo.clone(),
        number: r.number,
        title,
        url,
        state: state.to_string(),
        detail: detail.to_string(),
        updated: now_unix(),
        pane: session_pane(&session),
        session,
        head: read.head.clone(),
        checks: read.checks.clone(),
        opened: read.opened,
        merged: read.merged,
        ci_started: read.stages.ci_started,
        ci_finished: read.stages.ci_finished,
        merge: read.stages.merge.clone(),
        release: read.stages.release.clone(),
        release_started: read.stages.release_started,
        released: read.stages.released,
        release_run: read.stages.release_run.clone(),
        queue: read.queue.clone(),
        ahead: read.ahead.clone(),
        ..Default::default()
    };
    Ok(strip_protocol::call_discard("note", &n)?)
}

/// Tells the owner something the strip shows changed outside the records, such as a pane
/// starting a conversation.
pub fn changed() -> Result<()> {
    Ok(strip_protocol::call_discard(
        "changed",
        &serde_json::Value::Null,
    )?)
}
