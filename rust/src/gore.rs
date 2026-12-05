//! Go's regexp as the `regex` crate: each pattern is compiled once, and written with Go's
//! ASCII classes spelled out (`[0-9]` for `\d`, `[\t\n\f\r ]` for `\s`), since the crate's
//! classes are Unicode's.

/// A pattern compiled once, as a Go package-level `regexp.MustCompile`.
macro_rules! re {
    ($pat:expr) => {{
        static RE: std::sync::OnceLock<regex::Regex> = std::sync::OnceLock::new();
        RE.get_or_init(|| regex::Regex::new($pat).expect("a Go pattern"))
    }};
}
pub(crate) use re;

/// Go's `regexp.QuoteMeta`.
pub(crate) fn quote_meta(s: &str) -> String {
    regex::escape(s)
}

/// Go's `regexp.FindStringSubmatch`'s groups, "" for one that didn't take part.
pub(crate) fn submatch(re: &regex::Regex, s: &str) -> Option<Vec<String>> {
    re.captures(s).map(|c| {
        (0..c.len())
            .map(|i| c.get(i).map_or(String::new(), |m| m.as_str().to_string()))
            .collect()
    })
}

/// Go's `strings.Fields` joined with nothing, as base64 text is read from gh: every space
/// Go's `unicode.IsSpace` knows taken out.
pub(crate) fn no_space(s: &str) -> String {
    gostrings::strings::fields(s).concat()
}

/// Go's `base64.StdEncoding.DecodeString`, which takes padding as required.
pub(crate) fn base64_std(s: &str) -> Option<Vec<u8>> {
    use base64::Engine;
    base64::engine::general_purpose::STANDARD.decode(s).ok()
}

/// Go's `base64.RawURLEncoding.EncodeToString`.
pub(crate) fn base64_raw_url(b: &[u8]) -> String {
    use base64::Engine;
    base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(b)
}

/// Go's `strconv.Atoi` where the Go ignores its error: 0 for what isn't a number, and Go's
/// clamped value for one out of range.
pub(crate) fn atoi(s: &str) -> i64 {
    clamped(s, gostrings::strconv::atoi(s))
}

/// Go's `strconv.ParseInt(s, 10, 64)` where the Go ignores its error, as [`atoi`].
pub(crate) fn parse_int(s: &str) -> i64 {
    clamped(s, gostrings::strconv::parse_int(s, 10, 64))
}

/// The value Go's ParseInt returns beside its error: the limit for a number out of range,
/// 0 for anything else.
fn clamped(s: &str, r: std::result::Result<i64, gostrings::strconv::NumError>) -> i64 {
    match r {
        Ok(n) => n,
        Err(e) if e.err == gostrings::strconv::NumErr::Range => {
            if s.starts_with('-') {
                i64::MIN
            } else {
                i64::MAX
            }
        }
        Err(_) => 0,
    }
}

/// Go's `strings.Cut`.
pub(crate) fn cut<'a>(s: &'a str, sep: &str) -> (&'a str, &'a str, bool) {
    match s.split_once(sep) {
        Some((a, b)) => (a, b, true),
        None => (s, "", false),
    }
}

/// Go's `path.Base` (slash-separated, never the host's).
pub(crate) fn path_base(p: &str) -> String {
    gopath::unix::base(p)
}

/// Go's `path.Dir`.
pub(crate) fn path_dir(p: &str) -> String {
    gopath::unix::dir(p)
}

/// Go's `path.Join`.
pub(crate) fn path_join(a: &str, b: &str) -> String {
    gopath::unix::join(&[a, b])
}

/// A Unix time as Go's `time.Parse(time.RFC3339, stamp)` reads it, 0 when it can't.
pub(crate) fn unix(stamp: &str) -> i64 {
    gotime::parse(gotime::RFC3339, stamp).map_or(0, |t| t.unix_secs())
}

/// Go's `time.Now().Unix()`.
pub(crate) fn now_unix() -> i64 {
    gotime::Time::now().unix_secs()
}

/// Go's `time.Now().Format(layout)`, in the PC's zone.
pub(crate) fn now_format(layout: &str) -> String {
    gotime::Time::now().local().format(layout)
}

/// Go's `fmt.Fprintf(w, ...)`, whose error the Go never reads.
macro_rules! say {
    ($w:expr, $($arg:tt)*) => {{
        let _ = std::io::Write::write_fmt($w, format_args!($($arg)*));
    }};
}
pub(crate) use say;

/// Go's `strings.TrimSpace` to an owned string.
pub(crate) fn trim(s: &str) -> String {
    gostrings::strings::trim_space(s).to_string()
}

/// Go's `string(b)` of a program's output.
pub(crate) fn text(b: &[u8]) -> String {
    String::from_utf8_lossy(b).into_owned()
}
