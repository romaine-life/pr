//! The commands that read Forgejo and print, side by side with the Go package's (ATT-134).
//! The Go's `TestCompareHTTP` (compare_http_test.go) ran logs, times, the CI queue, runners,
//! rerun and the failed checks' lines against seeded Forgejo sites and wrote what each printed
//! and answered, with every request and the answer it got, into `CMP_DIR/http.jsonl`; this
//! test serves those answers from its own stand-in, runs the same through the crate, and
//! compares what is printed, answered and written, and any request Go didn't make. With no
//! `CMP_DIR` it returns at once.

use std::collections::{BTreeMap, HashMap};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpListener;
use std::sync::{Arc, Mutex};

use serde_json::Value;

use crate::compare::{go, s};
use crate::gh::Ref;
use crate::logs::{LogOptions, LogTarget};

type Answers = Arc<HashMap<String, (u16, String, String)>>;

/// A stand-in answering by request from what Go's stand-in answered; it notes every request.
struct Replay {
    base: String,
    seen: Arc<Mutex<Vec<String>>>,
}

fn replay(answers: Answers) -> Replay {
    let ln = TcpListener::bind("127.0.0.1:0").expect("a port");
    let base = format!("http://{}", ln.local_addr().expect("an address"));
    let seen: Arc<Mutex<Vec<String>>> = Arc::default();
    let noted = seen.clone();
    std::thread::spawn(move || {
        for conn in ln.incoming() {
            let Ok(mut conn) = conn else { break };
            let (answers, noted) = (answers.clone(), noted.clone());
            std::thread::spawn(move || {
                let mut reader = BufReader::new(conn.try_clone().expect("a connection"));
                loop {
                    let mut line = String::new();
                    if reader.read_line(&mut line).unwrap_or(0) == 0 {
                        return;
                    }
                    let mut parts = line.split_whitespace();
                    let (method, uri) = (
                        parts.next().unwrap_or("").to_string(),
                        parts.next().unwrap_or("").to_string(),
                    );
                    let (mut range, mut length) = (String::new(), 0usize);
                    loop {
                        let mut h = String::new();
                        if reader.read_line(&mut h).unwrap_or(0) == 0 {
                            return;
                        }
                        let h = h.trim_end();
                        if h.is_empty() {
                            break;
                        }
                        if let Some((k, v)) = h.split_once(':') {
                            match k.to_ascii_lowercase().as_str() {
                                "range" => range = v.trim().to_string(),
                                "content-length" => length = v.trim().parse().unwrap_or(0),
                                _ => {}
                            }
                        }
                    }
                    let mut body = vec![0u8; length];
                    let _ = reader.read_exact(&mut body);
                    let key = format!("{method} {uri} {range}");
                    noted.lock().unwrap().push(key.clone());
                    let (status, typ, body) = answers.get(&key).cloned().unwrap_or((
                        404,
                        "application/json".into(),
                        r#"{"message":"not asked of Go"}"#.into(),
                    ));
                    let reason = match status {
                        200 => "OK",
                        403 => "Forbidden",
                        404 => "Not Found",
                        416 => "Requested Range Not Satisfiable",
                        500 => "Internal Server Error",
                        _ => "Status",
                    };
                    let head = format!(
                        "HTTP/1.1 {status} {reason}\r\nContent-Type: {typ}\r\nContent-Length: {}\r\n\r\n",
                        body.len()
                    );
                    if conn
                        .write_all(head.as_bytes())
                        .and_then(|_| conn.write_all(body.as_bytes()))
                        .is_err()
                    {
                        return;
                    }
                }
            });
        }
    });
    Replay { base, seen }
}

fn client(base: &str) -> forgejo::Client {
    forgejo::Client {
        base: format!("{base}/api/v1"),
        token: "t".into(),
        http: netclient::client().clone(),
        writes: netclient::Client::new(netclient::Options {
            redirects: netclient::Redirects::Never,
            ..Default::default()
        }),
    }
}

fn target(v: &Value) -> LogTarget {
    let repo = s(&v["repo"]);
    let host = v["host"].as_str().unwrap_or("").to_string();
    let pr = if host.is_empty() {
        Ref::default()
    } else {
        Ref {
            repo: repo.clone(),
            number: v["number"].as_i64().unwrap_or(0),
            host,
        }
    };
    LogTarget {
        pr,
        repo,
        run: v["run"].as_i64().unwrap_or(0),
        job: v["job"].as_i64().unwrap_or(-1),
    }
}

