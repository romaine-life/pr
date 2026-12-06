//! Which home PCs a release goes to, read from the app's manifest at its tag: at-app.toml,
//! else at-app.json (SO-15).

use std::collections::BTreeMap;
use std::sync::Arc;

use crate::deliver::{Forge, Look};
use crate::{Error, Result};

/// A Forgejo that has only files, by repo, ref and path.
struct Files(BTreeMap<(String, String, String), Vec<u8>>);

fn none<T>() -> Result<T> {
    unreachable!("the target lookup reads only files")
}

impl Forge for Files {
    fn file(&self, repo: &str, r#ref: &str, path: &str) -> Result<Vec<u8>> {
        self.0
            .get(&(repo.into(), r#ref.into(), path.into()))
            .cloned()
            .ok_or_else(|| {
                Error::of(
                    crate::Kind::Forgejo(forgejo::Kind::NotFound),
                    forgejo::NOT_FOUND,
                )
            })
    }
    fn releases(&self, _: &str) -> Result<Vec<forgejo::Release>> {
        none()
    }
    fn tags(&self, _: &str) -> Result<Vec<forgejo::Tag>> {
        none()
    }
    fn contains(&self, _: &str, _: &str, _: &str) -> Result<bool> {
        none()
    }
    fn after(&self, _: &str, _: &str, _: &str) -> Result<Vec<forgejo::Commit>> {
        none()
    }
    fn release_file(&self, _: &str, _: &str, _: &str) -> Result<Vec<u8>> {
        none()
    }
    fn repos(&self, _: &str) -> Result<Vec<forgejo::Repo>> {
        none()
    }
    fn topics(&self, _: &str) -> Result<Vec<String>> {
        none()
    }
    fn default_branch(&self, _: &str) -> Result<String> {
        none()
    }
    fn dispatch(&self, _: &str, _: &str, _: &str) -> Result<()> {
        none()
    }
    fn runs(&self, _: &str, _: &str, _: &gotime::Time) -> Result<Vec<forgejo::WorkflowRun>> {
        none()
    }
    fn run(&self, _: &str, _: i64) -> Result<forgejo::Run> {
        none()
    }
    fn commit_runs(&self, _: &str, _: &str) -> Result<Vec<forgejo::Run>> {
        none()
    }
    fn jobs(&self, _: &str, _: i64) -> Result<Vec<forgejo::Job>> {
        none()
    }
    fn job(&self, _: &str, _: i64) -> Result<forgejo::Job> {
        none()
    }
    fn job_log(&self, _: &str, _: i64, _: i64) -> Result<Vec<u8>> {
        none()
    }
    fn rerun(&self, _: &str, _: i64) -> Result<()> {
        none()
    }
    fn cancel(&self, _: &str, _: i64) -> Result<()> {
        none()
    }
    fn workflows(&self, _: &str, _: &str) -> Result<Vec<String>> {
        none()
    }
    fn pr_by_head(&self, _: &str, _: &str) -> Result<Option<forgejo::Pr>> {
        none()
    }
    fn pr(&self, _: &str, _: i64) -> Result<forgejo::Pr> {
        none()
    }
    fn comments(&self, _: &str, _: i64) -> Result<Vec<forgejo::Comment>> {
        none()
    }
    fn statuses(&self, _: &str, _: &str) -> Result<Vec<forgejo::Status>> {
        none()
    }
    fn blocks_outdated(&self, _: &str, _: &str) -> Result<bool> {
        none()
    }
    fn behind(&self, _: &str, _: &str, _: &str) -> Result<i64> {
        none()
    }
    fn update_branch(&self, _: &str, _: i64) -> Result<()> {
        none()
    }
}

/// shell-config-profile-home's machine list as it reads on main (2026-12-06): four PCs, none
/// with a forgejoRunner entry.
const STATE: &str =
    r#"{"machines":{"nelsonpc":{},"upstairspc":{},"treadmill":{},"nelsonlaptop":{}}}"#;

/// The head of forgejo-runner's at-app.toml on main (v13.2.1.13), a literal-string path in it.
const RUNNER_TOML: &str = r#"schema = 1

[apps.forgejo-runner]
entry = "forgejo-runner.exe"
targets = ["upstairspc", "nelsonpc"]

[apps.forgejo-runner.assets]
"forgejo-{tag}-windows-amd64.exe" = "forgejo-runner.exe"

[[apps.forgejo-runner.registers.logs]]
app = "forgejo-runner"
path = '%USERPROFILE%\.forgejo-runner\daemon.log'
"#;

const RUNNER_JSON: &str = r#"{"schema":1,"apps":{"forgejo-runner":{"entry":"forgejo-runner.exe","targets":["treadmill"]}}}"#;

fn look(files: &[(&str, &str, &str, &str)]) -> Look {
    let mut m = BTreeMap::new();
    m.insert(
        (
            "romaine-life/shell-config-profile-home".into(),
            "main".into(),
            "machine/state.json".into(),
        ),
        STATE.as_bytes().to_vec(),
    );
    for (repo, tag, path, text) in files {
        m.insert(
            (repo.to_string(), tag.to_string(), path.to_string()),
            text.as_bytes().to_vec(),
        );
    }
    Look {
        forge: Some(Arc::new(Files(m))),
        installed: None,
        usual: Arc::new(|_: &str, _: &str| 0),
        now: Arc::new(|| gotime::Time::unix(0, 0)),
        cluster: None,
        reports: None,
        github: None,
        pc_reports: None,
    }
}

const RUNNER: &str = "nelsong6/forgejo-runner";
const TAG: &str = "v13.2.1.13";

fn pcs(l: &Look) -> Vec<String> {
    l.pcs(RUNNER, TAG, "forgejo-runner").unwrap().0
}

#[test]
fn forgejo_runner_goes_to_its_toml_targets() {
    // Before SO-15 only at-app.json was read: with none, forgejo-runner went to the PCs with a
    // forgejoRunner entry, which none has, so the delivery waited for no PC.
    let l = look(&[(RUNNER, TAG, "at-app.toml", RUNNER_TOML)]);
    assert_eq!(pcs(&l), ["nelsonpc", "upstairspc"]);
    assert_eq!(l.tool_of(RUNNER, TAG), "forgejo-runner");
}

#[test]
fn toml_first_then_json_then_none() {
    // at-app.toml wins where a tag has both.
    let both = look(&[
        (RUNNER, TAG, "at-app.toml", RUNNER_TOML),
        (RUNNER, TAG, "at-app.json", RUNNER_JSON),
    ]);
    assert_eq!(pcs(&both), ["nelsonpc", "upstairspc"]);
    // A release from before the move has only at-app.json.
    let json = look(&[(RUNNER, TAG, "at-app.json", RUNNER_JSON)]);
    assert_eq!(pcs(&json), ["treadmill"]);
    // Neither: forgejo-runner goes only where a runner is set up, here nowhere; any other app
    // goes to every PC.
    let neither = look(&[]);
    assert!(pcs(&neither).is_empty());
    assert_eq!(
        neither.pcs("o/tool", "v1", "tool").unwrap().0,
        ["nelsonlaptop", "nelsonpc", "treadmill", "upstairspc"]
    );
}

#[test]
fn an_unreadable_toml_is_every_pc() {
    // at-update refuses it on every PC and says why, so every PC is waited for (AGT-84).
    let l = look(&[(RUNNER, TAG, "at-app.toml", "schema = = 1")]);
    assert_eq!(
        pcs(&l),
        ["nelsonlaptop", "nelsonpc", "treadmill", "upstairspc"]
    );
}

#[test]
fn tool_of_reads_toml_with_its_only_app() {
    let l = look(&[(
        "o/repo",
        "v1",
        "at-app.toml",
        "schema = 1\n[apps.other]\nentry = 'other.exe'\n",
    )]);
    assert_eq!(l.tool_of("o/repo", "v1"), "other");
}
