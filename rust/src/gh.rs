//! gh, the PR's name (Ref), and the reads every tool shares (gh.go).

use std::fmt;
use std::process::Command;
use std::sync::{Arc, RwLock};

use crate::gore::{cut, re, submatch};
use crate::{Error, Result};

/// What runs gh: `gh_as` as the account that reads the repo, or a test's stand-in.
type Runner = Arc<dyn Fn(&[String]) -> Result<Vec<u8>> + Send + Sync>;

static RUN: RwLock<Option<Runner>> = RwLock::new(None);

/// Go's package variable `run`: runs gh and returns its output. Tests stand in for it with
/// [`set_run`].
pub(crate) fn run(args: &[String]) -> Result<Vec<u8>> {
    let stand_in = RUN.read().unwrap_or_else(|e| e.into_inner()).clone();
    match stand_in {
        Some(f) => f(args),
        None => gh_as(&account_for(&arg_owner(args)), args),
    }
}

/// Stands in for gh, as Go's tests set `run`; `None` puts gh back.
pub fn set_run(f: Option<Runner>) {
    *RUN.write().unwrap_or_else(|e| e.into_inner()) = f;
}

/// `run` over string slices.
pub(crate) fn runs(args: &[&str]) -> Result<Vec<u8>> {
    run(&args.iter().map(|s| s.to_string()).collect::<Vec<_>>())
}

/// Maps a GitHub owner to the signed-in gh account that reads its repos, as owner=account
/// pairs separated by commas, on a machine whose active account can't see them all (the work
/// Mac: romaine-life=nelsong6). An absolute path in place of the account is a gh config
/// directory whose active account reads them, for an account kept out of the default one
/// (the work Mac's EMU account). Unset, gh runs as the active account.
const ACCOUNTS_ENV: &str = "PR_GH_ACCOUNTS";

pub(crate) fn account_for(owner: &str) -> String {
    let env = std::env::var(ACCOUNTS_ENV).unwrap_or_default();
    for pair in env.split(',') {
        let (o, account, _) = cut(gostrings::strings::trim_space(pair), "=");
        if !owner.is_empty() && o == owner && (valid_name(account) || gopath::is_abs(account)) {
            return account.to_string();
        }
    }
    String::new()
}

/// Runs gh as user, a gh config directory's active account when user is a path, or the
/// active account when user is "".
pub(crate) fn gh_as(user: &str, args: &[String]) -> Result<Vec<u8>> {
    let mut cmd = Command::new("gh");
    cmd.args(args);
    if gopath::is_abs(user) {
        cmd.env("GH_CONFIG_DIR", user).env("GH_TOKEN", "");
    } else if !user.is_empty() {
        let token = Command::new("gh")
            .args(["auth", "token", "-u", user])
            .stderr(std::process::Stdio::null())
            .output()
            .map_err(|e| Error::new(format!("gh auth token -u {user}: {}", exec_error(&e))))
            .and_then(|o| {
                if o.status.success() {
                    Ok(o.stdout)
                } else {
                    Err(Error::new(format!(
                        "gh auth token -u {user}: {}",
                        exit_text(&o.status)
                    )))
                }
            })?;
        cmd.env(
            "GH_TOKEN",
            gostrings::strings::trim_space(&String::from_utf8_lossy(&token)),
        );
    }
    let out = cmd.output();
    let fail = |msg: String| Error::new(format!("gh {}: {msg}", args.join(" ")));
    match out {
        Err(e) => Err(fail(exec_error(&e))),
        Ok(o) if !o.status.success() => {
            let msg =
                gostrings::strings::trim_space(&String::from_utf8_lossy(&o.stderr)).to_string();
            Err(fail(if msg.is_empty() {
                exit_text(&o.status)
            } else {
                msg
            }))
        }
        Ok(o) => Ok(o.stdout),
    }
}

/// Go's `*exec.ExitError` text: "exit status N".
pub(crate) fn exit_text(status: &std::process::ExitStatus) -> String {
    match status.code() {
        Some(c) => format!("exit status {}", c as u32 as i64 as i32),
        None => status.to_string(),
    }
}

/// Go's error for a program that couldn't start: exec's `exec: "gh": executable file not
/// found in %PATH%`, or the start's own error.
pub(crate) fn exec_error(e: &std::io::Error) -> String {
    if e.kind() == std::io::ErrorKind::NotFound {
        let path = if cfg!(windows) { "%PATH%" } else { "$PATH" };
        return format!("exec: \"gh\": executable file not found in {path}");
    }
    goos::text(e)
}

/// The repo owner a gh command line names: --repo's, or an API path's.
pub(crate) fn arg_owner(args: &[String]) -> String {
    for (i, a) in args.iter().enumerate() {
        if a == "--repo" && i + 1 < args.len() {
            return cut(&args[i + 1], "/").0.to_string();
        }
        for prefix in ["repos/", "orgs/", "/repos/", "/orgs/"] {
            if let Some(rest) = a.strip_prefix(prefix) {
                return cut(rest, "/").0.to_string();
            }
        }
    }
    String::new()
}

