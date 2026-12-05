//! The delivery follower side by side with the Go package's (ATT-134). The Go's
//! `TestCompareDeliver` (compare_deliver_test.go) writes seeded worlds that a scripted Forge
//! answers from, with what Go's Look answered over each and every write it made, into
//! `CMP_DIR/deliver.jsonl`; this test answers from the same worlds through the crate and
//! compares. With no `CMP_DIR` it returns at once.

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};

use serde_json::{Value, json};

use crate::Error;
use crate::compare::{canonical, go, s, strs, val};

/// The scripted Forge of compare_deliver_test.go, answering from a recorded world.
struct ScriptForge {
    w: Value,
    writes: Mutex<Vec<String>>,
}

fn key(parts: &[&dyn std::fmt::Display]) -> String {
    parts
        .iter()
        .map(|p| p.to_string())
        .collect::<Vec<_>>()
        .join("|")
}

fn not_found() -> Error {
    Error::of(
        crate::Kind::Forgejo(forgejo::Kind::NotFound),
        forgejo::NOT_FOUND,
    )
}

impl ScriptForge {
    fn at(&self, map: &str, k: &str) -> Option<&Value> {
        self.w[map].get(k).filter(|v| !v.is_null())
    }
    fn list<T: gojson::Decode + Default + Send>(&self, map: &str, k: &str) -> Vec<T> {
        self.at(map, k).map_or(Vec::new(), go)
    }
    fn write(&self, call: &str, parts: &[&dyn std::fmt::Display]) -> crate::Result<()> {
        let k = format!("{call}|{}", key(parts));
        self.writes.lock().unwrap().push(k.clone());
        match self.w["refuse"].get(&k).and_then(|v| v.as_str()) {
            Some(why) => Err(Error::new(why)),
            None => Ok(()),
        }
    }
}

impl crate::deliver::Forge for ScriptForge {
    fn releases(&self, repo: &str) -> crate::Result<Vec<forgejo::Release>> {
        Ok(self.list("releases", repo))
    }
    fn tags(&self, repo: &str) -> crate::Result<Vec<forgejo::Tag>> {
        Ok(self.list("tags", repo))
    }
    fn contains(&self, repo: &str, r: &str, sha: &str) -> crate::Result<bool> {
        Ok(self
            .at("contains", &key(&[&repo, &r, &sha]))
            .and_then(Value::as_bool)
            .unwrap_or(false))
    }
    fn after(&self, repo: &str, r: &str, sha: &str) -> crate::Result<Vec<forgejo::Commit>> {
        Ok(self.list("after", &key(&[&repo, &r, &sha])))
    }
    fn file(&self, repo: &str, r: &str, path: &str) -> crate::Result<Vec<u8>> {
        self.at("files", &key(&[&repo, &r, &path]))
            .map(|v| s(v).into_bytes())
            .ok_or_else(not_found)
    }
    fn release_file(&self, repo: &str, tag: &str, name: &str) -> crate::Result<Vec<u8>> {
        self.at("releaseFiles", &key(&[&repo, &tag, &name]))
            .map(|v| s(v).into_bytes())
            .ok_or_else(not_found)
    }
    fn repos(&self, owner: &str) -> crate::Result<Vec<forgejo::Repo>> {
        self.at("repos", owner).map(go).ok_or_else(not_found)
    }
    fn topics(&self, repo: &str) -> crate::Result<Vec<String>> {
        match self.w["topics"].get(repo) {
            Some(v) => Ok(strs(v)),
            None => Err(not_found()),
        }
    }
    fn default_branch(&self, _: &str) -> crate::Result<String> {
        Ok("main".into())
    }
    fn dispatch(&self, repo: &str, workflow: &str, r: &str) -> crate::Result<()> {
        self.write("dispatch", &[&repo, &workflow, &r])
    }
    fn runs(
        &self,
        repo: &str,
        workflow: &str,
        since: &gotime::Time,
    ) -> crate::Result<Vec<forgejo::WorkflowRun>> {
        let all: Vec<forgejo::WorkflowRun> = self.list("runs", &key(&[&repo, &workflow]));
        Ok(all
            .into_iter()
            .filter(|r| {
                gotime::parse(gotime::RFC3339, &r.created).is_ok_and(|at| !at.before(since))
            })
            .collect())
    }
    fn run(&self, repo: &str, index: i64) -> crate::Result<forgejo::Run> {
        Ok(self
            .at("runByIndex", &key(&[&repo, &index]))
            .map(go)
            .unwrap_or_default())
    }
    fn commit_runs(&self, repo: &str, sha: &str) -> crate::Result<Vec<forgejo::Run>> {
        Ok(self.list("commitRuns", &key(&[&repo, &sha])))
    }
    fn jobs(&self, repo: &str, run_id: i64) -> crate::Result<Vec<forgejo::Job>> {
        Ok(self.list("jobs", &key(&[&repo, &run_id])))
    }
    fn job(&self, _: &str, id: i64) -> crate::Result<forgejo::Job> {
        // Go walks the jobs map in no set order; the ids the worlds give are unique.
        for list in self.w["jobs"]
            .as_object()
            .into_iter()
            .flat_map(|m| m.values())
        {
            let jobs: Vec<forgejo::Job> = if list.is_null() { Vec::new() } else { go(list) };
            if let Some(j) = jobs.into_iter().find(|j| j.id == id) {
                return Ok(j);
            }
        }
        Ok(forgejo::Job {
            id,
            ..Default::default()
        })
    }
    fn job_log(&self, repo: &str, id: i64, _: i64) -> crate::Result<Vec<u8>> {
        self.at("jobLogs", &key(&[&repo, &id]))
            .map(|v| s(v).into_bytes())
            .ok_or_else(|| Error::of(crate::Kind::Forgejo(forgejo::Kind::NoLog), forgejo::NO_LOG))
    }
    fn rerun(&self, repo: &str, id: i64) -> crate::Result<()> {
        self.write("rerun", &[&repo, &id])
    }
    fn cancel(&self, repo: &str, id: i64) -> crate::Result<()> {
        self.write("cancel", &[&repo, &id])
    }
    fn workflows(&self, repo: &str, r: &str) -> crate::Result<Vec<String>> {
        match self.w["workflows"].get(key(&[&repo, &r])) {
            Some(v) => Ok(strs(v)),
            None => Err(not_found()),
        }
    }
    fn pr_by_head(&self, repo: &str, head: &str) -> crate::Result<Option<forgejo::Pr>> {
        Ok(self.at("prByHead", &key(&[&repo, &head])).map(go))
    }
    fn pr(&self, repo: &str, n: i64) -> crate::Result<forgejo::Pr> {
        self.at("prs", &key(&[&repo, &n]))
            .map(go)
            .ok_or_else(not_found)
    }
    fn comments(&self, repo: &str, n: i64) -> crate::Result<Vec<forgejo::Comment>> {
        Ok(self.list("comments", &key(&[&repo, &n])))
    }
    fn statuses(&self, repo: &str, sha: &str) -> crate::Result<Vec<forgejo::Status>> {
        Ok(self.list("statuses", &key(&[&repo, &sha])))
    }
    fn blocks_outdated(&self, _: &str, _: &str) -> crate::Result<bool> {
        Ok(self.w["outdated"].as_bool().unwrap_or(false))
    }
    fn behind(&self, _: &str, _: &str, _: &str) -> crate::Result<i64> {
        Ok(self.w["behind"].as_i64().unwrap_or(0))
    }
    fn update_branch(&self, repo: &str, n: i64) -> crate::Result<()> {
        self.write("update", &[&repo, &n])
    }
}

