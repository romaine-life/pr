//! The review queue is nudge's (queue.go): a hand-over that still needs an approval is put
//! there for whoever reviews, through the nudge command, unless it already is.

use std::io::Write;
use std::process::Command;

use crate::gh::{Ref, gh_json};
use crate::gore::{say, text};
use crate::status::first_of;
use crate::{Error, Result};

/// How a hand-over is queued: tag is +stamp or +thorough, reviewer a nudge user it is for
/// (anyone when empty), and note what they read, the PR's title when empty.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct QueueOptions {
    pub tag: String,
    pub reviewer: String,
    pub note: String,
}

gojson::go_struct! {
    struct ReviewView as "struct { ReviewDecision string \"json:\\\"reviewDecision\\\"\"; IsDraft bool \"json:\\\"isDraft\\\"\"; Title string; URL string }" {
        pub review_decision: String = "reviewDecision" as "string",
        pub is_draft: bool = "isDraft" as "bool",
        pub title: String = "Title" as "string",
        pub url: String = "URL" as "string",
    }
}

/// Go's exec.LookPath for a program on PATH.
pub(crate) fn look_path(name: &str) -> bool {
    let exts: Vec<String> = if cfg!(windows) {
        std::env::var("PATHEXT")
            .unwrap_or_else(|_| ".COM;.EXE;.BAT;.CMD".into())
            .split(';')
            .map(|e| e.to_lowercase())
            .collect()
    } else {
        vec![String::new()]
    };
    let path = std::env::var_os("PATH").unwrap_or_default();
    std::env::split_paths(&path).any(|dir| {
        exts.iter().any(|ext| {
            let f = dir.join(format!("{name}{ext}"));
            f.is_file()
        })
    })
}

pub(crate) fn queue_for_review(
    r: &Ref,
    opt: &QueueOptions,
    dry_run: bool,
    w: &mut dyn Write,
) -> Result<()> {
    let v: ReviewView = gh_json(&[
        "pr",
        "view",
        &r.n(),
        "--repo",
        &r.repo,
        "--json",
        "reviewDecision,isDraft,title,url",
    ])?;
    if v.review_decision != "REVIEW_REQUIRED" || v.is_draft {
        return Ok(());
    }
    if !look_path("nudge") {
        return Err(Error::new("nudge isn't installed"));
    }
    if let Ok(o) = Command::new("nudge")
        .arg("prs")
        .stderr(std::process::Stdio::null())
        .output()
        && o.status.success()
        && text(&o.stdout).contains(&format!("{} ", v.url))
    {
        say!(w, "nudge: already queued\n");
        return Ok(());
    }
    // nudge reads a # in the note as a PR ref.
    let note = first_of(&[&opt.note, &v.title]).replace('#', "");
    let mut args: Vec<String> = vec!["pr".into(), "add".into()];
    if !opt.tag.is_empty() {
        args.push(opt.tag.clone());
    }
    if !opt.reviewer.is_empty() {
        args.push(format!(
            "@{}",
            opt.reviewer.strip_prefix('@').unwrap_or(&opt.reviewer)
        ));
    }
    args.push(r.to_string());
    args.push(note);
    if dry_run {
        say!(w, "would run: nudge {}\n", args.join(" "));
        return Ok(());
    }
    let out = Command::new("nudge").args(&args).output();
    match out {
        Ok(o) => {
            let _ = w.write_all(&o.stdout);
            let _ = w.write_all(&o.stderr);
            if !o.status.success() {
                return Err(Error::new(format!(
                    "nudge pr add: {}",
                    crate::gh::exit_text(&o.status)
                )));
            }
            Ok(())
        }
        Err(e) => Err(Error::new(format!(
            "nudge pr add: {}",
            crate::gh::exec_error(&e).replace("\"gh\"", "\"nudge\"")
        ))),
    }
}
