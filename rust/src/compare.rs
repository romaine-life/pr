//! The crate's answers side by side with the Go package's (ATT-134). The Go's `TestCompare`
//! (compare_test.go) runs the package's functions over fixed edge cases and a seeded fuzz and
//! writes each case with Go's answer into `CMP_DIR/cases.jsonl`; this test runs every case
//! through the crate, prints how many it compared of each function and every difference.
//! With no `CMP_DIR` it returns at once, so `cargo test` passes over it. The README says how
//! to run it.

use std::collections::BTreeMap;

use serde_json::{Value, json};

/// A Go value decoded into the crate's type as the Go decoded it.
pub(crate) fn go<T: gojson::Decode + Default + Send>(v: &Value) -> T {
    gojson::unmarshal(serde_json::to_string(v).expect("JSON").as_bytes()).expect("a Go value")
}

pub(crate) fn s(v: &Value) -> String {
    v.as_str().expect("a string").to_string()
}

pub(crate) fn strs(v: &Value) -> Vec<String> {
    v.as_array()
        .map_or(Vec::new(), |a| a.iter().map(s).collect())
}

pub(crate) fn val<T: serde::Serialize>(x: T) -> Value {
    serde_json::to_value(x).expect("JSON")
}

fn err_text<T>(r: &crate::Result<T>) -> String {
    r.as_ref().err().map_or(String::new(), |e| e.to_string())
}

/// What a value holds, read alike from both sides: Go writes a nil slice or map as null and
/// a field with its zero value; the crate may leave either out.
pub(crate) fn canonical(v: &Value) -> Value {
    match v {
        Value::Object(m) => {
            let mut out = serde_json::Map::new();
            for (k, x) in m {
                let x = canonical(x);
                let zero = matches!(&x, Value::Null | Value::Bool(false))
                    || x.as_str() == Some("")
                    || x.as_i64() == Some(0)
                    || x.as_array().is_some_and(|a| a.is_empty())
                    || x.as_object().is_some_and(|o| o.is_empty());
                if !zero {
                    out.insert(k.clone(), x);
                }
            }
            Value::Object(out)
        }
        Value::Array(a) if a.is_empty() => Value::Null,
        Value::Array(a) => Value::Array(a.iter().map(canonical).collect()),
        other => other.clone(),
    }
}

fn lossy(b: &[u8]) -> String {
    gojson::lossy(b)
}

fn statuses(v: &Value) -> Vec<forgejo::Status> {
    if v.is_null() { Vec::new() } else { go(v) }
}

fn jobs(v: &Value) -> Vec<forgejo::Job> {
    if v.is_null() { Vec::new() } else { go(v) }
}

fn failed_json(runs: &[crate::deliver::FailedRun]) -> Value {
    Value::Array(
        runs.iter()
            .map(|r| json!({"Number": r.number, "URL": r.url, "Dead": r.dead}))
            .collect(),
    )
}

fn ref_json(r: &crate::gh::Ref) -> Value {
    json!({"Repo": r.repo, "Number": r.number, "Host": r.host})
}

fn node_json(n: &crate::goyaml::Node) -> Value {
    use crate::goyaml::Kind;
    let kind = match n.kind {
        Kind::Zero => 0,
        Kind::Document => 1,
        Kind::Sequence => 2,
        Kind::Mapping => 4,
        Kind::Scalar => 8,
        Kind::Alias => 16,
    };
    let items: Vec<&str> = n.content.iter().map(|c| c.value.as_str()).collect();
    json!({"kind": kind, "value": n.value, "items": items, "tag": n.tag, "list": crate::skipped::str_list(n)})
}

