//! One fixed read of a PR (status.go).

use std::io::Write;
use std::process::Command;

use crate::Result;
use crate::gh::Ref;
use crate::gore::{re, say, text, trim};

/// A check whose name says it scans counts as a scanner: home repos run no Wiz or security
/// gate, and with none on the head the ready block says so rather than calling scans clean.
pub(crate) fn scanner(name: &str) -> bool {
    re!(r"(?i)scan|security|codeql|wiz|trivy|semgrep|gitleaks|snyk|dependency-review")
        .is_match(name)
}

pub(crate) fn bot_reviewer(login: &str) -> bool {
    re!(r"\[bot\]$|copilot").is_match(login)
}

gojson::go_struct! {
    pub(crate) struct User as "pr.user" {
        pub login: String = "login" as "string",
        pub r#type: String = "type" as "string",
    }
}

/// Prints one fixed read of the PR, in order: header, who must still approve, every check's
/// newest run on the head with its real conclusion (a NEUTRAL check is non-blocking
/// findings, never "skipped"), commit statuses, the scanners' findings and the plans a PR's
/// comments carry (github.rs), reviews and comments, and the ready block. It records the
/// state it decided for the strip. local_dir, when given, is a checkout whose unpushed
/// commits the ready block counts.
pub fn status(r: &Ref, local_dir: &str, w: &mut dyn Write) -> Result<()> {
    read(r, local_dir, true, w).map(|_| ())
}

/// What a read found, so the verdicts on it agree with the ready block.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct CiResult {
    pub open: bool,
    pub failing: i64,
    pub pending: i64,
    /// The failing checks' names, on GitHub.
    pub failed: Vec<String>,
    pub checks: i64,
    /// Wiz findings with no disposition, by comment id.
    pub open_findings: Vec<i64>,
    /// The newest plan's link.
    pub plan: String,
}

/// Status, with what it found. lookup sends a Wiz finding with no disposition to Linear;
/// strip-owner's own reads leave it off, so a held PR doesn't ask every tick.
pub(crate) fn read(r: &Ref, local_dir: &str, lookup: bool, w: &mut dyn Write) -> Result<CiResult> {
    if r.on_forgejo() {
        return crate::forgejo_read::forgejo_read(r, local_dir, w);
    }
    crate::github::github_read(r, local_dir, lookup, w)
}

pub(crate) fn draft_detail(checks: i64) -> &'static str {
    if checks == 0 {
        return "no checks, still draft";
    }
    "checks green, still draft"
}

/// The ready block's lines a host or a repo's CI decides: on GitHub, the security line
/// where the org's scanners run, and the required reviews where the base has a pull request
/// rule. "" keeps the generic security line and leaves reviews out.
#[derive(Clone, Debug, Default)]
pub(crate) struct ReadyLines {
    pub security: String,
    pub reviews: String,
}

/// Prints the ready block every PR status ends with. No check at all is not a pass.
#[allow(clippy::too_many_arguments)]
pub(crate) fn ready_block(
    w: &mut dyn Write,
    base: &str,
    behind: &str,
    head: &str,
    local_dir: &str,
    checks: i64,
    failing: i64,
    pending: i64,
    neutral: i64,
    scanners: i64,
    scan_bad: i64,
    more: &ReadyLines,
) {
    let mut local_line = "unchecked   # pass --local <checkout>".to_string();
    if !local_dir.is_empty() {
        let out = Command::new("git")
            .args([
                "-C",
                local_dir,
                "rev-list",
                "--count",
                &format!("origin/{head}..HEAD"),
            ])
            .stderr(std::process::Stdio::null())
            .output();
        local_line = match out {
            Ok(o) if o.status.success() => {
                let ahead = trim(&text(&o.stdout));
                format!(
                    "{}   # {ahead} local commit(s) not on origin/{head}",
                    ahead == "0"
                )
            }
            _ => format!("unchecked   # no origin/{head} in {local_dir}"),
        };
    }
    let mut scan_line = "n/a   # no security scanner ran on this head".to_string();
    if scanners > 0 {
        scan_line = format!(
            "{}   # {scanners} scanner check(s), {scan_bad} not passing",
            scan_bad == 0
        );
    }
    if !more.security.is_empty() {
        scan_line = more.security.clone();
    }
    let mut ci_line = format!(
        "{}   # failing={failing} pending={pending} neutral={neutral}",
        failing == 0 && pending == 0
    );
    if checks == 0 {
        ci_line = "n/a   # no check reported on this head".to_string();
    }
    say!(w, "\n```yaml\n");
    say!(
        w,
        "up to date with {base}: {}   # behind_by={behind}\n",
        behind == "0"
    );
    say!(w, "all CI passes: {ci_line}\n");
    say!(w, "no local commits absent from remote: {local_line}\n");
    say!(w, "security scans clean: {scan_line}\n");
    if !more.reviews.is_empty() {
        say!(w, "required reviews in: {}\n", more.reviews);
    }
    say!(w, "```\n");
}

pub(crate) fn first_of<'a>(values: &[&'a str]) -> &'a str {
    values.iter().find(|v| !v.is_empty()).copied().unwrap_or("")
}

/// A comment's first line, cut to 100 characters.
pub(crate) fn first_line(body: &str) -> String {
    let line = body.split('\n').next().unwrap_or("");
    let chars: Vec<char> = line.chars().collect();
    if chars.len() > 100 {
        return chars[..100].iter().collect();
    }
    line.to_string()
}

pub(crate) fn last<T: Clone>(lines: &[T], n: usize) -> Vec<T> {
    if lines.len() > n {
        return lines[lines.len() - n..].to_vec();
    }
    lines.to_vec()
}

/// A GitHub timestamp as local HH:MM.
pub(crate) fn clock(stamp: &str) -> String {
    match gotime::parse(gotime::RFC3339, stamp) {
        Ok(t) => t.local().format("15:04"),
        Err(_) => stamp.to_string(),
    }
}
