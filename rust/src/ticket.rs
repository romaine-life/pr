//! The work-package rule for a PR's description (ticket.go; HOMECFG-46, HOMECFG-56): it
//! links its OpenProject work package by project-based ID, and that work package exists.
//! Kept here with the pr tools, which keep it as they open or edit a PR (pull-request create
//! and edit), rather than in owner-guard, which no longer opens PRs itself.

use std::sync::{Arc, RwLock};

fn ticket_url() -> &'static regex::Regex {
    static RE: std::sync::OnceLock<regex::Regex> = std::sync::OnceLock::new();
    RE.get_or_init(|| {
        regex::Regex::new(&format!(
            r"{}/wp/([A-Z][A-Z0-9_]*-[0-9]+)(?-u:\b)",
            regex::escape(authclient::OPENPROJECT_URL)
        ))
        .expect("a Go pattern")
    })
}

fn no_ticket() -> String {
    format!(
        "a PR's description must link its OpenProject work package by its project-based ID ({}/wp/HOMECFG-53); file one first if there is none",
        authclient::OPENPROJECT_URL
    )
}

/// Says why a work package can't be taken, "" when OpenProject has it.
pub type LookUp = Arc<dyn Fn(&str) -> String + Send + Sync>;

static LOOK_UP: RwLock<Option<LookUp>> = RwLock::new(None);

/// Stands in for OpenProject, as Go's tests set `lookUpTicket`.
pub fn set_look_up(f: Option<LookUp>) {
    *LOOK_UP.write().unwrap_or_else(|e| e.into_inner()) = f;
}

gojson::go_struct! {
    struct Found as "struct { DisplayID string \"json:\\\"displayId\\\"\" }" {
        pub display_id: String = "displayId" as "string",
    }
}

/// "" if OpenProject has the work package; a refusal otherwise, including when OpenProject
/// can't be asked.
fn look_up_ticket(wp: &str) -> String {
    let stand_in = LOOK_UP.read().unwrap_or_else(|e| e.into_inner()).clone();
    if let Some(f) = stand_in {
        return f(wp);
    }
    let credentials = match authclient::read_openproject_credentials() {
        Ok(c) => c,
        Err(e) => return format!("can't check {wp}: {e}"),
    };
    let req = netclient::Request::new(
        "GET",
        &format!("{}/api/v3/work_packages/{wp}", authclient::OPENPROJECT_URL),
    )
    .header("Authorization", &format!("Bearer {}", credentials.token));
    let mut resp = match netclient::client().send(req) {
        Ok(r) => r,
        Err(e) => return format!("can't check {wp}: OpenProject didn't answer ({e})"),
    };
    if resp.status() == 404 {
        return format!("{wp} isn't a work package in OpenProject; file one first");
    }
    if resp.status() >= 400 {
        return format!("can't check {wp}: OpenProject answered {}", resp.status());
    }
    let mut body = Vec::new();
    let read_err = std::io::Read::read_to_end(resp.body(), &mut body)
        .err()
        .map(|e| e.to_string());
    let found: Found = match gojson::decode_first(&body, read_err.as_deref()) {
        Ok(f) => f,
        Err(e) => return format!("can't check {wp}: OpenProject didn't answer ({e})"),
    };
    if found.display_id != wp {
        return format!(
            "{wp} isn't a work package in OpenProject (it resolved to {})",
            found.display_id
        );
    }
    String::new()
}

/// The work packages linked in text, each once, in order.
pub(crate) fn ticket_ids(text: &str) -> Vec<String> {
    let mut ids: Vec<String> = Vec::new();
    for c in ticket_url().captures_iter(text) {
        let id = c[1].to_string();
        if !ids.contains(&id) {
            ids.push(id);
        }
    }
    ids
}

/// The work-package rule for a PR description given whole: it must link a work package
/// that exists in OpenProject. It returns why not, or "".
pub fn ticket_problem(body: &str) -> String {
    let ids = ticket_ids(body);
    if ids.is_empty() {
        return no_ticket();
    }
    for wp in ids {
        let reason = look_up_ticket(&wp);
        if !reason.is_empty() {
            return reason;
        }
    }
    String::new()
}
