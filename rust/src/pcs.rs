//! An app's release is delivered to every home PC its manifest targets, not only this one
//! (pcs.go): the release's delivery job runs the PC's installer on each (at-update), and
//! each PC's installer says on the activity topic what it installed, or why it couldn't
//! (AHT-231). So the install step waits for every targeted PC's word, and the delivered post
//! lists each one's result (AGT-67). A PC checked out (pipeline-templates'
//! home-sync/checked-out.json) takes it on its next catch-up, so it isn't waited for.

use std::collections::BTreeMap;

use strip_protocol::{JOB_DELIVER, Target};

use crate::deliver::{Look, REPORT_FAILED, SUITES_REPO};
use crate::{Error, Result};

/// What the installer on a home PC said of an app: the release it installed, or why it
/// couldn't install it.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct PCReport {
    pub pc: String,
    /// The release it installed, "" for a failure.
    pub version: String,
    /// Why it couldn't install the app.
    pub failed: String,
    pub at: i64,
}

/// Says an activity source is a PC's installer, whose word of installing an app counts:
/// at-update, the house's package manager (AHT-231).
pub fn install_source(source: &str) -> bool {
    source == "at-update"
}

// Where the home PCs are listed, and which of them an app's release goes to.
const HOME_REPO: &str = "romaine-life/shell-config-profile-home";
const HOME_STATE: &str = "machine/state.json";
const CHECKED_OUT: &str = "home-sync/checked-out.json";
/// An app's manifest at its release tag (at-update's manifest.File).
pub(crate) const MANIFEST_FILE: &str = "at-app.json";
/// Without a manifest, installed only on a PC that runs a Forgejo runner.
const RUNNER_TOOL: &str = "forgejo-runner";
/// A failure from before the release, for clocks that disagree.
pub(crate) const INSTALLED_SKEW: i64 = 60;

gojson::go_struct! {
    struct Machine as r#"struct { Runner json.RawMessage "json:\"forgejoRunner\"" }"# {
        pub runner: gojson::RawMessage = "forgejoRunner" as "json.RawMessage",
    }
}

gojson::go_struct! {
    struct HomeState as r#"struct { Machines map[string]struct { Runner json.RawMessage "json:\"forgejoRunner\"" } "json:\"machines\"" }"# {
        pub machines: Option<BTreeMap<String, Machine>> = "machines" as r#"map[string]struct { Runner json.RawMessage "json:\"forgejoRunner\"" }"#,
    }
}

gojson::go_struct! {
    struct AppTargets as r#"struct { Targets []string "json:\"targets\"" }"# {
        pub targets: Vec<String> = "targets" as "[]string",
    }
}

gojson::go_struct! {
    struct Manifest as r#"struct { Apps map[string]struct { Targets []string "json:\"targets\"" } "json:\"apps\"" }"# {
        pub apps: Option<BTreeMap<String, AppTargets>> = "apps" as r#"map[string]struct { Targets []string "json:\"targets\"" }"#,
    }
}

/// A file's bytes without a UTF-8 byte order mark in front.
pub(crate) fn no_bom(data: &[u8]) -> &[u8] {
    data.strip_prefix(&[0xEF, 0xBB, 0xBF]).unwrap_or(data)
}

impl Look {
    /// Every home PC tool's release at tag in repo goes to, by name, and of them those
    /// checked out: the PCs of shell-config-profile-home's machine list that the app's
    /// manifest targets ("*", its default, is every one). A release with no manifest is one
    /// home-sync installs, which puts the Forgejo runner only on a PC that runs one (AHT-231).
    pub(crate) fn pcs(
        &self,
        repo: &str,
        tag: &str,
        tool: &str,
    ) -> Result<(Vec<String>, Vec<String>)> {
        let (targets, manifest) = self.targets(repo, tag, tool)?;
        let data = self
            .forge()
            .file(HOME_REPO, "main", HOME_STATE)
            .map_err(|e| e.wrap(format!("the home PCs ({HOME_REPO} {HOME_STATE}): ")))?;
        let state: HomeState =
            gojson::unmarshal(&data).map_err(|e| Error::new(format!("{HOME_STATE}: {e}")))?;
        let mut pcs = Vec::new();
        for (name, m) in state.machines.iter().flatten() {
            // Go's RawMessage: empty where the key never came, its text where it did.
            let absent = m.runner.0.is_none() || m.runner.0 == Some(gojson::Json::Null);
            if !manifest && tool == RUNNER_TOOL && absent {
                continue;
            }
            if targets
                .iter()
                .any(|want| want == "*" || gostrings::strings::equal_fold(want, name))
            {
                pcs.push(name.clone());
            }
        }
        gostrings::slices::sort(&mut pcs);
        let data = match self.forge().file(SUITES_REPO, "main", CHECKED_OUT) {
            Err(e) if e.is_forgejo(forgejo::Kind::NotFound) => return Ok((pcs, Vec::new())),
            r => r?,
        };
        let away: Vec<String> =
            gojson::unmarshal(&data).map_err(|e| Error::new(format!("{CHECKED_OUT}: {e}")))?;
        Ok((pcs, away))
    }

