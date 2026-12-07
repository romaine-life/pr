//! Sets (MQ-27): status's SET section and the stop a set's failed test makes, against a
//! stand-in Forgejo of pull requests, their links, statuses and topics.

use std::collections::HashMap;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpListener;
use std::sync::Arc;

use serde_json::{Value, json};

use crate::forgejo_read::write_set_for_test;
use crate::gh::Ref;
use crate::land::{SET_TEST_FAILED, queue_stop};

/// A stand-in answering each GET path (its query dropped) from routes; a page past the first
/// is empty, and any other path is a 404.
fn serve(routes: HashMap<String, Value>) -> forgejo::Client {
    let ln = TcpListener::bind("127.0.0.1:0").expect("a port");
    let base = format!("http://{}", ln.local_addr().expect("an address"));
    let routes = Arc::new(routes);
    std::thread::spawn(move || {
        for conn in ln.incoming() {
            let Ok(mut conn) = conn else { break };
            let routes = routes.clone();
            std::thread::spawn(move || {
                let mut reader = BufReader::new(conn.try_clone().expect("a connection"));
                loop {
                    let mut line = String::new();
                    if reader.read_line(&mut line).unwrap_or(0) == 0 {
                        return;
                    }
                    let uri = line.split_whitespace().nth(1).unwrap_or("").to_string();
                    let mut length = 0usize;
                    loop {
                        let mut h = String::new();
                        if reader.read_line(&mut h).unwrap_or(0) == 0 {
                            return;
                        }
                        let h = h.trim_end();
                        if h.is_empty() {
                            break;
                        }
                        if let Some((k, v)) = h.split_once(':')
                            && k.eq_ignore_ascii_case("content-length")
                        {
                            length = v.trim().parse().unwrap_or(0);
                        }
                    }
                    let mut body = vec![0u8; length];
                    let _ = reader.read_exact(&mut body);
                    let (path, query) = uri.split_once('?').unwrap_or((&uri, ""));
                    let path = path.strip_prefix("/api/v1").unwrap_or(path);
                    let later_page = query
                        .split('&')
                        .any(|kv| kv.starts_with("page=") && kv != "page=1");
                    let (status, body) = match routes.get(path) {
                        // The repository search pages its answer's data.
                        Some(v) if later_page && v.get("data").is_some() => {
                            (200, json!({"ok": true, "data": []}).to_string())
                        }
                        Some(_) if later_page => (200, "[]".to_string()),
                        // A file's raw bytes, as /raw/ serves them.
                        Some(Value::String(text)) => (200, text.clone()),
                        Some(v) => (200, v.to_string()),
                        None => (404, r#"{"message":"not found"}"#.to_string()),
                    };
                    let head = format!(
                        "HTTP/1.1 {status} X\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n",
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

fn pr(repo: &str, n: i64, sha: &str, queued: bool) -> Value {
    let labels = if queued {
        json!([{"id": 1, "name": "queue"}])
    } else {
        json!([])
    };
    json!({
        "number": n, "title": format!("{repo} change"), "state": "open",
        "html_url": format!("https://forgejo.romaine.life/{repo}/pulls/{n}"),
        "created_at": "2026-12-05T10:00:00Z", "labels": labels,
        "head": {"ref": "b", "sha": sha}, "base": {"ref": "main"},
    })
}

fn link(repo: &str, n: i64) -> Value {
    json!([{"number": n, "state": "open", "title": format!("{repo} change"),
        "repository": {"full_name": repo}, "pull_request": {"merged": false}}])
}

fn status(context: &str, state: &str, desc: &str) -> Value {
    json!({"context": context, "status": state, "description": desc, "created_at": "2026-12-05T11:00:00Z"})
}

/// o/app#5 depends on o/lib#2, both carrying anvil-sets; app is in line, lib isn't handed over,
/// and the set's test failed, which anvil writes on both heads.
fn set_site(queue_desc: &str) -> HashMap<String, Value> {
    let mut r = HashMap::new();
    for repo in ["o/app", "o/lib"] {
        r.insert(
            format!("/repos/{repo}/topics"),
            json!({"topics": ["anvil-sets"]}),
        );
    }
    r.insert(
        "/repos/o/app/pulls/5".into(),
        pr("o/app", 5, "aaaaaaa1111", true),
    );
    r.insert(
        "/repos/o/lib/pulls/2".into(),
        pr("o/lib", 2, "bbbbbbb2222", false),
    );
    r.insert(
        "/repos/o/app/issues/5/dependencies".into(),
        link("o/lib", 2),
    );
    // No repository carries anvil-cargo, so there is no world.
    r.insert("/repos/search".into(), json!({"ok": true, "data": []}));
    r.insert("/repos/o/app/issues/5/blocks".into(), json!([]));
    r.insert("/repos/o/lib/issues/2/dependencies".into(), json!([]));
    r.insert("/repos/o/lib/issues/2/blocks".into(), link("o/app", 5));
    for (repo, sha) in [("o/app", "aaaaaaa1111"), ("o/lib", "bbbbbbb2222")] {
        r.insert(
            format!("/repos/{repo}/commits/{sha}/status"),
            json!({"statuses": [
                status("merge-queue / group", "failure", "the set's test"),
                status("merge-queue", "failure", queue_desc),
            ]}),
        );
        let n = if repo == "o/app" { 5 } else { 2 };
        r.insert(format!("/repos/{repo}/issues/{n}/timeline"), json!([]));
    }
    r
}

#[test]
fn status_shows_the_set_its_members_and_its_test() {
    let c = serve(set_site(SET_TEST_FAILED));
    let p = c.pr("o/app", 5).unwrap();
    let mut out = Vec::new();
    write_set_for_test(&c, "o/app", &p, &mut out);
    assert_eq!(
        String::from_utf8(out).unwrap(),
        "\nSET (2), lands as one from its root o/lib#2; its test is merge-queue / group on every head:\n\
         \x20 o/lib#2 (root)  OPEN  head=bbbbbbb  not handed over  set's test: FAILURE  o/lib change\n\
         \x20     merge-queue: failure, CI failed: merge-queue / group\n\
         \x20 o/app#5 (on o/lib#2)  OPEN  head=aaaaaaa  in line  set's test: FAILURE  o/app change\n\
         \x20     merge-queue: failure, CI failed: merge-queue / group\n"
    );
}

#[test]
fn status_lists_links_of_a_repository_outside_sets() {
    let mut site = set_site(SET_TEST_FAILED);
    site.insert("/repos/o/app/topics".into(), json!({"topics": []}));
    let c = serve(site);
    let p = c.pr("o/app", 5).unwrap();
    let mut out = Vec::new();
    write_set_for_test(&c, "o/app", &p, &mut out);
    assert_eq!(
        String::from_utf8(out).unwrap(),
        "\nLINKS (1), no set: o/app lacks anvil-sets, so each lands alone, Forgejo holding a PR until what it depends on lands or closes:\n\
         \x20 depends on o/lib#2  o/lib change\n"
    );
}

/// set_site with o/lib in o/root's world (MQ-28): o/root carries anvil-cargo, declares a world
/// and its Cargo.lock takes o/lib's crate; o/app is outside it.
fn world_site() -> HashMap<String, Value> {
    let mut site = set_site(SET_TEST_FAILED);
    site.insert(
        "/repos/search".into(),
        json!({"ok": true, "data": [{"full_name": "o/root", "default_branch": "main",
            "archived": false, "topics": ["anvil-cargo"]}]}),
    );
    site.insert(
        "/repos/o/root/raw/Cargo.toml".into(),
        json!("[package]\nname = \"root\"\n\n[package.metadata.anvil]\nworld = true\n"),
    );
    site.insert(
        "/repos/o/root/raw/Cargo.lock".into(),
        json!("version = 4\n\n[[package]]\nname = \"lib\"\nversion = \"0.1.0\"\nsource = \"git+https://forgejo.romaine.life/o/lib?tag=v0.1.0#0123456\"\n"),
    );
    site
}

// A link across a world's edge joins no set (MQ-30, kb world-sets-whole-no-edge): read from
// either side, status shows no set and the link in anvil's words for it (MQ-31).
#[test]
fn status_shows_a_link_across_a_world_edge_outside_the_set() {
    let c = serve(world_site());
    for (repo, n, line) in [
        (
            "o/app",
            5,
            "o/app#5 depends on o/lib#2 across o/root's world edge: no companion, so Forgejo holds it until o/lib#2 lands or closes",
        ),
        (
            "o/lib",
            2,
            "o/app#5, across o/root's world edge, depends on o/lib#2: no companion, so o/lib#2 lands without it",
        ),
    ] {
        let p = c.pr(repo, n).unwrap();
        let mut out = Vec::new();
        write_set_for_test(&c, repo, &p, &mut out);
        assert_eq!(
            String::from_utf8(out).unwrap(),
            format!("\nSET: none\n  not in the set: {line}\n"),
            "from {repo}"
        );
    }
}

#[test]
fn status_says_nothing_of_a_pull_request_without_links() {
    let mut site = set_site(SET_TEST_FAILED);
    site.insert("/repos/o/app/issues/5/dependencies".into(), json!([]));
    let c = serve(site);
    let p = c.pr("o/app", 5).unwrap();
    let mut out = Vec::new();
    write_set_for_test(&c, "o/app", &p, &mut out);
    assert_eq!(String::from_utf8(out).unwrap(), "");
}

fn r(repo: &str, n: i64) -> Ref {
    Ref {
        repo: repo.into(),
        number: n,
        host: forgejo::HOST.into(),
    }
}

// The set's test failing stops every member at once: the stop is the same notice from each,
// found on the root's head, naming the set root first.
#[test]
fn a_set_test_failure_is_one_stop_for_the_whole_set() {
    let c = serve(set_site(SET_TEST_FAILED));
    let from_app = queue_stop(&c, &r("o/app", 5)).unwrap();
    let from_lib = queue_stop(&c, &r("o/lib", 2)).unwrap();
    assert_eq!(from_app, from_lib);
    assert_eq!(from_app.set, vec![r("o/lib", 2), r("o/app", 5)]);
    assert_eq!(from_app.head, "bbbbbbb2222");
    assert!(
        from_app.problem.contains("Set stopped"),
        "{}",
        from_app.problem
    );
    assert!(from_app.problem.contains("o/app#5"), "{}", from_app.problem);
}

// A member's own stop (its own CI) is its own, as before sets.
#[test]
fn a_members_own_failure_is_its_own_stop() {
    let c = serve(set_site("CI failed: rust / test"));
    let s = queue_stop(&c, &r("o/app", 5)).unwrap();
    assert!(s.set.is_empty());
    assert_eq!(s.head, "aaaaaaa1111");
    assert!(s.problem.contains("Merge stopped"), "{}", s.problem);
}

// merge-queue is being renamed anvil (MQ-41): its statuses and words count under either name.
#[test]
fn anvils_renamed_statuses_count_as_merge_queues() {
    assert!(crate::land::set_test_failed(SET_TEST_FAILED));
    assert!(crate::land::set_test_failed("CI failed: anvil / group"));
    assert!(!crate::land::set_test_failed(
        "CI failed: Suite go / check-test-linux"
    ));
    let st = |context: &str, created: &str| forgejo::Status {
        context: context.into(),
        status: "pending".into(),
        created: created.into(),
        ..Default::default()
    };
    let (ci, own) = crate::forgejo_read::split_queue(vec![
        st("merge-queue", "2026-12-06T10:00:00Z"),
        st("anvil", "2026-12-06T11:00:00Z"),
        st("Suite go / scope (pull_request)", "2026-12-06T10:00:00Z"),
    ]);
    assert_eq!(ci.len(), 1);
    assert_eq!(own.map(|s| s.context), Some("anvil".to_string()));
}

#[test]
fn a_stop_in_anvils_words_names_the_set() {
    let c = serve(set_site("CI failed: anvil / group"));
    let stop = queue_stop(&c, &r("o/app", 5)).unwrap();
    assert!(!stop.set.is_empty(), "{stop:?}");
}

// A bare owner/repo is GitHub's, but ordos and ix are Forgejo's alone.
#[test]
fn a_bare_forgejo_only_owner_names_forgejo() {
    let host = |s: &str| crate::gh::repo_ref(s).map(|(_, h)| h);
    assert_eq!(host("ordos/kb"), Some(forgejo::HOST.to_string()));
    assert_eq!(host("ix/kb"), Some(forgejo::HOST.to_string()));
    assert_eq!(host("romaine-life/anvil"), Some(String::new()));
    assert_eq!(host("nelsong6/forgejo"), Some(String::new()));
    assert_eq!(
        host("https://forgejo.romaine.life/romaine-life/anvil"),
        Some(forgejo::HOST.to_string())
    );
}
