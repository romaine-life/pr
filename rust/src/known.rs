//! Runs strip-owner already knows of (known.go).

use std::sync::{Arc, RwLock};

/// Answers what a run is from the events strip-owner has applied (AGT-44), so a read of a
/// PR inside strip-owner asks Forgejo only about a run no event has told of whole. None in
/// any other process, which asks Forgejo.
pub type KnownRun = Arc<dyn Fn(&str, i64) -> Option<forgejo::Run> + Send + Sync>;

static KNOWN_RUN: RwLock<Option<KnownRun>> = RwLock::new(None);

/// Sets Go's `KnownRun`.
pub fn set_known_run(f: Option<KnownRun>) {
    *KNOWN_RUN.write().unwrap_or_else(|e| e.into_inner()) = f;
}

/// The run numbered number in repo, from KnownRun when it knows it.
pub(crate) fn lookup_run(
    c: &forgejo::Client,
    repo: &str,
    number: i64,
) -> crate::Result<forgejo::Run> {
    let known = KNOWN_RUN.read().unwrap_or_else(|e| e.into_inner()).clone();
    if let Some(f) = known
        && let Some(r) = f(repo, number)
    {
        return Ok(r);
    }
    Ok(c.run(repo, number)?)
}
