//! What skipped.go asks of gopkg.in/yaml.v3: `yaml.Unmarshal` of a workflow file into its
//! workflowDoc (jobs, each with a name, an `if` and `needs` kept as yaml.Node, and a
//! `uses`). go-yaml is a port of libyaml, so the file is read by libyaml itself
//! (libyaml-rs, libyaml transpiled to Rust) into go-yaml's nodes, then decoded by
//! go-yaml's own rules for these types: its tags and resolution of plain scalars, null
//! leaving a string as it was, duplicate keys refused, merge keys, aliases, and its error
//! wording ("yaml: line N: ...", "yaml: unmarshal errors:\n  line N: cannot unmarshal ...").
//!
//! Not carried over: go-yaml's comment scanning (it keeps comments on nodes, which
//! skipped.go never reads) and its excessive-aliasing guard.

use std::collections::{HashMap, HashSet};
use std::mem::MaybeUninit;

use libyaml_rs as y;

pub(crate) const STR_TAG: &str = "!!str";
const SEQ_TAG: &str = "!!seq";
const MAP_TAG: &str = "!!map";
const NULL_TAG: &str = "!!null";
const BOOL_TAG: &str = "!!bool";
const INT_TAG: &str = "!!int";
const FLOAT_TAG: &str = "!!float";
const BINARY_TAG: &str = "!!binary";
const MERGE_TAG: &str = "!!merge";
const LONG_PREFIX: &str = "tag:yaml.org,2002:";

/// go-yaml's node kinds.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) enum Kind {
    #[default]
    Zero,
    Document,
    Sequence,
    Mapping,
    Scalar,
    Alias,
}

const STYLE_TAGGED: u32 = 1;
const STYLE_DOUBLE: u32 = 2;
const STYLE_SINGLE: u32 = 4;
const STYLE_LITERAL: u32 = 8;
const STYLE_FOLDED: u32 = 16;

/// A yaml.Node as skipped.go reads one: its kind, value and items.
#[derive(Clone, Debug, Default)]
pub(crate) struct Node {
    pub kind: Kind,
    pub tag: String,
    pub value: String,
    pub style: u32,
    pub line: i64,
    pub content: Vec<Node>,
    /// An alias's anchored node, by its place in the parse.
    alias: Option<usize>,
    /// This node's place in the parse, for its aliases.
    id: usize,
}

fn short_tag(tag: &str) -> String {
    match tag.strip_prefix(LONG_PREFIX) {
        Some(rest) if !tag.is_empty() => format!("!!{rest}"),
        _ => tag.to_string(),
    }
}

impl Node {
    fn indicated_string(&self) -> bool {
        self.kind == Kind::Scalar
            && (short_tag(&self.tag) == STR_TAG
                || (self.tag.is_empty() || self.tag == "!")
                    && self.style & (STYLE_SINGLE | STYLE_DOUBLE | STYLE_LITERAL | STYLE_FOLDED)
                        != 0)
    }

    fn short_tag_in(&self, nodes: &[Node]) -> String {
        if self.indicated_string() {
            return STR_TAG.into();
        }
        if self.tag.is_empty() || self.tag == "!" {
            return match self.kind {
                Kind::Mapping => MAP_TAG.into(),
                Kind::Sequence => SEQ_TAG.into(),
                Kind::Alias => self
                    .alias
                    .map_or(String::new(), |a| nodes[a].short_tag_in(nodes)),
                Kind::Scalar => resolve("", &self.value).0,
                _ => String::new(),
            };
        }
        short_tag(&self.tag)
    }
}

/// What a plain scalar resolves to, as far as decoding into strings and nodes needs.
#[derive(Clone, Debug, PartialEq)]
enum Resolved {
    Null,
    Text(String),
    Other,
}