/// One site's calls through the crate: (fn, out, err) each, in Go's order.
fn calls(c: &Value, f: &forgejo::Client) -> Vec<(String, String, String)> {
    let targets: Vec<LogTarget> = c["targets"]
        .as_array()
        .expect("targets")
        .iter()
        .map(target)
        .collect();
    let now = gotime::Time::unix(1796466600, 0);
    let utc = gotime::Zone::Utc;
    let mut out = Vec::new();
    for call in c["calls"].as_array().expect("calls") {
        let fname = s(&call["fn"]);
        let arg = &call["arg"];
        let mut w: Vec<u8> = Vec::new();
        let k = arg[0].as_u64().unwrap_or(0) as usize;
        let r: crate::Result<()> = match fname.as_str() {
            "logs" => {
                let opt = LogOptions {
                    job: arg[1].as_str().unwrap_or("").to_string(),
                    step: arg[2].as_i64().unwrap_or(-1),
                    attempt: arg[3].as_i64().unwrap_or(0),
                    follow: arg[4].as_bool().unwrap_or(false),
                    timeout: std::time::Duration::ZERO,
                };
                crate::logs::logs_on(f, &targets[k], &opt, &mut w)
            }
            "times" => crate::times::times_on(f, &targets[k], &s(&arg[1]), &utc, &now, &mut w),
            "runners" => crate::runners::runners_on(f, Some(&targets[k]), &s(&arg[1]), &mut w),
            "rerun" => crate::rerun::rerun_on(f, &targets[k], &s(&arg[1]), &mut w),
            "runners_all" => crate::runners::runners_on(f, None, "", &mut w),
            "ci_queue" => crate::ciqueue::ci_queue_on(f, &utc, &now, &mut w),
            "write_failures" => {
                let statuses: Vec<forgejo::Status> = if c["statuses"].is_null() {
                    Vec::new()
                } else {
                    go(&c["statuses"])
                };
                crate::logs::write_failures(f, "romaine-life/x", &statuses, &mut w);
                Ok(())
            }
            other => panic!("no Rust side for {other}"),
        };
        out.push((
            fname,
            gojson::lossy(&w),
            r.err().map_or(String::new(), |e| e.to_string()),
        ));
    }
    out
}

#[test]
fn every_printed_read_is_gos() {
    let Ok(dir) = std::env::var("CMP_DIR") else {
        return;
    };
    *crate::logs::FOLLOW_EVERY.write().unwrap() = std::time::Duration::ZERO;
    let data =
        std::fs::read_to_string(std::path::Path::new(&dir).join("http.jsonl")).expect("http.jsonl");
    let (mut sites, mut n) = (0, 0);
    let mut differ: BTreeMap<String, usize> = BTreeMap::new();
    let mut bad = Vec::new();
    for line in data.lines() {
        let c: Value = serde_json::from_str(line).expect("a site");
        sites += 1;
        let answers: HashMap<String, (u16, String, String)> = c["answers"]
            .as_object()
            .expect("answers")
            .iter()
            .map(|(k, a)| {
                (
                    k.clone(),
                    (
                        a["status"].as_u64().unwrap_or(200) as u16,
                        s(&a["type"]),
                        s(&a["body"]),
                    ),
                )
            })
            .collect();
        let site = replay(Arc::new(answers.clone()));
        let f = client(&site.base);
        for ((fname, out, err), want) in calls(&c, &f)
            .into_iter()
            .zip(c["calls"].as_array().expect("calls"))
        {
            n += 1;
            if out != s(&want["out"]) || err != s(&want["err"]) {
                *differ.entry(fname.clone()).or_default() += 1;
                if bad.len() < 6 || std::env::var("CMP_ALL").is_ok() {
                    bad.push(format!(
                        "site {sites} {fname} {}\n   Go {:?} err {:?}\n Rust {out:?} err {err:?}",
                        want["arg"], want["out"], want["err"]
                    ));
                }
            }
        }
        let seen = site.seen.lock().unwrap().clone();
        let writes: Vec<&String> = seen.iter().filter(|k| !k.starts_with("GET ")).collect();
        let go_writes: Vec<String> = c["writes"]
            .as_array()
            .into_iter()
            .flatten()
            .map(s)
            .collect();
        if writes.iter().map(|w| w.as_str()).collect::<Vec<_>>()
            != go_writes.iter().map(|w| w.as_str()).collect::<Vec<_>>()
        {
            *differ.entry("writes".into()).or_default() += 1;
            bad.push(format!(
                "site {sites} writes\n   Go {go_writes:?}\n Rust {writes:?}"
            ));
        }
        let unasked: Vec<&String> = seen.iter().filter(|k| !answers.contains_key(*k)).collect();
        if !unasked.is_empty() {
            *differ.entry("requests Go didn't make".into()).or_default() += 1;
            bad.push(format!("site {sites} asked what Go didn't: {unasked:?}"));
        }
    }
    println!("{sites} sites, {n} calls; differing: {differ:?}");
    assert!(
        bad.is_empty(),
        "{}",
        bad.iter().take(12).cloned().collect::<Vec<_>>().join("\n")
    );
}