    /// The PCs tool's manifest at tag in repo names, as at-update reads them: "*" for every
    /// home PC where it names none, or where the release has no manifest to say, which the
    /// second answer reports.
    fn targets(&self, repo: &str, tag: &str, tool: &str) -> Result<(Vec<String>, bool)> {
        let data = match self.forge().file(repo, tag, MANIFEST_FILE) {
            Err(e) if e.is_forgejo(forgejo::Kind::NotFound) => {
                return Ok((vec!["*".into()], false));
            }
            Err(e) => {
                return Err(e.wrap(format!(
                    "which PCs {repo} {tag} goes to ({MANIFEST_FILE}): "
                )));
            }
            Ok(d) => d,
        };
        let m: Manifest = match gojson::unmarshal(no_bom(&data)) {
            Ok(m) => m,
            Err(e) => {
                // at-update can't read it either, so each PC refuses the release and says why:
                // every PC is waited for (AGT-84).
                crate::log::warn(
                    "release manifest unreadable",
                    &[("repo", &repo), ("tag", &tag), ("err", &e)],
                );
                return Ok((vec!["*".into()], true));
            }
        };
        if let Some(app) = m.apps.as_ref().and_then(|a| a.get(tool))
            && !app.targets.is_empty()
        {
            return Ok((app.targets.clone(), true));
        }
        Ok((vec!["*".into()], true))
    }
}

/// Reads one activity-topic message as an installer's word of tool from a PC
/// (install_source): an install or upgrade, which names the release, or a failed step
/// installing it. None for any other message.
#[allow(clippy::too_many_arguments)]
pub fn pc_report_of(
    source: &str,
    machine: &str,
    action: &str,
    typ: &str,
    name: &str,
    to: &str,
    reason: &str,
    at: i64,
    tool: &str,
) -> Option<PCReport> {
    if !install_source(source) || machine.is_empty() {
        return None;
    }
    let pc = machine.to_string();
    if typ == "tool" && action == "upgraded" && name == tool && !to.is_empty() {
        return Some(PCReport {
            pc,
            version: to.to_string(),
            at,
            ..Default::default()
        });
    }
    if typ == "tool"
        && action == "installed"
        && let Some(v) = name.strip_prefix(&format!("{tool} "))
    {
        return Some(PCReport {
            pc,
            version: v.to_string(),
            at,
            ..Default::default()
        });
    }
    if typ == "machine"
        && action == REPORT_FAILED
        && let Some(why) = reason.strip_prefix(&format!("tool {tool}: "))
    {
        return Some(PCReport {
            pc,
            failed: why.to_string(),
            at,
            ..Default::default()
        });
    }
    None
}

/// The job among a run's that delivers t's release to the home PCs, by the name its topics
/// give it, the release suite's deliver. A skipped job of the name ran nothing, so it is
/// never the one (SES-318).
pub(crate) fn delivery_job(t: &Target, jobs: &[forgejo::Job]) -> Option<forgejo::Job> {
    let name = if t.job.is_empty() {
        JOB_DELIVER
    } else {
        t.job.as_str()
    };
    jobs.iter()
        .find(|j| {
            j.status != "skipped" && (j.name == name || j.name.ends_with(&format!(" / {name}")))
        })
        .cloned()
}
