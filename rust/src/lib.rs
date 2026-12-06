//! The pr tools (pull-request status, watch, ready, apply-watch, manual-apply, merge-watch
//! and linear) and the hold they take: one fixed read of a pull request's state, waits on
//! its CI, its hand-over, a loop keeping open PRs fresh, following a merged PR to delivered
//! or through its apply, and the strip's record of each. The Go package
//! forgejo.romaine.life/ordos/pr in Rust, one module per Go file, each function ported as
//! the Go has it: its answers, its writes and its error wording.

mod error;
pub use error::{Error, Kind, Result};

pub mod apply;
pub mod checks;
pub mod ciload;
pub mod ciqueue;
pub mod cli;
pub mod commit;
pub mod deliver;
pub mod delivered;
pub mod forgejo_read;
pub mod fresh;
pub mod gh;
pub mod github;
pub mod github_land;
pub mod hold;
pub mod known;
pub mod land;
pub mod linear;
pub mod log;
pub mod logs;
pub mod merge;
pub mod note;
pub mod pcs;
pub mod pcwords;
pub mod queue;
pub mod ready;
pub mod releaserun;
pub mod rerun;
pub mod runners;
pub mod skipped;
pub mod status;
pub mod ticket;
pub mod times;
pub mod watch;
pub mod workflows;
pub mod world;

#[cfg(test)]
mod compare;
#[cfg(test)]
mod compare_deliver;
#[cfg(test)]
mod compare_http;
mod gore;
mod gosemver;
mod goyaml;
#[cfg(test)]
mod pcs_test;
#[cfg(test)]
mod sets_test;