/// go-yaml's resolve: a plain scalar's tag, and whether it is null.
fn resolve(tag: &str, value: &str) -> (String, Resolved) {
    let tag = short_tag(tag);
    let resolvable = matches!(
        tag.as_str(),
        "" | STR_TAG | BOOL_TAG | INT_TAG | FLOAT_TAG | NULL_TAG | "!!timestamp"
    );
    if !resolvable {
        return (tag, Resolved::Text(value.to_string()));
    }
    let hint = match value.as_bytes().first() {
        None => b'N',
        Some(b'+' | b'-') => b'S',
        Some(b'0'..=b'9') => b'D',
        Some(b'y' | b'Y' | b'n' | b'N' | b't' | b'T' | b'f' | b'F' | b'o' | b'O' | b'~') => b'M',
        Some(b'.') => b'.',
        Some(_) => 0,
    };
    if hint != 0 && tag != STR_TAG && tag != BINARY_TAG {
        match value {
            "true" | "True" | "TRUE" | "false" | "False" | "FALSE" => {
                return (BOOL_TAG.into(), Resolved::Other);
            }
            "" | "~" | "null" | "Null" | "NULL" => return (NULL_TAG.into(), Resolved::Null),
            ".nan" | ".NaN" | ".NAN" | ".inf" | ".Inf" | ".INF" | "+.inf" | "+.Inf" | "+.INF"
            | "-.inf" | "-.Inf" | "-.INF" => return (FLOAT_TAG.into(), Resolved::Other),
            "<<" => return (MERGE_TAG.into(), Resolved::Other),
            _ => {}
        }
        match hint {
            b'.' => {
                if value.parse::<f64>().is_ok() {
                    return (FLOAT_TAG.into(), Resolved::Other);
                }
            }
            b'D' | b'S' => {
                let plain = value.replace('_', "");
                if is_int(&plain) {
                    return (INT_TAG.into(), Resolved::Other);
                }
                let float =
                    crate::gore::re!(r"^[-+]?(\.[0-9]+|[0-9]+(\.[0-9]*)?)([eE][-+]?[0-9]+)?$");
                if float.is_match(&plain) && plain.parse::<f64>().is_ok() {
                    return (FLOAT_TAG.into(), Resolved::Other);
                }
                for (prefix, base) in [("0b", 2), ("-0b", 2), ("0o", 8), ("-0o", 8)] {
                    if let Some(rest) = plain.strip_prefix(prefix) {
                        let n = if prefix.starts_with('-') {
                            format!("-{rest}")
                        } else {
                            rest.to_string()
                        };
                        if i64::from_str_radix(&n, base).is_ok() {
                            return (INT_TAG.into(), Resolved::Other);
                        }
                        break;
                    }
                }
            }
            _ => {}
        }
    }
    (STR_TAG.into(), Resolved::Text(value.to_string()))
}

/// Whether a plain scalar (its underscores already dropped) is an integer as go-yaml reads
/// one with Go's `strconv.ParseInt` or `ParseUint` in base 0: an optional sign, then decimal
/// digits, or `0x`, `0o` (or a lone leading `0`) or `0b` and digits in that base, within 64
/// bits signed or, with no sign, unsigned.
fn is_int(s: &str) -> bool {
    let (sign, rest) = match s.as_bytes().first() {
        Some(b'-') => (Some('-'), &s[1..]),
        Some(b'+') => (Some('+'), &s[1..]),
        _ => (None, s),
    };
    let prefix = rest.get(..2).map(str::to_ascii_lowercase);
    let (radix, digits) = match prefix.as_deref() {
        Some("0x") => (16, &rest[2..]),
        Some("0o") => (8, &rest[2..]),
        Some("0b") => (2, &rest[2..]),
        _ if rest.len() > 1 && rest.starts_with('0') => (8, &rest[1..]),
        _ => (10, rest),
    };
    if digits.is_empty() || !digits.chars().all(|c| c.is_digit(radix)) {
        return false;
    }
    match (sign, u64::from_str_radix(digits, radix)) {
        (_, Err(_)) => false,
        (None, Ok(_)) => true,
        (Some('-'), Ok(n)) => n <= 1 << 63,
        (Some(_), Ok(n)) => n <= i64::MAX as u64,
    }
}

