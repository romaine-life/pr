//! pr's errors: a text worded as the Go's, and what kind of failure it is, as the Go tells
//! them apart with errors.Is (forgejo's sentinels, ErrTimedOut, ErrClosed, ErrApplyFailed,
//! ErrNotGreen). A wrapped error (Go's fmt.Errorf with %w) keeps its kind.

use std::fmt;

/// What kind of failure an [`Error`] is.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    /// One of forgejo-api's sentinels (`errors.Is(err, forgejo.ErrNotFound)` and the rest).
    Forgejo(forgejo::Kind),
    /// Go's `ErrTimedOut`.
    TimedOut,
    /// Go's `ErrClosed`.
    Closed,
    /// Go's `ErrApplyFailed`.
    ApplyFailed,
    /// Go's `ErrNotGreen`.
    NotGreen,
    /// Go's `ErrLinearNotSignedIn`.
    LinearNotSignedIn,
    /// Go's `ErrNoCI`.
    NoCi,
    /// Anything else.
    Other,
}

/// A failure, worded as the Go words it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Error {
    kind: Kind,
    text: String,
}

pub type Result<T> = std::result::Result<T, Error>;

impl Error {
    /// Go's `errors.New(text)`.
    pub fn new(text: impl Into<String>) -> Error {
        Error {
            kind: Kind::Other,
            text: text.into(),
        }
    }

    /// An error of `kind`.
    pub fn of(kind: Kind, text: impl Into<String>) -> Error {
        Error {
            kind,
            text: text.into(),
        }
    }

    pub fn kind(&self) -> Kind {
        self.kind
    }

    /// Go's `errors.Is(err, sentinel)`.
    pub fn is(&self, kind: Kind) -> bool {
        self.kind == kind
    }

    /// `errors.Is(err, forgejo.ErrX)`.
    pub fn is_forgejo(&self, kind: forgejo::Kind) -> bool {
        self.kind == Kind::Forgejo(kind)
    }

    /// Go's `fmt.Errorf(prefix+"%w", err)`: the text after `prefix`, the kind kept.
    pub fn wrap(self, prefix: impl fmt::Display) -> Error {
        Error {
            kind: self.kind,
            text: format!("{prefix}{}", self.text),
        }
    }

    /// Go's `fmt.Errorf("%w"+suffix, err)`.
    pub fn then(self, suffix: impl fmt::Display) -> Error {
        Error {
            kind: self.kind,
            text: format!("{}{suffix}", self.text),
        }
    }

    /// Go's `ErrTimedOut`.
    pub fn timed_out() -> Error {
        Error::of(Kind::TimedOut, "timed out")
    }

    /// Go's `ErrClosed`.
    pub fn closed() -> Error {
        Error::of(Kind::Closed, "closed without merge")
    }

    /// Go's `ErrApplyFailed`.
    pub fn apply_failed() -> Error {
        Error::of(Kind::ApplyFailed, "apply failed")
    }

    /// Go's `ErrNoCI`: a head on a repo that runs CI where no check ever reported.
    pub fn no_ci() -> Error {
        Error::of(Kind::NoCi, "no CI reported")
    }

    /// Go's `ErrLinearNotSignedIn`.
    pub fn linear_not_signed_in() -> Error {
        Error::of(
            Kind::LinearNotSignedIn,
            "not signed in to Linear; run `pull-request linear login`",
        )
    }

    /// Go's `ErrNotGreen`.
    pub fn not_green() -> Error {
        Error::of(Kind::NotGreen, "CI did not pass")
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.text)
    }
}

impl std::error::Error for Error {}

impl From<forgejo::Error> for Error {
    fn from(e: forgejo::Error) -> Error {
        let kind = match e.kind() {
            forgejo::Kind::Other => Kind::Other,
            k => Kind::Forgejo(k),
        };
        Error {
            kind,
            text: e.to_string(),
        }
    }
}

impl From<strip_protocol::Error> for Error {
    fn from(e: strip_protocol::Error) -> Error {
        Error::new(e.to_string())
    }
}

impl From<gojson::Error> for Error {
    fn from(e: gojson::Error) -> Error {
        Error::new(e.to_string())
    }
}

impl From<std::io::Error> for Error {
    fn from(e: std::io::Error) -> Error {
        Error::new(goos::text(&e))
    }
}