fn app_of(v: &Value) -> cluster::App {
    cluster::App {
        name: s(&v["Name"]),
        sources: v["Sources"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|x| cluster::Source {
                repo: s(&x["Repo"]),
                revision: s(&x["Revision"]),
            })
            .collect(),
        sync: s(&v["Sync"]),
        health: s(&v["Health"]),
        health_message: s(&v["HealthMessage"]),
        operation: s(&v["Operation"]),
        operation_revision: s(&v["OperationRevision"]),
        operation_message: s(&v["OperationMessage"]),
        errors: strs(&v["Errors"]),
        images: v["Images"].as_array().map(|a| a.iter().map(s).collect()),
    }
}

/// A Look over the world at now, as cmpLook makes Go's, and its forge for the writes.
fn look_over(w: &Value, now: i64) -> (crate::deliver::Look, Arc<ScriptForge>) {
    let forge = Arc::new(ScriptForge {
        w: w.clone(),
        writes: Mutex::default(),
    });
    let mut l = crate::deliver::Look {
        forge: Some(forge.clone()),
        installed: None,
        usual: Arc::new(|repo: &str, stage: &str| (repo.len() + stage.len()) as i64),
        now: Arc::new(move || gotime::Time::unix(now, 0)),
        cluster: None,
        reports: None,
        github: None,
        pc_reports: None,
    };
    if !w["installed"].is_null() {
        let installed: std::collections::HashMap<String, crate::deliver::Install> = w["installed"]
            .as_object()
            .into_iter()
            .flatten()
            .map(|(k, v)| (k.clone(), go(v)))
            .collect();
        l.installed = Some(Arc::new(move || Ok(installed.clone())));
    }
    let cluster_err = w["clusterErr"].as_str().unwrap_or("").to_string();
    if !w["apps"].is_null() || !cluster_err.is_empty() {
        let apps: Vec<cluster::App> = w["apps"]
            .as_array()
            .into_iter()
            .flatten()
            .map(app_of)
            .collect();
        l.cluster = Some(Arc::new(move || {
            if cluster_err.is_empty() {
                Ok(apps.clone())
            } else {
                Err(Error::new(cluster_err.clone()))
            }
        }));
    }
    if !w["reports"].is_null() {
        let reports: Vec<crate::deliver::ApplyReport> = w["reports"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|r| crate::deliver::ApplyReport {
                action: s(&r["Action"]),
                reason: s(&r["Reason"]),
                to: s(&r["To"]),
                at: r["At"].as_i64().unwrap_or(0),
            })
            .collect();
        l.reports = Some(Arc::new(
            move |_: &str, _: &str, _: i64| Ok(reports.clone()),
        ));
    }
    if !w["pcReports"].is_null() {
        let reports: Vec<crate::pcs::PCReport> = w["pcReports"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|r| crate::pcs::PCReport {
                pc: s(&r["PC"]),
                version: r["Version"].as_str().unwrap_or("").to_string(),
                failed: r["Failed"].as_str().unwrap_or("").to_string(),
                at: r["At"].as_i64().unwrap_or(0),
            })
            .collect();
        l.pc_reports = Some(Arc::new(move |_: &str, _: i64| Ok(reports.clone())));
    }
    (l, forge)
}