/// A libyaml parse, read event by event as go-yaml's parser reads it.
struct Parser {
    parser: Box<MaybeUninit<y::yaml_parser_t>>,
    event: Box<MaybeUninit<y::yaml_event_t>>,
    has_event: bool,
    _input: Vec<u8>,
    anchors: HashMap<String, usize>,
    /// Every node made so far, by its id, for aliases.
    nodes: Vec<Node>,
}

fn c_text(p: *const u8) -> String {
    if p.is_null() {
        return String::new();
    }
    // SAFETY: libyaml's strings are NUL-terminated and live as long as their event.
    let s = unsafe { std::ffi::CStr::from_ptr(p as *const std::ffi::c_char) };
    String::from_utf8_lossy(s.to_bytes()).into_owned()
}

impl Parser {
    fn new(b: &[u8]) -> Parser {
        let input = if b.is_empty() {
            b"\n".to_vec()
        } else {
            b.to_vec()
        };
        let mut parser = Box::new(MaybeUninit::<y::yaml_parser_t>::zeroed());
        // SAFETY: initialize fills the parser; the input outlives it, held in _input.
        unsafe {
            let _ = y::yaml_parser_initialize(parser.as_mut_ptr());
            y::yaml_parser_set_input_string(parser.as_mut_ptr(), input.as_ptr(), input.len() as _);
        }
        Parser {
            parser,
            event: Box::new(MaybeUninit::zeroed()),
            has_event: false,
            _input: input,
            anchors: HashMap::new(),
            nodes: Vec::new(),
        }
    }

    fn p(&self) -> &y::yaml_parser_t {
        // SAFETY: initialized in new.
        unsafe { self.parser.assume_init_ref() }
    }

    fn ev(&self) -> &y::yaml_event_t {
        // SAFETY: read only while has_event.
        unsafe { self.event.assume_init_ref() }
    }

    /// go-yaml's fail: the error's line, scanner errors counted from 1.
    fn fail(&self) -> String {
        let p = self.p();
        let scanner = p.error == y::YAML_SCANNER_ERROR;
        let mut line = 0;
        if p.context_mark.line != 0 {
            line = p.context_mark.line as i64 + i64::from(scanner);
        } else if p.problem_mark.line != 0 {
            line = p.problem_mark.line as i64 + i64::from(scanner);
        }
        let mut where_ = String::new();
        if line != 0 {
            where_ = format!("line {line}: ");
        }
        let problem = c_text(p.problem as *const u8);
        let msg = if problem.is_empty() {
            "unknown problem parsing YAML content".to_string()
        } else {
            problem
        };
        format!("yaml: {where_}{msg}")
    }

    fn read(&mut self) -> Result<(), String> {
        // SAFETY: the parser is initialized; the event is written by parse.
        let ok = unsafe { y::yaml_parser_parse(self.parser.as_mut_ptr(), self.event.as_mut_ptr()) };
        if ok.fail || self.p().error != y::YAML_NO_ERROR {
            return Err(self.fail());
        }
        self.has_event = true;
        Ok(())
    }

    fn peek(&mut self) -> Result<y::yaml_event_type_t, String> {
        if !self.has_event {
            self.read()?;
        }
        Ok(self.ev().type_)
    }

    fn expect(&mut self, e: y::yaml_event_type_t) -> Result<(), String> {
        if !self.has_event {
            self.read()?;
        }
        if self.ev().type_ == y::YAML_STREAM_END_EVENT {
            return Err("yaml: attempted to go past the end of stream; corrupted value?".into());
        }
        if self.ev().type_ != e {
            return Err(self.fail());
        }
        // SAFETY: the event was filled by parse and is deleted once.
        unsafe { y::yaml_event_delete(self.event.as_mut_ptr()) };
        self.has_event = false;
        Ok(())
    }

