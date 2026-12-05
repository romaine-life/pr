//! The caller's world (world.go): the pane the caller runs in, the hold option on its tab,
//! and a link handed to the PC. The world finds the caller from the tool's own process, so
//! nothing here reads the environment or names a world. Tests give their own.

use std::sync::{Arc, Mutex, OnceLock, RwLock, mpsc};
use std::time::Duration;

use at_language as lang;

/// How long the world gets to answer a connect or a request, as the Go bounds each by its
/// worldWait: a world that doesn't answer in time is treated as no world, and a request it
/// doesn't answer is given up, as Go's context ends it.
const WORLD_WAIT: Duration = Duration::from_secs(5);

/// Runs f on its own thread and waits WORLD_WAIT for its answer; None when it didn't come.
/// A call that outlives the wait finishes on its thread with nobody waiting.
fn within<T: Send + 'static>(f: impl FnOnce() -> T + Send + 'static) -> Option<T> {
    let (tx, rx) = mpsc::sync_channel(1);
    std::thread::spawn(move || {
        let _ = tx.send(f());
    });
    rx.recv_timeout(WORLD_WAIT).ok()
}

/// What pr asks of the caller's world: the three requests the Go sends.
pub trait CallerWorld: Send {
    /// The pane the world finds the caller in, "%N", or "" when it runs in none.
    fn pane(&self) -> String;
    /// Puts `label` in option `name` of the window the world finds the caller in.
    fn set_tab_option(&self, name: &str, label: &str);
    /// Hands `argv` to the PC, outside the world (OutsideOpen).
    fn open_outside(&self, argv: Vec<String>);
}

/// Connects to the world the caller runs in; None outside one.
pub type Connect = Arc<dyn Fn() -> Option<Box<dyn CallerWorld>> + Send + Sync>;

static CONNECT: RwLock<Option<Connect>> = RwLock::new(None);

/// Stands in for the world, as Go's tests set `connectWorld`; None puts the real one back.
/// The caller's pane is asked again after.
pub fn set_connect(f: Option<Connect>) {
    *CONNECT.write().unwrap_or_else(|e| e.into_inner()) = f;
    *PANE
        .get_or_init(|| Mutex::new(None))
        .lock()
        .unwrap_or_else(|e| e.into_inner()) = None;
}

/// The real world, through the language.
struct Real {
    world: Arc<Mutex<lang::World>>,
    pane: Option<u32>,
}

fn caller_target() -> lang::Target {
    lang::Target {
        target: Some(lang::target::Target::Caller(lang::Caller {})),
    }
}

impl CallerWorld for Real {
    fn pane(&self) -> String {
        self.pane.map_or(String::new(), |p| format!("%{p}"))
    }

    fn set_tab_option(&self, name: &str, label: &str) {
        let req = lang::OptionSet {
            scope: lang::OptionScope::Tab as i32,
            target: Some(caller_target()),
            name: name.to_string(),
            value: Some(lang::Value {
                value: Some(lang::value::Value::Text(label.to_string())),
            }),
            ..Default::default()
        };
        let world = self.world.clone();
        within(move || {
            let _ = world
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .option_set(req);
        });
    }

    fn open_outside(&self, argv: Vec<String>) {
        let req = lang::OutsideOpen {
            program: Some(lang::Program {
                argv,
                ..Default::default()
            }),
        };
        let world = self.world.clone();
        within(move || {
            let _ = world
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .outside_open(req);
        });
    }
}

impl Drop for Real {
    fn drop(&mut self) {
        // A request still running past its wait holds the world; it closes when that ends.
        if let Ok(w) = self.world.try_lock() {
            w.close();
        }
    }
}

/// Connects to the caller's world, or None outside one.
pub(crate) fn connect() -> Option<Box<dyn CallerWorld>> {
    let stand_in = CONNECT.read().unwrap_or_else(|e| e.into_inner()).clone();
    if let Some(f) = stand_in {
        return f();
    }
    let mine = within(lang::World::connect_caller)?.ok()?;
    Some(Box::new(Real {
        world: Arc::new(Mutex::new(mine.world)),
        pane: mine.pane,
    }))
}

static PANE: OnceLock<Mutex<Option<String>>> = OnceLock::new();

/// The pane this process runs in, or "" outside any pane or world. A process stays in the
/// pane it started in, so the world is asked once.
pub(crate) fn caller_pane() -> String {
    let mut pane = PANE
        .get_or_init(|| Mutex::new(None))
        .lock()
        .unwrap_or_else(|e| e.into_inner());
    if pane.is_none() {
        *pane = Some(connect().map_or(String::new(), |w| w.pane()));
    }
    pane.clone().unwrap_or_default()
}

/// The pane a record from session names. A record with no session changes no link
/// (records.Note), so the world is asked only when there is one.
pub(crate) fn session_pane(session: &str) -> String {
    if session.is_empty() {
        return String::new();
    }
    caller_pane()
}