/// Decodes gh's output into a `T`, as Go's json.Unmarshal.
pub(crate) fn gh_json<T: gojson::Decode + Default + Send>(args: &[&str]) -> Result<T> {
    let out = runs(args)?;
    Ok(gojson::unmarshal(&out)?)
}

/// Decodes gh's output over `t`, as Go's json.Unmarshal into a value already holding an
/// earlier answer: a field the new answer lacks keeps its value.
pub(crate) fn gh_json_into<T: gojson::Decode + Send>(t: &mut T, args: &[&str]) -> Result<()> {
    let out = runs(args)?;
    Ok(gojson::unmarshal_into(&out, t)?)
}

/// Decodes every page `gh api --paginate` prints (one JSON value per page) and hands each
/// to add.
pub(crate) fn gh_pages<T: gojson::Decode + Default + Send>(
    mut add: impl FnMut(T),
    args: &[&str],
) -> Result<()> {
    let mut all = vec!["api".to_string(), "--paginate".to_string()];
    all.extend(args.iter().map(|s| s.to_string()));
    let out = run(&all)?;
    let mut rest = &out[..];
    loop {
        let skip = rest
            .iter()
            .take_while(|b| matches!(b, b' ' | b'\t' | b'\r' | b'\n'))
            .count();
        rest = &rest[skip..];
        if rest.is_empty() {
            return Ok(());
        }
        let end = value_end(rest);
        let page: T = gojson::decode_first(&rest[..end], None)?;
        add(page);
        rest = &rest[end..];
    }
}

/// Where the JSON value at the front of b ends: after its closing bracket or quote, or
/// after a scalar's last character. Malformed text ends at its end, where the decode then
/// says what is wrong with it, as Go's decoder does.
fn value_end(b: &[u8]) -> usize {
    let mut depth = 0usize;
    let mut in_str = false;
    let mut esc = false;
    for (i, &c) in b.iter().enumerate() {
        if in_str {
            if esc {
                esc = false;
            } else if c == b'\\' {
                esc = true;
            } else if c == b'"' {
                in_str = false;
                if depth == 0 {
                    return i + 1;
                }
            }
            continue;
        }
        match c {
            b'"' => in_str = true,
            b'[' | b'{' => depth += 1,
            b']' | b'}' => {
                depth = depth.saturating_sub(1);
                if depth == 0 {
                    return i + 1;
                }
            }
            b' ' | b'\t' | b'\r' | b'\n' if depth == 0 => return i,
            _ => {}
        }
    }
    b.len()
}

/// Names one pull request: on GitHub, or on the home Forgejo when host is forgejo::HOST.
#[derive(Clone, Debug, Default, PartialEq, Eq, Hash)]
pub struct Ref {
    /// owner/repo
    pub repo: String,
    pub number: i64,
    /// "" for GitHub
    pub host: String,
}

impl fmt::Display for Ref {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if !self.host.is_empty() {
            write!(f, "{}/{}#{}", self.host, self.repo, self.number)
        } else {
            write!(f, "{}#{}", self.repo, self.number)
        }
    }
}

impl Ref {
    /// Whether the PR is on the home Forgejo.
    pub fn on_forgejo(&self) -> bool {
        self.host == forgejo::HOST
    }

    pub(crate) fn n(&self) -> String {
        self.number.to_string()
    }
}

fn pr_url() -> &'static regex::Regex {
    re!(r"^https://github\.com/([^/]+/[^/]+)/pull/([0-9]+)")
}

fn forgejo_url() -> &'static regex::Regex {
    re!(&format!(
        r"^https://{}/([^/]+/[^/]+)/pulls/([0-9]+)",
        regex::escape(forgejo::HOST)
    ))
}

pub(crate) fn digits(s: &str) -> bool {
    re!(r"^[0-9]+$").is_match(s)
}

/// Reads a PR from the front of args and returns it and how many arguments it used: its URL
/// on either host, or its repo and number, the repo named as create names one (owner/repo,
/// github.com/owner/repo, forgejo.romaine.life/owner/repo, or either host's https:// repo
/// URL). A bare owner/repo is on GitHub.
pub fn parse_ref(args: &[String]) -> Result<(Ref, usize)> {
    if let Some(first) = args.first() {
        if let Some(m) = submatch(pr_url(), first) {
            return Ok((
                Ref {
                    repo: m[1].clone(),
                    number: crate::gore::atoi(&m[2]),
                    host: String::new(),
                },
                1,
            ));
        }
        if let Some(m) = submatch(forgejo_url(), first) {
            return Ok((
                Ref {
                    repo: m[1].clone(),
                    number: crate::gore::atoi(&m[2]),
                    host: forgejo::HOST.to_string(),
                },
                1,
            ));
        }
    }
    if args.len() > 1 && digits(&args[1]) {
        let n = crate::gore::atoi(&args[1]);
        if let Some((repo, host)) = repo_ref(&args[0]) {
            return Ok((
                Ref {
                    repo,
                    number: n,
                    host,
                },
                2,
            ));
        }
        let owner = std::env::var(OWNER_ENV).unwrap_or_default();
        if !owner.is_empty() && valid_name(&args[0]) {
            return Ok((
                Ref {
                    repo: format!("{owner}/{}", args[0]),
                    number: n,
                    host: String::new(),
                },
                2,
            ));
        }
    }
    Err(Error::new(format!(
        "expected <owner/repo> <number> | github.com/<owner/repo> <number> | {}/<owner/repo> <number> | <PR URL>, or <repo> <number> with {OWNER_ENV} set",
        forgejo::HOST
    )))
}