    fn node(&mut self, kind: Kind, default_tag: &str, tag: &str, value: &str) -> Node {
        let mut style = 0;
        let tag = if !tag.is_empty() && tag != "!" {
            style = STYLE_TAGGED;
            short_tag(tag)
        } else if !default_tag.is_empty() {
            default_tag.to_string()
        } else if kind == Kind::Scalar {
            resolve("", value).0
        } else {
            String::new()
        };
        let id = self.nodes.len();
        self.nodes.push(Node::default());
        Node {
            kind,
            tag,
            value: value.to_string(),
            style,
            line: self.ev().start_mark.line as i64 + 1,
            id,
            ..Default::default()
        }
    }

    fn anchor(&mut self, n: &Node, anchor: *const u8) {
        if !anchor.is_null() {
            self.anchors.insert(c_text(anchor), n.id);
        }
    }

    fn keep(&mut self, n: Node) -> Node {
        self.nodes[n.id] = n.clone();
        n
    }

    fn parse(&mut self) -> Result<Option<Node>, String> {
        match self.peek()? {
            y::YAML_SCALAR_EVENT => self.scalar().map(Some),
            y::YAML_ALIAS_EVENT => self.alias().map(Some),
            y::YAML_MAPPING_START_EVENT => self.mapping().map(Some),
            y::YAML_SEQUENCE_START_EVENT => self.sequence().map(Some),
            y::YAML_DOCUMENT_START_EVENT => self.document().map(Some),
            y::YAML_STREAM_END_EVENT => Ok(None),
            _ => Err("yaml: internal error: attempted to parse unknown event".into()),
        }
    }

    fn child(&mut self) -> Result<Node, String> {
        self.parse()?.ok_or_else(|| {
            "yaml: attempted to go past the end of stream; corrupted value?".to_string()
        })
    }

    fn document(&mut self) -> Result<Node, String> {
        let mut n = self.node(Kind::Document, "", "", "");
        self.expect(y::YAML_DOCUMENT_START_EVENT)?;
        n.content.push(self.child()?);
        self.expect(y::YAML_DOCUMENT_END_EVENT)?;
        Ok(self.keep(n))
    }

    fn alias(&mut self) -> Result<Node, String> {
        // SAFETY: an alias event's data is its alias.
        let anchor = c_text(unsafe { self.ev().data.alias.anchor });
        let mut n = self.node(Kind::Alias, "", "", &anchor);
        n.alias = self.anchors.get(&anchor).copied();
        if n.alias.is_none() {
            return Err(format!("yaml: unknown anchor '{anchor}' referenced"));
        }
        self.expect(y::YAML_ALIAS_EVENT)?;
        Ok(self.keep(n))
    }

    fn scalar(&mut self) -> Result<Node, String> {
        // SAFETY: a scalar event's data is its scalar.
        let s = unsafe { self.ev().data.scalar };
        let style = match s.style {
            y::YAML_DOUBLE_QUOTED_SCALAR_STYLE => STYLE_DOUBLE,
            y::YAML_SINGLE_QUOTED_SCALAR_STYLE => STYLE_SINGLE,
            y::YAML_LITERAL_SCALAR_STYLE => STYLE_LITERAL,
            y::YAML_FOLDED_SCALAR_STYLE => STYLE_FOLDED,
            _ => 0,
        };
        // SAFETY: value holds length bytes.
        let value = String::from_utf8_lossy(unsafe {
            std::slice::from_raw_parts(s.value, s.length as usize)
        })
        .into_owned();
        let tag = c_text(s.tag);
        let default_tag = if style == 0 {
            if value == "<<" { MERGE_TAG } else { "" }
        } else {
            STR_TAG
        };
        let mut n = self.node(Kind::Scalar, default_tag, &tag, &value);
        n.style |= style;
        self.anchor(&n, s.anchor);
        self.expect(y::YAML_SCALAR_EVENT)?;
        Ok(self.keep(n))
    }

