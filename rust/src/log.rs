//! Where this package's few log lines go (log.go): stderr for a pull-request subcommand,
//! strip-owner's log once strip-owner points it there (AHT-204).

use std::sync::RwLock;

static LOG: RwLock<Option<logline::Logger>> = RwLock::new(None);

/// Points the package's log lines at `logger`, as strip-owner sets Go's `pr.Log`.
pub fn set_log(logger: logline::Logger) {
    *LOG.write().unwrap_or_else(|e| e.into_inner()) = Some(logger);
}

/// Go's `Log.Warn(msg, key, value, ...)`: to the logger set, else to stderr as Go's
/// `logline.New(os.Stderr)` writes it.
pub fn warn(msg: &str, fields: &[(&str, &dyn std::fmt::Display)]) {
    let log = LOG.read().unwrap_or_else(|e| e.into_inner());
    match &*log {
        Some(l) => l.warn(msg, fields),
        None => {
            let now = chrono::Local::now().fixed_offset();
            eprintln!(
                "{}",
                logline::format(now, std::process::id(), logline::Level::Warn, msg, fields)
            );
        }
    }
}

/// Go's `pr.Log` read: whether a logger was set.
pub fn log() -> bool {
    LOG.read().unwrap_or_else(|e| e.into_inner()).is_some()
}
