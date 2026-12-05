//! Which of a GitHub repo's workflows a push to a PR starts (workflows.go).

use std::collections::BTreeMap;

use crate::Result;
use crate::gh::{gh_json, gh_optional};
use crate::gore::{base64_std, cut, no_space, re, text};

/// The shape of a repo's own workflow file, the only kind read back onto gh's command line.
fn workflow_path(p: &str) -> bool {
    re!(r"^\.github/workflows/[A-Za-z0-9._-]+\.ya?ml$").is_match(p)
}

gojson::go_struct! {
    struct WorkflowEntry as "struct { Path string \"json:\\\"path\\\"\"; State string \"json:\\\"state\\\"\" }" {
        pub path: String = "path" as "string",
        pub state: String = "state" as "string",
    }
}

gojson::go_struct! {
    struct WorkflowList as "struct { Workflows []struct { Path string \"json:\\\"path\\\"\"; State string \"json:\\\"state\\\"\" } \"json:\\\"workflows\\\"\" }" {
        pub workflows: Vec<WorkflowEntry> = "workflows" as "[]struct { Path string \"json:\\\"path\\\"\"; State string \"json:\\\"state\\\"\" }",
    }
}

/// The repo's active workflow files, at the head, that a push to a PR into base starts a
/// run of. GitHub can take minutes to create those runs, and no API says one is coming, so
/// the files are the only notice. A trigger this can't decide (a path filter, a glob it
/// doesn't read) isn't expected: the wait falls back to the checks.
pub(crate) fn expected_workflows(repo: &str, sha: &str, base: &str) -> Result<Vec<String>> {
    let list: WorkflowList = gh_json(&[
        "api",
        &format!("repos/{repo}/actions/workflows?per_page=100"),
    ])?;
    let mut want = Vec::new();
    for w in list.workflows {
        if w.state != "active" || !workflow_path(&w.path) {
            continue;
        }
        let Some(raw) = gh_optional(&[
            "api",
            &format!("repos/{repo}/contents/{}?ref={sha}", w.path),
            "--jq",
            ".content",
        ]) else {
            continue;
        };
        if let Some(t) = base64_std(&no_space(&text(&raw)))
            && runs_on_pr(&String::from_utf8_lossy(&t), base)
        {
            want.push(w.path);
        }
    }
    Ok(want)
}

/// An event's filters: key to values. A key present with no values is Go's nil slice.
pub(crate) type Filters = BTreeMap<String, Vec<String>>;
pub(crate) type Events = BTreeMap<String, Filters>;

/// Whether a workflow's `on:` starts a run when a PR into base is opened or pushed to.
pub(crate) fn runs_on_pr(text: &str, base: &str) -> bool {
    let Some(events) = on_events(text) else {
        return false;
    };
    for ev in ["pull_request", "pull_request_target"] {
        let Some(filters) = events.get(ev) else {
            continue;
        };
        if !readable(filters) {
            continue;
        }
        if let Some(types) = filters.get("types")
            && !types
                .iter()
                .any(|t| t == "opened" || t == "synchronize" || t == "reopened")
        {
            continue;
        }
        if let Some(branches) = filters.get("branches") {
            let (hit, known) = matches_any(branches, base);
            if !known || !hit {
                continue;
            }
        }
        if let Some(branches) = filters.get("branches-ignore") {
            let (hit, known) = matches_any(branches, base);
            if !known || hit {
                continue;
            }
        }
        return true;
    }
    false
}

/// A PR trigger filtered only on what runs_on_pr decides: types and branches. A path filter
/// turns on the PR's whole diff against the base, and "?" is a filter on_events couldn't
/// read.
fn readable(filters: &Filters) -> bool {
    filters
        .keys()
        .all(|k| k == "types" || k == "branches" || k == "branches-ignore")
}

/// Matches a branch against GitHub's filter globs; known is false for a glob with more
/// than * and **.
pub(crate) fn matches_any(globs: &[String], branch: &str) -> (bool, bool) {
    let mut hit = false;
    for g in globs {
        if g.contains(['?', '+', '[', ']', '!']) {
            return (false, false);
        }
        let re = regex::escape(g).replace(r"\*\*", "\x00");
        let re = re.replace(r"\*", "[^/]*");
        let re = re.replace('\x00', ".*");
        if regex::Regex::new(&format!("^{re}$")).is_ok_and(|r| r.is_match(branch)) {
            hit = true;
        }
    }
    (hit, true)
}