/// The crate's answer to one case, as Go's recorder wrote Go's.
fn answer(f: &str, a: &[Value]) -> Option<Value> {
    use crate::*;
    let out = match f {
        "check_name" => json!(checks::check_name(&s(&a[0]))),
        "took_seconds" => json!(checks::took_seconds(&s(&a[0]))),
        "run_number" => json!(forgejo_read::run_number(&go(&a[0]))),
        "pending_run" => json!(forgejo_read::pending_run(&go(&a[0]))),
        "page_number" => json!(releaserun::page_number(&s(&a[0]))),
        "batch_run" => json!(pcwords::batch_run(&go(&a[0]))),
        "landing" => json!(pcwords::landing(&go(&a[0]))),
        "batch_link" => json!(pcwords::batch_link(&go(&a[0]))),
        "workflow_of" => json!(deliver::workflow_of(&go(&a[0]))),
        "job_repo" => json!(ciload::job_repo(&s(&a[0]))),
        "tally" => {
            let (p, f, n) = forgejo_read::tally(&statuses(&a[0]));
            json!([p, f, n])
        }
        "forgejo_checks" => val(checks::forgejo_checks(&statuses(&a[0]))),
        "release_run" => json!(checks::release_run("romaine-life/x", &statuses(&a[0]))),
        "split_queue" => {
            let (ci, q) = forgejo_read::split_queue(statuses(&a[0]));
            json!({"ci": val(ci), "queue": val(q)})
        }
        "blocked_runs" => {
            let mut pairs = forgejo_read::blocked_runs(&statuses(&a[0]));
            pairs.sort();
            Value::Array(pairs.into_iter().map(|(k, b)| json!([k, b])).collect())
        }
        "failed_runs" => failed_json(&deliver::failed_runs("romaine-life/x", &statuses(&a[0]))),
        "batch_status" => val(pcwords::batch_status(&statuses(&a[0]))),
        "require_settled" => json!(err_text(&forgejo_read::require_settled_forgejo_checks(
            &statuses(&a[0])
        ))),
        "mark_abandoned" => {
            let states = ["failure", "running", "success", "cancelled", "waiting"];
            let r = forgejo_read::mark_abandoned(statuses(&a[0]), &mut |run| {
                Ok(states[(run % 5) as usize].to_string())
            });
            json!({"out": r.as_ref().map(val).unwrap_or(Value::Null), "err": err_text(&r)})
        }
        "github_checks" => val(checks::github_checks(&go::<Vec<gh::CheckRun>>(&a[0]))),
        "newest_runs" => val(gh::newest_runs(&go::<Vec<gh::CheckRun>>(&a[0]))),
        "log_lines" => {
            use base64::Engine;
            let raw = base64::engine::general_purpose::STANDARD
                .decode(s(&a[0]))
                .expect("base64");
            json!(
                logs::log_lines(&raw)
                    .iter()
                    .map(|l| lossy(l))
                    .collect::<Vec<_>>()
            )
        }
        "error_lines" => {
            let lines: Vec<Vec<u8>> = strs(&a[0]).into_iter().map(String::into_bytes).collect();
            json!(
                logs::error_lines(&lines)
                    .iter()
                    .map(|l| lossy(l))
                    .collect::<Vec<_>>()
            )
        }
        "called_jobs" => json!(logs::called_jobs(&go(&a[0]))),
        "plain_needs" => json!(logs::plain_needs(&go::<forgejo::Job>(&a[0]).needs)),
        "no_log_reason" => {
            let e = Error::of(crate::Kind::Forgejo(forgejo::Kind::NoLog), forgejo::NO_LOG);
            json!(logs::no_log_reason(&go(&a[0]), &e))
        }
        "with_called" => {
            let j = jobs(&a[0]);
            val(logs::with_called(&j[..j.len() / 2], &j))
        }
        "settled" => {
            let j = jobs(&a[0]);
            json!(logs::settled(&j[j.len() / 2..], &j))
        }
        "first_failures" => val(rerun::first_failures(&jobs(&a[0]))),
        "dependents" => json!(rerun::dependents(&jobs(&a[0]), &go(&a[1]))),
        "run_link" => json!(rerun::run_link(&go(&a[0]))),
        "follow_verdict" => json!(err_text(&logs::follow_verdict(&jobs(&a[0])))),
        "job_at" => val(logs::job_at(&jobs(&a[0]), a[1].as_i64().expect("an index"))),
        "ready_at" => {
            let list = jobs(&a[0]);
            let created = gotime::parse(gotime::RFC3339_NANO, &s(&a[1])).unwrap_or_default();
            let tj: Vec<times::TimedJob> = list
                .iter()
                .map(|l| {
                    let (started, mut stopped) = times::job_span(l);
                    if times::unfinished(&l.status) {
                        stopped = gotime::Time::default();
                    }
                    times::TimedJob {
                        job: l.clone(),
                        started,
                        stopped,
                        ..Default::default()
                    }
                })
                .collect();
            json!(
                (0..tj.len())
                    .map(|k| times::ready_at(&tj, k, &created, 0).unix_secs())
                    .collect::<Vec<_>>()
            )
        }
        "delivery_job" => {
            let t = strip_protocol::Target {
                job: s(&a[1]),
                ..Default::default()
            };
            let found = pcs::delivery_job(&t, &jobs(&a[0]));
            json!({"job": val(found.clone().unwrap_or_default()), "ok": found.is_some()})
        }
        "shown_name" => json!(times::shown_name(&s(&a[0]))),
        "took" => json!(times::took(gotime::Duration(
            a[0].as_i64().expect("nanoseconds")
        ))),
        "workflow_doc" => {
            let text = s(&a[0]);
            let (doc, err) = goyaml::unmarshal_workflow(text.as_bytes());
            let mut list: Vec<(String, goyaml::WorkflowJob)> = doc.jobs.clone().unwrap_or_default();
            list.sort_by(|x, y| x.0.cmp(&y.0));
            let jobs: Vec<Value> = list
                .iter()
                .map(|(k, j)| {
                    json!({"key": k, "name": j.name, "if": node_json(&j.r#if), "needs": node_json(&j.needs),
                        "uses": j.uses, "cond": skipped::condition(&j.r#if.value)})
                })
                .collect();
            json!({"doc": {"null": doc.jobs.is_none(), "jobs": jobs}, "err": err.unwrap_or_default()})
        }
        "workflow_title" => json!(deliver::workflow_title(&s(&a[0]), "ci.yml")),
        "triggers" => json!(deliver::triggers(&s(&a[0]))),
        "push_runs_on" => json!(deliver::push_runs_on(&s(&a[0]), "main")),
        "push_path_filtered" => json!(deliver::push_path_filtered(&s(&a[0]))),
        "runs_on_push" => json!(apply::runs_on_push(&s(&a[0]))),
        "runs_on_pr" => json!(workflows::runs_on_pr(&s(&a[0]), "main")),
        "on_events" => {
            let ev = workflows::on_events(&s(&a[0]));
            json!({"ok": ev.is_some(), "events": val(ev)})
        }
        "condition" => json!(skipped::condition(&s(&a[0]))),
        "flow_list" => {
            let (list, ok) = workflows::flow_list(&s(&a[0]));
            json!({"list": list, "ok": ok})
        }
        "matches_any" => {
            let (hit, known) = workflows::matches_any(&strs(&a[0]), &s(&a[1]));
            json!([hit, known])
        }
        "at_least" => json!(deliver::at_least(&s(&a[0]), &s(&a[1]))),
        "go_at_least" => json!(deliver::go_at_least(&s(&a[0]), &s(&a[1]))),
        "semver_compare" => json!(gosemver::compare(&s(&a[0]), &s(&a[1])) as i64),
        "semver_valid" => json!(gosemver::is_valid(&s(&a[0]))),
        "shown_version" => json!(deliver::shown_version(&s(&a[0]))),
        "required" => json!(deliver::required(&s(&a[0]), &s(&a[1]))),
        "module_line" => val(gore::submatch(deliver::module_line(), &s(&a[0]))),
        "names" => json!(deliver::names(
            &s(&a[0]),
            "forgejo.romaine.life/ordos/cluster"
        )),
        "go_mod_path" => val(gore::submatch(deliver::go_mod_path(), &s(&a[0]))),
        "read_topics" => {
            let e = deliver::read_topics(&strs(&a[0]));
            json!({"suites": e.suites, "topics": e.topics, "nas": e.nas, "applier": e.applier,
                "job": e.delivery_job(), "pushes": e.pushes(), "publisher": e.publisher()})
        }
        "main_only" => json!(deliver::main_only(&go(&a[0]))),
        "late_after" => json!(deliver::late_after(a[0].as_i64().expect("seconds"))),
        "check_sha" => json!(err_text(&github::check_sha(&s(&a[0])))),
        "check_branch" => json!(err_text(&github::check_branch(&s(&a[0])))),
        "truncate" => json!(github::truncate(&s(&a[0]), 5)),
        "glob_match" => json!(github::glob_match(&s(&a[0]), &s(&a[1]))),
        "parse_ref" => {
            let r = gh::parse_ref(&strs(&a[0]));
            let (rf, used) = r.as_ref().cloned().unwrap_or_default();
            json!({"ref": ref_json(&rf), "used": used, "err": err_text(&r)})
        }
        "parse_log_target" => {
            let r = logs::parse_log_target(&strs(&a[0]));
            let (t, used) = r.as_ref().cloned().unwrap_or_default();
            json!({"t": {"PR": ref_json(&t.pr), "Repo": t.repo, "Run": t.run, "Job": t.job}, "used": used, "err": err_text(&r)})
        }
        "ticket_ids" => json!(ticket::ticket_ids(&s(&a[0]))),
        "parse_wiz" => github::parse_wiz_json(&go(&a[0])),
        "print_plans" => {
            let conv: Vec<github::IssueComment> = if a[0].is_null() {
                Vec::new()
            } else {
                go(&a[0])
            };
            let mut out = Vec::new();
            let link = github::print_plans(&mut out, &conv, a[1].as_bool().unwrap_or(false));
            json!({"out": lossy(&out), "link": link})
        }
        "github_state" => {
            let pr: github::GithubPr = go(&a[0]);
            let n = |i: usize| a[i].as_i64().expect("a number");
            let (st, d) =
                github::github_state(&pr, n(1), n(2), n(3), &s(&a[4]), n(5), n(6), &strs(&a[7]));
            json!([st, d])
        }
        "reviews_line" => json!(github::reviews_line(&s(&a[0]), &strs(&a[1]))),
        "apply_run" | "stage_of" => {
            let runs: Vec<apply::WorkflowRun> = if a[0].is_null() {
                Vec::new()
            } else {
                go(&a[0])
            };
            let mut flows = std::collections::HashSet::from([1i64]);
            if a[1].as_bool().unwrap_or(false) {
                flows.insert(2);
            }
            let run = apply::apply_run(&runs, &flows);
            if f == "apply_run" {
                val(run)
            } else {
                let st = apply::stage_of("abc", run);
                json!({"merge": st.merge, "release": st.release, "started": st.release_started,
                    "released": st.released, "run": st.release_run})
            }
        }
        "delivery_words" => {
            let pcs = [
                "nelsonpc".to_string(),
                "upstairspc".to_string(),
                "treadmill".to_string(),
            ];
            let words = pcwords::delivery_words(&s(&a[0]), &pcs, "at", "romaine-life/at");
            let mut out = BTreeMap::new();
            for (pc, w) in words {
                out.insert(pc, pcwords::word_json(&w));
            }
            val(out)
        }
        "pc_report_of" => {
            let m = strs(&a[0]);
            let r = pcs::pc_report_of(&m[0], &m[1], &m[2], &m[3], &m[4], &m[5], &m[6], 77, "at");
            let rep = r.clone().unwrap_or_default();
            json!({"report": {"PC": rep.pc, "Version": rep.version, "Failed": rep.failed, "At": rep.at}, "ok": r.is_some()})
        }
        "holders" => {
            let commits: Vec<forgejo::Commit> = if a[0].is_null() {
                Vec::new()
            } else {
                go(&a[0])
            };
            json!(deliver::holders(&commits, "m"))
        }
        _ => return None,
    };
    Some(out)
}

/// Functions whose Go answer is a list in a map's order.
const UNORDERED: [&str; 1] = ["newest_runs"];

fn sorted(v: Value) -> Value {
    match v {
        Value::Array(mut a) => {
            a.sort_by_key(|x| x.to_string());
            Value::Array(a)
        }
        other => other,
    }
}

#[test]
fn every_answer_is_gos() {
    let Ok(dir) = std::env::var("CMP_DIR") else {
        return;
    };
    let data = std::fs::read_to_string(std::path::Path::new(&dir).join("cases.jsonl"))
        .expect("cases.jsonl");
    let mut counts: BTreeMap<String, (usize, usize)> = BTreeMap::new();
    let mut bad = Vec::new();
    for line in data.lines() {
        let c: Value = serde_json::from_str(line).expect("a case");
        let f = s(&c["fn"]);
        let a: Vec<Value> = c["in"].as_array().cloned().unwrap_or_default();
        let Some(got) = answer(&f, &a) else {
            panic!("no Rust side for {f}");
        };
        let entry = counts.entry(f.clone()).or_default();
        entry.0 += 1;
        let (mut got, mut want) = (canonical(&got), canonical(&c["out"]));
        if UNORDERED.contains(&f.as_str()) {
            // Go walks a map here, in no set order; its callers order the result themselves.
            (got, want) = (sorted(got), sorted(want));
        }
        if got != want {
            entry.1 += 1;
            if entry.1 <= 3 || std::env::var("CMP_ALL").is_ok() {
                bad.push(format!(
                    "{f} {}\n   Go {}\n Rust {}",
                    c["in"], c["out"], got
                ));
            }
        }
    }
    let total: usize = counts.values().map(|c| c.0).sum();
    let differ: usize = counts.values().map(|c| c.1).sum();
    for (f, (n, d)) in &counts {
        println!("{f}: {n} cases, {d} differ");
    }
    println!(
        "{total} cases over {} functions; {differ} differ",
        counts.len()
    );
    assert!(
        bad.is_empty(),
        "{differ} of {total} differ from Go:\n{}",
        bad.join("\n")
    );
}