/// Reads a repo named as owner/repo, behind its host (github.com/ or
/// forgejo.romaine.life/), or as that host's https:// URL, and returns owner/repo and the
/// Ref host: "" for GitHub, the bare form included.
pub(crate) fn repo_ref(s: &str) -> Option<(String, String)> {
    let mut s = s.strip_prefix("https://").unwrap_or(s);
    let mut host = String::new();
    let forge = format!("{}/", forgejo::HOST);
    if let Some(rest) = s.strip_prefix(forge.as_str()) {
        s = rest;
        host = forgejo::HOST.to_string();
    } else {
        s = s.strip_prefix("github.com/").unwrap_or(s);
    }
    let s = s.strip_suffix('/').unwrap_or(s);
    let s = s.strip_suffix(".git").unwrap_or(s);
    let (owner, name, found) = cut(s, "/");
    if !found || !valid_name(owner) || !valid_name(name) {
        return None;
    }
    // A bare owner/repo is GitHub's, except under the owners only Forgejo has.
    if host.is_empty() && FORGEJO_ONLY_OWNERS.contains(&owner) {
        host = forgejo::HOST.to_string();
    }
    Some((s.to_string(), host))
}

/// Owners that exist only on Forgejo: ordos, and ix, which its repositories move to. A bare
/// `ordos/kb` names Forgejo's; romaine-life and nelsong6 are on GitHub too and stay its.
const FORGEJO_ONLY_OWNERS: [&str; 2] = ["ordos", "ix"];

/// Names the GitHub owner a bare repo name belongs to, on a machine whose PRs are mostly
/// one organization's.
const OWNER_ENV: &str = "PR_OWNER";

pub(crate) fn valid_name(s: &str) -> bool {
    re!(r"^[A-Za-z0-9._-]+$").is_match(s)
}

/// A gh call that may fail for want of anything to read (an optional file, a team the
/// token can't see); None says so.
pub(crate) fn gh_optional(args: &[&str]) -> Option<Vec<u8>> {
    runs(args).ok()
}

gojson::go_struct! {
    struct HeadView as "struct { HeadRefOid string \"json:\\\"headRefOid\\\"\" }" {
        pub head_ref_oid: String = "headRefOid" as "string",
    }
}

/// The PR's head commit.
pub fn head_sha(r: &Ref) -> Result<String> {
    if r.on_forgejo() {
        let c = forgejo::Client::new()?;
        let p = c.pr(&r.repo, r.number)?;
        return Ok(p.head.sha);
    }
    let v: HeadView = gh_json(&[
        "pr",
        "view",
        &r.n(),
        "--repo",
        &r.repo,
        "--json",
        "headRefOid",
    ])?;
    Ok(v.head_ref_oid)
}

gojson::go_struct! {
    pub(crate) struct CheckRun as "pr.checkRun" {
        pub id: i64 = "id" as "int64",
        pub name: String = "name" as "string",
        pub status: String = "status" as "string",
        pub conclusion: String = "conclusion" as "string",
        pub started: String = "started_at" as "string",
        pub completed: String = "completed_at" as "string",
        pub url: String = "html_url" as "string",
    }
}

/// Keeps each check's newest run: the API returns every run ever made on the sha,
/// superseded ones included, and GitHub's PR view shows the newest per name. Go returns them
/// in its map's order, which varies run to run; every caller orders them itself, and these
/// come in the order each name first appeared.
pub(crate) fn newest_runs(runs: &[CheckRun]) -> Vec<CheckRun> {
    let mut out: Vec<CheckRun> = Vec::new();
    for r in runs {
        match out.iter_mut().find(|c| c.name == r.name) {
            Some(cur) if r.id > cur.id => *cur = r.clone(),
            Some(_) => {}
            None => out.push(r.clone()),
        }
    }
    out
}

/// The first seven bytes of a commit, as Go slices them.
pub(crate) fn short(sha: &str) -> String {
    if sha.len() > 7 {
        String::from_utf8_lossy(&sha.as_bytes()[..7]).into_owned()
    } else {
        sha.to_string()
    }
}

/// Runs gh as the account that reads the repo its arguments name (PR_GH_ACCOUNTS), for the
/// other agent tools that read GitHub (repo-read).
pub fn gh(args: &[String]) -> Result<Vec<u8>> {
    run(args)
}