    fn sequence(&mut self) -> Result<Node, String> {
        // SAFETY: a sequence start's data is its sequence.
        let s = unsafe { self.ev().data.sequence_start };
        let mut n = self.node(Kind::Sequence, SEQ_TAG, &c_text(s.tag), "");
        self.anchor(&n, s.anchor);
        self.keep(n.clone());
        self.expect(y::YAML_SEQUENCE_START_EVENT)?;
        while self.peek()? != y::YAML_SEQUENCE_END_EVENT {
            n.content.push(self.child()?);
        }
        self.expect(y::YAML_SEQUENCE_END_EVENT)?;
        Ok(self.keep(n))
    }

    fn mapping(&mut self) -> Result<Node, String> {
        // SAFETY: a mapping start's data is its mapping.
        let m = unsafe { self.ev().data.mapping_start };
        let mut n = self.node(Kind::Mapping, MAP_TAG, &c_text(m.tag), "");
        self.anchor(&n, m.anchor);
        self.keep(n.clone());
        self.expect(y::YAML_MAPPING_START_EVENT)?;
        while self.peek()? != y::YAML_MAPPING_END_EVENT {
            n.content.push(self.child()?);
            n.content.push(self.child()?);
        }
        self.expect(y::YAML_MAPPING_END_EVENT)?;
        Ok(self.keep(n))
    }
}

impl Drop for Parser {
    fn drop(&mut self) {
        // SAFETY: the parser was initialized; a pending event is deleted once.
        unsafe {
            if self.has_event {
                y::yaml_event_delete(self.event.as_mut_ptr());
            }
            y::yaml_parser_delete(self.parser.as_mut_ptr());
        }
    }
}

/// One job of a workflow, as skipped.go's workflowJob.
#[derive(Clone, Debug, Default)]
pub(crate) struct WorkflowJob {
    pub name: String,
    pub r#if: Node,
    pub needs: Node,
    pub uses: String,
}

/// A workflow, as skipped.go's workflowDoc: its jobs by key, in the file's order.
#[derive(Clone, Debug, Default)]
pub(crate) struct WorkflowDoc {
    pub jobs: Option<Vec<(String, WorkflowJob)>>,
}

impl WorkflowDoc {
    pub fn job(&self, key: &str) -> Option<&WorkflowJob> {
        self.jobs
            .as_ref()?
            .iter()
            .find(|(k, _)| k == key)
            .map(|(_, j)| j)
    }
}

/// go-yaml's decoder for the workflow types.
struct Decoder<'a> {
    nodes: &'a [Node],
    terrors: Vec<String>,
    aliases: HashSet<usize>,
    merged: Option<HashSet<String>>,
}

/// The value a key decodes to as an interface, for merge bookkeeping: its tag and text.
fn key_of(n: &Node, nodes: &[Node]) -> String {
    let n = resolve_alias(n, nodes);
    format!("{}:{}", n.short_tag_in(nodes), n.value)
}

fn resolve_alias<'n>(mut n: &'n Node, nodes: &'n [Node]) -> &'n Node {
    while n.kind == Kind::Alias {
        match n.alias {
            Some(a) => n = &nodes[a],
            None => break,
        }
    }
    n
}

fn is_merge(n: &Node) -> bool {
    n.kind == Kind::Scalar
        && n.value == "<<"
        && (n.tag.is_empty() || n.tag == "!" || short_tag(&n.tag) == MERGE_TAG)
}

/// A target type go-yaml decodes into, named as Go's reflect names it.
#[derive(Clone, Copy, PartialEq)]
enum Target {
    Doc,
    Jobs,
    Job,
    Str,
}

impl Target {
    fn go(self) -> &'static str {
        match self {
            Target::Doc => "pr.workflowDoc",
            Target::Jobs => "map[string]pr.workflowJob",
            Target::Job => "pr.workflowJob",
            Target::Str => "string",
        }
    }
}