/// Reads a workflow's `on:` as each event and its filters (key to values), in the block
/// and flow shapes GitHub's docs use. None for a shape it doesn't read.
pub(crate) fn on_events(text: &str) -> Option<Events> {
    let mut lines: Vec<String> = Vec::new();
    for l in text.split('\n') {
        let mut l = l;
        if let Some(i) = l.find(" #") {
            l = &l[..i];
        }
        let l = if gostrings::strings::trim_space(l).starts_with('#') {
            ""
        } else {
            l
        };
        lines.push(l.trim_end_matches([' ', '\t', '\r']).to_string());
    }
    let mut events = Events::new();
    for (i, l) in lines.iter().enumerate() {
        let (key, rest, is_key) = cut(l, ":");
        if !is_key || indent(l) != 0 || unquote(key) != "on" {
            continue;
        }
        let rest = gostrings::strings::trim_space(rest);
        if !rest.is_empty() {
            let (names, ok) = flow_list(rest);
            for n in names {
                events.insert(n, Filters::new());
            }
            return ok.then_some(events);
        }
        // The block under on: is events at one indent, each with its filters beneath.
        let mut event = String::new();
        let mut filter = String::new();
        let mut ev_indent: isize = -1;
        for l in &lines[i + 1..] {
            if l.is_empty() {
                continue;
            }
            let (inn, t) = (indent(l) as isize, gostrings::strings::trim_space(l));
            if inn == 0 {
                break;
            }
            if ev_indent < 0 {
                ev_indent = inn;
            }
            if inn < ev_indent {
                return None;
            } else if inn == ev_indent {
                filter.clear();
                if let Some(item) = t.strip_prefix("- ") {
                    event = unquote(item);
                    events.insert(event.clone(), Filters::new());
                    continue;
                }
                let (k, v, _) = cut(t, ":");
                event = unquote(k);
                events.insert(event.clone(), Filters::new());
                let v = gostrings::strings::trim_space(v);
                if !v.is_empty() && v != "{}" && v != "null" {
                    events
                        .get_mut(&event)
                        .expect("event")
                        .insert("?".into(), Vec::new());
                }
            } else if event.is_empty() {
                return None;
            } else if !event.starts_with("pull_request") && event != "push" {
                // Only a PR or push event's filters are read; another's can be any YAML.
            } else {
                let filters = events.get_mut(&event).expect("event");
                if let Some(item) = t.strip_prefix("- ")
                    && !filter.is_empty()
                {
                    filters
                        .entry(filter.clone())
                        .or_default()
                        .push(unquote(item));
                    continue;
                }
                let (k, v, is_key) = cut(t, ":");
                if !is_key {
                    filters.insert("?".into(), Vec::new());
                    continue;
                }
                filter = unquote(k);
                filters.insert(filter.clone(), Vec::new());
                let v = gostrings::strings::trim_space(v);
                if !v.is_empty() {
                    let (values, ok) = flow_list(v);
                    if !ok {
                        filters.insert("?".into(), Vec::new());
                    }
                    filters.insert(filter.clone(), values);
                }
            }
        }
        return Some(events);
    }
    None
}

/// Reads `a` or `[a, 'b']`.
pub(crate) fn flow_list(s: &str) -> (Vec<String>, bool) {
    if s.starts_with('{') {
        return (Vec::new(), false);
    }
    let mut inner = s;
    if let Some(rest) = s.strip_prefix('[') {
        match rest.strip_suffix(']') {
            Some(i) => inner = i,
            None => return (Vec::new(), false),
        }
    }
    let mut out = Vec::new();
    for v in inner.split(',') {
        let v = unquote(v);
        if !v.is_empty() {
            out.push(v);
        }
    }
    (out, true)
}

pub(crate) fn unquote(s: &str) -> String {
    gostrings::strings::trim_space(s)
        .trim_matches(['"', '\''])
        .to_string()
}

pub(crate) fn indent(l: &str) -> usize {
    l.len() - l.trim_start_matches(' ').len()
}
