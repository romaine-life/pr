//! The hold (hold.go): while a tool that holds runs, the Claude Code or Codex session in
//! its world window is waiting on it, not finished, so the Stop hook plays no done sound and
//! leaves the window's tab colour (HOMECFG-102). strip-owner owns it (records.Hold): the
//! tool holds a connection to it while it runs, and the hold ends with the connection,
//! however the tool ends (AHT-69). Outside a session or a pane there is none, and
//! CLAUDE_WAIT=off skips it.

use std::sync::{Arc, Mutex};

use crate::note::current_session;
use crate::world::connect;

pub(crate) const HOLD_OPTION: &str = "@claude-hold";

/// What lets the hold go: calling it, or dropping it.
pub struct Release(Option<Box<dyn FnOnce() + Send>>);

impl Release {
    fn none() -> Release {
        Release(None)
    }

    /// Lets the hold go.
    pub fn release(mut self) {
        if let Some(f) = self.0.take() {
            f();
        }
    }
}

impl Drop for Release {
    fn drop(&mut self) {
        if let Some(f) = self.0.take() {
            f();
        }
    }
}

/// Holds this session's window until released. Interrupting the tool lets go too.
pub fn hold(label: &str) -> Release {
    let session = current_session();
    if session.is_empty() || std::env::var("CLAUDE_WAIT").as_deref() == Ok("off") {
        return Release::none();
    }
    let Some(w) = connect() else {
        return Release::none();
    };
    if w.pane().is_empty() {
        return Release::none();
    }
    let Ok(held) = strip_protocol::hold(&session, label) else {
        return Release::none();
    };
    // strip-owner puts the hold on the window as its records change, a moment later; the
    // turn that started this tool may end sooner, so the window shows it now. Only
    // strip-owner takes it off.
    w.set_tab_option(HOLD_OPTION, label);
    drop(w);
    let held = Arc::new(Mutex::new(Some(held)));
    let on_interrupt = held.clone();
    interrupt::on_interrupt(Box::new(move || {
        if let Some(h) = on_interrupt
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .take()
        {
            h.release();
        }
        std::process::exit(130);
    }));
    Release(Some(Box::new(move || {
        interrupt::clear();
        if let Some(h) = held.lock().unwrap_or_else(|e| e.into_inner()).take() {
            h.release();
        }
    })))
}

/// Puts a wait strip-owner already records on this session's window at once, for the same
/// reason hold does.
pub(crate) fn show_hold(label: &str) {
    if current_session().is_empty() || std::env::var("CLAUDE_WAIT").as_deref() == Ok("off") {
        return;
    }
    if let Some(w) = connect() {
        w.set_tab_option(HOLD_OPTION, label);
    }
}

/// Go's `signal.Notify(c, os.Interrupt)` and `signal.Stop`: one handler for Ctrl-C while a
/// hold is held.
mod interrupt {
    use std::sync::Mutex;

    type Handler = Box<dyn FnOnce() + Send>;

    static HANDLER: Mutex<Option<Handler>> = Mutex::new(None);

    pub(super) fn on_interrupt(f: Handler) {
        *HANDLER.lock().unwrap_or_else(|e| e.into_inner()) = Some(f);
        install();
    }

    pub(super) fn clear() {
        HANDLER.lock().unwrap_or_else(|e| e.into_inner()).take();
    }

    fn fire() {
        let f = HANDLER.lock().unwrap_or_else(|e| e.into_inner()).take();
        if let Some(f) = f {
            f();
        }
    }

    #[cfg(windows)]
    fn install() {
        use std::sync::Once;
        static ONCE: Once = Once::new();
        unsafe extern "system" fn handler(ctrl: u32) -> i32 {
            // CTRL_C_EVENT and CTRL_BREAK_EVENT are Go's os.Interrupt on Windows.
            if ctrl == 0 || ctrl == 1 {
                let waiting = HANDLER.lock().map(|h| h.is_some()).unwrap_or(false);
                if waiting {
                    fire();
                    return 1;
                }
            }
            0
        }
        unsafe extern "system" {
            fn SetConsoleCtrlHandler(
                handler: Option<unsafe extern "system" fn(u32) -> i32>,
                add: i32,
            ) -> i32;
        }
        ONCE.call_once(|| unsafe {
            SetConsoleCtrlHandler(Some(handler), 1);
        });
    }

    #[cfg(unix)]
    fn install() {
        use std::sync::Once;
        static ONCE: Once = Once::new();
        extern "C" fn handler(_: i32) {
            std::thread::spawn(fire);
        }
        unsafe extern "C" {
            fn signal(sig: i32, handler: extern "C" fn(i32)) -> usize;
        }
        ONCE.call_once(|| unsafe {
            signal(2, handler);
        });
    }
}