/// A value being decoded into.
enum Out<'o> {
    Doc(&'o mut WorkflowDoc),
    Jobs(&'o mut Option<Vec<(String, WorkflowJob)>>),
    Job(&'o mut WorkflowJob),
    Str(&'o mut String),
}

impl Out<'_> {
    fn target(&self) -> Target {
        match self {
            Out::Doc(_) => Target::Doc,
            Out::Jobs(_) => Target::Jobs,
            Out::Job(_) => Target::Job,
            Out::Str(_) => Target::Str,
        }
    }
}

impl Decoder<'_> {
    fn terror(&mut self, n: &Node, tag: &str, out: Target) {
        let tag = if n.tag.is_empty() {
            tag.to_string()
        } else {
            n.tag.clone()
        };
        let mut value = n.value.clone();
        if tag != SEQ_TAG && tag != MAP_TAG {
            value = if value.len() > 10 {
                format!(" `{}...`", String::from_utf8_lossy(&value.as_bytes()[..7]))
            } else {
                format!(" `{value}`")
            };
        }
        self.terrors.push(format!(
            "line {}: cannot unmarshal {}{value} into {}",
            n.line,
            short_tag(&tag),
            out.go()
        ));
    }

    fn unmarshal(&mut self, n: &Node, out: Out) -> Result<bool, String> {
        match n.kind {
            Kind::Document => {
                if n.content.len() == 1 {
                    self.unmarshal(&n.content[0], out)?;
                    return Ok(true);
                }
                Ok(false)
            }
            Kind::Alias => {
                if !self.aliases.insert(n.id) {
                    return Err(format!("yaml: anchor '{}' value contains itself", n.value));
                }
                let target = &self.nodes[n.alias.expect("an anchored node")];
                let good = self.unmarshal(target, out);
                self.aliases.remove(&n.id);
                good
            }
            Kind::Scalar => self.scalar(n, out),
            Kind::Mapping => self.mapping(n, out),
            Kind::Sequence => {
                self.terror(n, SEQ_TAG, out.target());
                Ok(false)
            }
            Kind::Zero => Err("yaml: cannot decode node with unknown kind 0".into()),
        }
    }

    fn scalar(&mut self, n: &Node, out: Out) -> Result<bool, String> {
        let (tag, resolved) = if n.indicated_string() {
            (STR_TAG.to_string(), Resolved::Text(n.value.clone()))
        } else {
            let (tag, mut resolved) = resolve(&n.tag, &n.value);
            // go-yaml refuses a value its explicit tag can't hold (`!!int abc`).
            let want = short_tag(&n.tag);
            let resolvable = matches!(
                want.as_str(),
                "" | STR_TAG | BOOL_TAG | INT_TAG | FLOAT_TAG | NULL_TAG | "!!timestamp"
            );
            if resolvable
                && !["", tag.as_str(), STR_TAG, BINARY_TAG].contains(&want.as_str())
                && !(want == FLOAT_TAG && tag == INT_TAG)
            {
                return Err(format!(
                    "yaml: cannot decode {} `{}` as a {want}",
                    short_tag(&tag),
                    n.value
                ));
            }
            if tag == BINARY_TAG {
                let Some(data) = crate::gore::base64_std(&n.value) else {
                    return Err("yaml: !!binary value contains invalid base64 data".into());
                };
                resolved = Resolved::Text(String::from_utf8_lossy(&data).into_owned());
            }
            (tag, resolved)
        };
        if resolved == Resolved::Null {
            // d.null: a map is set to nil; a string or a struct is left as it is.
            if let Out::Jobs(m) = out {
                *m = None;
                return Ok(true);
            }
            return Ok(false);
        }
        match out {
            Out::Str(s) => {
                *s = match (tag.as_str(), resolved) {
                    (BINARY_TAG, Resolved::Text(t)) => t,
                    _ => n.value.clone(),
                };
                Ok(true)
            }
            other => {
                self.terror(n, &tag, other.target());
                Ok(false)
            }
        }
    }

    fn mapping(&mut self, n: &Node, out: Out) -> Result<bool, String> {
        let l = n.content.len();
        let before = self.terrors.len();
        let mut i = 0;
        while i < l {
            let ni = &n.content[i];
            let mut j = i + 2;
            while j < l {
                let nj = &n.content[j];
                if ni.kind == nj.kind && ni.value == nj.value {
                    self.terrors.push(format!(
                        "line {}: mapping key {:?} already defined at line {}",
                        nj.line, nj.value, ni.line,
                    ));
                }
                j += 2;
            }
            i += 2;
        }
        if self.terrors.len() > before {
            return Ok(false);
        }
        match out {
            Out::Doc(doc) => self.mapping_struct(n, StructOut::Doc(doc)),
            Out::Job(job) => self.mapping_struct(n, StructOut::Job(job)),
            Out::Str(_) => {
                self.terror(n, MAP_TAG, Target::Str);
                Ok(false)
            }
            Out::Jobs(map) => {
                let merged = self.merged.take();
                let mut merge_node = None;
                let map_is_new = map.is_none();
                let entries = map.get_or_insert_with(Vec::new);
                let mut i = 0;
                while i < l {
                    let (kn, vn) = (&n.content[i], &n.content[i + 1]);
                    i += 2;
                    if is_merge(kn) {
                        merge_node = Some(vn);
                        continue;
                    }
                    let mut k = String::new();
                    if !self.unmarshal(kn, Out::Str(&mut k))? {
                        continue;
                    }
                    if let Some(m) = &merged {
                        let ki = format!("{STR_TAG}:{k}");
                        if m.contains(&ki) {
                            continue;
                        }
                    }
                    let mut e = WorkflowJob::default();
                    let present = entries.iter().any(|(key, _)| *key == k);
                    if self.unmarshal(vn, Out::Job(&mut e))?
                        || vn.short_tag_in(self.nodes) == NULL_TAG && (map_is_new || !present)
                    {
                        match entries.iter_mut().find(|(key, _)| *key == k) {
                            Some(slot) => slot.1 = e,
                            None => entries.push((k, e)),
                        }
                    }
                }
                let mut merged = merged;
                if let Some(m) = merge_node {
                    self.merged = merged.take();
                    self.merge(n, m, Out::Jobs(map))?;
                    merged = self.merged.take();
                }
                self.merged = merged;
                Ok(true)
            }
        }
    }

    fn mapping_struct(&mut self, n: &Node, mut out: StructOut) -> Result<bool, String> {
        let merged = self.merged.take();
        let mut merge_node = None;
        let mut done: HashSet<&'static str> = HashSet::new();
        let l = n.content.len();
        let mut i = 0;
        while i < l {
            let (kn, vn) = (&n.content[i], &n.content[i + 1]);
            i += 2;
            if is_merge(kn) {
                merge_node = Some(vn);
                continue;
            }
            let mut name = String::new();
            if !self.unmarshal(kn, Out::Str(&mut name))? {
                continue;
            }
            if let Some(m) = &merged
                && m.contains(&format!("{STR_TAG}:{name}"))
            {
                continue;
            }
            let Some(field) = out.field(&name) else {
                continue;
            };
            if !done.insert(field) {
                self.terrors.push(format!(
                    "line {}: field {name} already set in type {}",
                    kn.line,
                    out.go()
                ));
                continue;
            }
            match (&mut out, field) {
                (StructOut::Doc(d), "jobs") => {
                    self.unmarshal(vn, Out::Jobs(&mut d.jobs))?;
                }
                (StructOut::Job(j), "name") => {
                    self.unmarshal(vn, Out::Str(&mut j.name))?;
                }
                (StructOut::Job(j), "uses") => {
                    self.unmarshal(vn, Out::Str(&mut j.uses))?;
                }
                // A yaml.Node field takes the node as it is, an alias's included.
                (StructOut::Job(j), "if") => j.r#if = vn.clone(),
                (StructOut::Job(j), "needs") => j.needs = vn.clone(),
                _ => {}
            }
        }
        self.merged = merged;
        if let Some(m) = merge_node {
            let target = match out {
                StructOut::Doc(d) => Out::Doc(d),
                StructOut::Job(j) => Out::Job(j),
            };
            self.merge(n, m, target)?;
        }
        Ok(true)
    }

    fn merge(&mut self, parent: &Node, merge: &Node, out: Out) -> Result<(), String> {
        let saved = self.merged.clone();
        if self.merged.is_none() {
            let mut keys = HashSet::new();
            let mut i = 0;
            while i < parent.content.len() {
                let k = &parent.content[i];
                if resolve_alias(k, self.nodes).short_tag_in(self.nodes) != NULL_TAG {
                    keys.insert(key_of(k, self.nodes));
                }
                i += 2;
            }
            self.merged = Some(keys);
        }
        let want_map =
            || "yaml: map merge requires map or sequence of maps as the value".to_string();
        let mut outs = vec![];
        match merge.kind {
            Kind::Mapping => outs.push(merge),
            Kind::Alias => {
                if merge
                    .alias
                    .is_some_and(|a| self.nodes[a].kind != Kind::Mapping)
                {
                    return Err(want_map());
                }
                outs.push(merge);
            }
            Kind::Sequence => {
                for ni in &merge.content {
                    if ni.kind == Kind::Alias {
                        if ni
                            .alias
                            .is_some_and(|a| self.nodes[a].kind != Kind::Mapping)
                        {
                            return Err(want_map());
                        }
                    } else if ni.kind != Kind::Mapping {
                        return Err(want_map());
                    }
                    outs.push(ni);
                }
            }
            _ => return Err(want_map()),
        }
        let mut out = out;
        for m in outs {
            out = match out {
                Out::Doc(d) => {
                    self.unmarshal(m, Out::Doc(d))?;
                    Out::Doc(d)
                }
                Out::Jobs(j) => {
                    self.unmarshal(m, Out::Jobs(j))?;
                    Out::Jobs(j)
                }
                Out::Job(j) => {
                    self.unmarshal(m, Out::Job(j))?;
                    Out::Job(j)
                }
                Out::Str(s) => {
                    self.unmarshal(m, Out::Str(s))?;
                    Out::Str(s)
                }
            };
        }
        self.merged = saved;
        Ok(())
    }
}

enum StructOut<'o> {
    Doc(&'o mut WorkflowDoc),
    Job(&'o mut WorkflowJob),
}

impl StructOut<'_> {
    fn field(&self, name: &str) -> Option<&'static str> {
        match self {
            StructOut::Doc(_) => (name == "jobs").then_some("jobs"),
            StructOut::Job(_) => ["name", "if", "needs", "uses"]
                .into_iter()
                .find(|f| *f == name),
        }
    }

    fn go(&self) -> &'static str {
        match self {
            StructOut::Doc(_) => "pr.workflowDoc",
            StructOut::Job(_) => "pr.workflowJob",
        }
    }
}

/// go-yaml's `yaml.Unmarshal(data, &doc)` for a workflowDoc: the doc, and the error Go
/// answers beside it.
pub(crate) fn unmarshal_workflow(data: &[u8]) -> (WorkflowDoc, Option<String>) {
    let mut doc = WorkflowDoc::default();
    let mut p = Parser::new(data);
    let parsed = (|| {
        p.expect(y::YAML_STREAM_START_EVENT)?;
        p.parse()
    })();
    let node = match parsed {
        Ok(n) => n,
        Err(e) => return (doc, Some(e)),
    };
    let Some(node) = node else {
        return (doc, None);
    };
    let nodes = std::mem::take(&mut p.nodes);
    let mut d = Decoder {
        nodes: &nodes,
        terrors: Vec::new(),
        aliases: HashSet::new(),
        merged: None,
    };
    if let Err(e) = d.unmarshal(&node, Out::Doc(&mut doc)) {
        return (doc, Some(e));
    }
    if !d.terrors.is_empty() {
        return (
            doc,
            Some(format!(
                "yaml: unmarshal errors:\n  {}",
                d.terrors.join("\n  ")
            )),
        );
    }
    (doc, None)
}