fn writes(f: &ScriptForge) -> Value {
    json!(f.writes.lock().unwrap().clone())
}

/// One recorded world's answers through the crate, shaped as Go's recorder wrote Go's.
fn deliver_answers(c: &Value) -> Value {
    let w = &c["world"];
    let n: strip_protocol::Note = go(&c["note"]);
    let why = s(&c["why"]);
    const T0: i64 = 1796000000;
    let mut d = strip_protocol::Delivery::default();
    let mut looks = Vec::new();
    for now in [T0 + 300, T0 + 900, T0 + 4000] {
        let (l, f) = look_over(w, now);
        let (out, problem, times, err) = match l.advance(&n, d.clone()) {
            Ok((out, p, t)) => (out, p, t, String::new()),
            Err((out, e)) => (out, String::new(), Vec::new(), e.to_string()),
        };
        looks.push(json!({"delivery": val(&out), "problem": problem, "times": val(&times), "err": err, "writes": writes(&f)}));
        d = out;
    }
    let first: strip_protocol::Delivery = go(&c["looks"][0]["delivery"]);
    let (l, f) = look_over(w, T0 + 5000);
    let rerun = match l.rerun(&n, first, &why) {
        Ok((d, ran)) => json!({"delivery": val(d), "ran": ran, "err": "", "writes": writes(&f)}),
        Err((d, ran, e)) => {
            json!({"delivery": val(d), "ran": ran, "err": e.to_string(), "writes": writes(&f)})
        }
    };
    let (l, f) = look_over(w, T0 + 5000);
    let open = match l.rerun_open(&n, &why) {
        Ok(ran) => json!({"ran": ran, "err": "", "writes": writes(&f)}),
        Err((ran, e)) => json!({"ran": ran, "err": e.to_string(), "writes": writes(&f)}),
    };
    let (l, _) = look_over(w, T0);
    let probe = strip_protocol::Note {
        repo: "romaine-life/app".into(),
        number: 5,
        ..Default::default()
    };
    let merged_note = match l.merged_note(&probe) {
        Ok((note, merged)) => json!({"note": val(note), "merged": merged, "err": ""}),
        Err(e) => json!({"note": val(&probe), "merged": false, "err": e.to_string()}),
    };
    let ticket = match l.ticket_of(&n) {
        Ok(t) => json!({"ticket": t, "err": ""}),
        Err(e) => json!({"ticket": "", "err": e.to_string()}),
    };
    json!({"looks": looks, "rerun": rerun, "open": open, "mergedNote": merged_note, "ticket": ticket})
}

#[test]
fn every_delivery_is_gos() {
    let Ok(dir) = std::env::var("CMP_DIR") else {
        return;
    };
    let data = std::fs::read_to_string(std::path::Path::new(&dir).join("deliver.jsonl"))
        .expect("deliver.jsonl");
    let (mut n, mut bad) = (0, Vec::new());
    let mut differ: BTreeMap<String, usize> = BTreeMap::new();
    for line in data.lines() {
        let c: Value = serde_json::from_str(line).expect("a world");
        n += 1;
        let got = deliver_answers(&c);
        for part in ["looks", "rerun", "open", "mergedNote", "ticket"] {
            if canonical(&got[part]) != canonical(&c[part]) {
                *differ.entry(part.to_string()).or_default() += 1;
                if bad.len() < 6 || std::env::var("CMP_ALL").is_ok() {
                    bad.push(format!(
                        "world {n} {part}\n   Go {}\n Rust {}",
                        c[part], got[part]
                    ));
                }
            }
        }
    }
    println!("{n} worlds; differing: {differ:?}");
    assert!(bad.is_empty(), "{}", bad.join("\n"));
}
