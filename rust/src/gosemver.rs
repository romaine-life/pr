//! golang.org/x/mod/semver's IsValid and Compare (v0.42.0, the version pr's Go takes), as
//! deliver.go compares module versions: step for step, over bytes.

use std::cmp::Ordering;

#[derive(Default)]
struct Parsed<'a> {
    major: &'a [u8],
    minor: &'a [u8],
    patch: &'a [u8],
    prerelease: &'a [u8],
}

fn parse(v: &[u8]) -> Option<Parsed<'_>> {
    if v.first() != Some(&b'v') {
        return None;
    }
    let mut p = Parsed::default();
    let (major, mut v) = parse_int(&v[1..])?;
    p.major = major;
    if v.is_empty() {
        (p.minor, p.patch) = (b"0", b"0");
        return Some(p);
    }
    if v[0] != b'.' {
        return None;
    }
    let (minor, rest) = parse_int(&v[1..])?;
    (p.minor, v) = (minor, rest);
    if v.is_empty() {
        p.patch = b"0";
        return Some(p);
    }
    if v[0] != b'.' {
        return None;
    }
    let (patch, rest) = parse_int(&v[1..])?;
    (p.patch, v) = (patch, rest);
    if v.first() == Some(&b'-') {
        let (pre, rest) = parse_prerelease(v)?;
        (p.prerelease, v) = (pre, rest);
    }
    if v.first() == Some(&b'+') {
        let (_, rest) = parse_build(v)?;
        v = rest;
    }
    if !v.is_empty() {
        return None;
    }
    Some(p)
}

fn parse_int(v: &[u8]) -> Option<(&[u8], &[u8])> {
    if v.is_empty() || !v[0].is_ascii_digit() {
        return None;
    }
    let mut i = 1;
    while i < v.len() && v[i].is_ascii_digit() {
        i += 1;
    }
    if v[0] == b'0' && i != 1 {
        return None;
    }
    Some((&v[..i], &v[i..]))
}

fn parse_prerelease(v: &[u8]) -> Option<(&[u8], &[u8])> {
    if v.first() != Some(&b'-') {
        return None;
    }
    let (mut i, mut start) = (1, 1);
    while i < v.len() && v[i] != b'+' {
        if !is_ident_char(v[i]) && v[i] != b'.' {
            return None;
        }
        if v[i] == b'.' {
            if start == i || is_bad_num(&v[start..i]) {
                return None;
            }
            start = i + 1;
        }
        i += 1;
    }
    if start == i || is_bad_num(&v[start..i]) {
        return None;
    }
    Some((&v[..i], &v[i..]))
}

fn parse_build(v: &[u8]) -> Option<(&[u8], &[u8])> {
    if v.first() != Some(&b'+') {
        return None;
    }
    let (mut i, mut start) = (1, 1);
    while i < v.len() {
        if !is_ident_char(v[i]) && v[i] != b'.' {
            return None;
        }
        if v[i] == b'.' {
            if start == i {
                return None;
            }
            start = i + 1;
        }
        i += 1;
    }
    if start == i {
        return None;
    }
    Some((&v[..i], &v[i..]))
}

fn is_ident_char(c: u8) -> bool {
    c.is_ascii_alphanumeric() || c == b'-'
}

fn is_bad_num(v: &[u8]) -> bool {
    let i = v.iter().take_while(|c| c.is_ascii_digit()).count();
    i == v.len() && i > 1 && v[0] == b'0'
}

fn is_num(v: &[u8]) -> bool {
    v.iter().all(|c| c.is_ascii_digit())
}

fn compare_int(x: &[u8], y: &[u8]) -> Ordering {
    if x == y {
        return Ordering::Equal;
    }
    x.len().cmp(&y.len()).then(x.cmp(y))
}

fn next_ident(x: &[u8]) -> (&[u8], &[u8]) {
    let i = x.iter().position(|&c| c == b'.').unwrap_or(x.len());
    (&x[..i], &x[i..])
}

fn compare_prerelease(mut x: &[u8], mut y: &[u8]) -> Ordering {
    if x == y {
        return Ordering::Equal;
    }
    if x.is_empty() {
        return Ordering::Greater;
    }
    if y.is_empty() {
        return Ordering::Less;
    }
    while !x.is_empty() && !y.is_empty() {
        let (dx, rx) = next_ident(&x[1..]);
        let (dy, ry) = next_ident(&y[1..]);
        (x, y) = (rx, ry);
        if dx != dy {
            let (ix, iy) = (is_num(dx), is_num(dy));
            if ix != iy {
                return if ix {
                    Ordering::Less
                } else {
                    Ordering::Greater
                };
            }
            if ix && dx.len() != dy.len() {
                return dx.len().cmp(&dy.len());
            }
            return dx.cmp(dy);
        }
    }
    if x.is_empty() {
        Ordering::Less
    } else {
        Ordering::Greater
    }
}

/// Go's `semver.IsValid`.
pub(crate) fn is_valid(v: &str) -> bool {
    parse(v.as_bytes()).is_some()
}

/// Go's `semver.Compare`, an invalid version being less than any valid one.
pub(crate) fn compare(v: &str, w: &str) -> Ordering {
    match (parse(v.as_bytes()), parse(w.as_bytes())) {
        (None, None) => Ordering::Equal,
        (None, Some(_)) => Ordering::Less,
        (Some(_), None) => Ordering::Greater,
        (Some(pv), Some(pw)) => compare_int(pv.major, pw.major)
            .then_with(|| compare_int(pv.minor, pw.minor))
            .then_with(|| compare_int(pv.patch, pw.patch))
            .then_with(|| compare_prerelease(pv.prerelease, pw.prerelease)),
    }
}
