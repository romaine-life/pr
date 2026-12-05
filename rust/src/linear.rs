//! Linear (linear.go) is where a Wiz finding's disposition is decided: the ticket that names
//! the finding's rule settles it. It is reached through Linear's MCP server rather than its
//! GraphQL API, because the API takes only keys and applications a workspace admin must
//! allow, while the MCP server lets any program register itself as an OAuth client and sign
//! the user in through their own SSO. The token held is the user's consent, read scope
//! only, and nobody had to create anything for it. MCP is JSON-RPC over HTTP; no model is
//! involved.
//!
//! The Go reaches Linear with a plain `http.Client` (15 seconds, one attempt), so this does
//! with netclient set the same way: no retry, each request bounded by 15 seconds.

use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::{RwLock, mpsc};
use std::time::Duration;

use netclient::{Cancel, Request};
use serde_json::json;
use sha2::Digest;

use crate::gore::{base64_raw_url, cut, re, trim};
use crate::{Error, Result};

static LINEAR_BASE: RwLock<String> = RwLock::new(String::new());

fn linear_base() -> String {
    let b = LINEAR_BASE
        .read()
        .unwrap_or_else(|e| e.into_inner())
        .clone();
    if b.is_empty() {
        "https://mcp.linear.app".to_string()
    } else {
        b
    }
}

/// Points Linear at a stand-in, as Go's tests set `linearBase`; "" puts Linear back.
pub fn set_linear_base(base: &str) {
    *LINEAR_BASE.write().unwrap_or_else(|e| e.into_inner()) = base.to_string();
}

/// How long before its expiry a token is renewed.
const REFRESH_EARLY: gotime::Duration = gotime::Duration(2 * 60 * 1_000_000_000);

fn linear_dir() -> String {
    gopath::join(&[strip_protocol::base(), "pr-tools".to_string()])
}

fn linear_file() -> String {
    gopath::join(&[linear_dir(), "linear-session.json".to_string()])
}

/// Go's `http.Client{Timeout: 15 * time.Second}`: one attempt, the whole call bounded.
fn linear_http() -> netclient::Client {
    let t = Duration::from_secs(15);
    netclient::Client::new(netclient::Options {
        dial: t,
        headers: t,
        idle: t,
        no_retry: true,
        ..Default::default()
    })
}

/// One request through hc within the call's ctx and the client's 15 seconds.
fn send(hc: &netclient::Client, ctx: &Cancel, req: Request) -> Result<netclient::Response> {
    let each = ctx.child_with_timeout(Duration::from_secs(15));
    hc.send(req.cancel_on(&each))
        .map_err(|e| Error::new(e.to_string()))
}

/// A body read in full, at most limit bytes of it, as Go's io.LimitReader.
fn read_limited(resp: netclient::Response, limit: u64) -> Result<Vec<u8>> {
    let mut body = Vec::new();
    resp.into_body().take(limit).read_to_end(&mut body)?;
    Ok(body)
}

struct LinearSession {
    client_id: String,
    token_endpoint: String,
    access_token: String,
    refresh_token: String,
    expiry: gotime::Time,
    hc: netclient::Client,
}

gojson::go_struct! {
    struct SessionFile as "pr.linearSession" {
        pub client_id: String = "clientId" as "string",
        pub token_endpoint: String = "tokenEndpoint" as "string",
        pub access_token: String = "accessToken" as "string",
        pub refresh_token: String = "refreshToken" as "string",
        pub expiry: gojson::RawMessage = "expiry" as "time.Time",
    }
}

fn read_linear_session(hc: &netclient::Client) -> Result<LinearSession> {
    let b = match goos::read_file(&linear_file()) {
        Ok(b) => b,
        Err(e) if goos::is_not_exist(&e) => return Err(Error::linear_not_signed_in()),
        Err(e) => return Err(e.into()),
    };
    let f: SessionFile =
        gojson::unmarshal(&b).map_err(|e| Error::new(format!("{}: {e}", linear_file())))?;
    let mut expiry = gotime::Time::default();
    if let Some(v) = &f.expiry.0 {
        // Go's Time.UnmarshalJSON sees the value as written, a string's escapes included.
        let raw = match v {
            gojson::Json::String(s) => [&b"\""[..], s.raw(), b"\""].concat(),
            other => other.to_bytes(),
        };
        match gotime::unmarshal_json(&raw) {
            Ok(Some(t)) => expiry = t,
            Ok(None) => {}
            Err(e) => return Err(Error::new(format!("{}: {e}", linear_file()))),
        }
    }
    Ok(LinearSession {
        client_id: f.client_id,
        token_endpoint: f.token_endpoint,
        access_token: f.access_token,
        refresh_token: f.refresh_token,
        expiry,
        hc: hc.clone(),
    })
}

impl LinearSession {
    /// Go's json.Marshal of the session: its fields in order, refreshToken left out when
    /// empty, the expiry as Go writes a time.
    fn save(&self) -> Result<()> {
        let s = |v: &str| gojson::marshal(v).map(|b| String::from_utf8_lossy(&b).into_owned());
        let mut out = format!(
            "{{\"clientId\":{},\"tokenEndpoint\":{},\"accessToken\":{}",
            s(&self.client_id)?,
            s(&self.token_endpoint)?,
            s(&self.access_token)?
        );
        if !self.refresh_token.is_empty() {
            out.push_str(&format!(",\"refreshToken\":{}", s(&self.refresh_token)?));
        }
        let t = self.expiry.marshal_json().map_err(|e| {
            Error::new(format!(
                "json: error calling MarshalJSON for type time.Time: {e}"
            ))
        })?;
        out.push_str(&format!(",\"expiry\":{t}}}"));
        goos::mkdir_all(&linear_dir(), 0o700)?;
        let tmp = format!("{}.tmp", linear_file());
        goos::write_file(&tmp, out.as_bytes(), 0o600)?;
        Ok(goos::rename(&tmp, &linear_file())?)
    }

    fn bearer(&mut self, ctx: &Cancel) -> Result<String> {
        if self.expiry.sub(&gotime::Time::now()) > REFRESH_EARLY {
            return Ok(self.access_token.clone());
        }
        self.refresh(ctx)
    }

    fn refresh(&mut self, ctx: &Cancel) -> Result<String> {
        let _unlock = lock_linear(ctx)?;
        if let Ok(fresh) = read_linear_session(&self.hc)
            && fresh.expiry.sub(&gotime::Time::now()) > REFRESH_EARLY
        {
            (self.access_token, self.refresh_token, self.expiry) =
                (fresh.access_token, fresh.refresh_token, fresh.expiry);
            return Ok(self.access_token.clone());
        }
        if self.refresh_token.is_empty() {
            return Err(Error::linear_not_signed_in());
        }
        let (tr, err) = oauth_token_request(
            ctx,
            &self.hc,
            &self.token_endpoint,
            &[
                ("grant_type", "refresh_token"),
                ("refresh_token", &self.refresh_token),
                ("client_id", &self.client_id),
            ],
        );
        if tr.error == "invalid_grant" {
            return Err(Error::linear_not_signed_in().then(": the refresh token was refused"));
        }
        if let Some(e) = err {
            return Err(e.wrap("refreshing the Linear session: "));
        }
        self.access_token = tr.access_token;
        self.expiry =
            gotime::Time::now().add(gotime::Duration(tr.expires_in.wrapping_mul(1_000_000_000)));
        if !tr.refresh_token.is_empty() {
            self.refresh_token = tr.refresh_token;
        }
        self.save()?;
        Ok(self.access_token.clone())
    }

    fn initialize(&mut self, ctx: &Cancel) -> Result<()> {
        self.call(
            ctx,
            "initialize",
            json!({"capabilities": {}, "clientInfo": {"name": "agent-tools", "version": "1"}, "protocolVersion": "2025-06-18"}),
        )
        .map(|_| ())
    }

    /// Sends one JSON-RPC request to the MCP endpoint and returns its result. The server
    /// answers as plain JSON or as a one-message event stream; both carry the same object.
    fn call(
        &mut self,
        ctx: &Cancel,
        method: &str,
        params: serde_json::Value,
    ) -> Result<gojson::RawMessage> {
        let tok = self.bearer(ctx)?;
        let body = gojson::marshal(
            &json!({"id": 1, "jsonrpc": "2.0", "method": method, "params": params}),
        )?;
        let req = Request::post(&format!("{}/mcp", linear_base()), "application/json", body)
            .header("Authorization", &format!("Bearer {tok}"))
            .header("Accept", "application/json, text/event-stream");
        let resp = send(&self.hc, ctx, req).map_err(|e| e.wrap("linear: "))?;
        if resp.status() == 401 {
            return Err(Error::linear_not_signed_in().then(": Linear refused the token"));
        }
        if resp.status() != 200 {
            return Err(Error::new(format!("linear: {}", resp.status_line())));
        }
        let event_stream = resp
            .header("Content-Type")
            .unwrap_or("")
            .starts_with("text/event-stream");
        let mut raw = read_limited(resp, 4 << 20)?;
        if event_stream {
            let text = String::from_utf8_lossy(&raw).into_owned();
            let data: Vec<String> = text
                .split('\n')
                .filter_map(|line| line.strip_prefix("data:").map(trim))
                .collect();
            raw = data.concat().into_bytes();
        }
        let msg: RpcAnswer =
            gojson::unmarshal(&raw).map_err(|e| Error::new(format!("linear: {e}")))?;
        if let Some(e) = msg.error {
            return Err(Error::new(format!("linear: {}", e.message)));
        }
        Ok(msg.result)
    }

    fn search_issues(&mut self, ctx: &Cancel, needle: &str) -> Result<Vec<LinearIssue>> {
        let res = self.call(
            ctx,
            "tools/call",
            json!({"arguments": {"fields": ["id", "title", "url", "status", "description"], "limit": 10, "query": needle}, "name": "list_issues"}),
        )?;
        let out: ToolAnswer =
            gojson::from_raw(&res).map_err(|e| Error::new(format!("linear: {e}")))?;
        let mut issues = Vec::new();
        let lower = gostrings::strings::to_lower(needle);
        for c in &out.content {
            if c.r#type != "text" {
                continue;
            }
            if out.is_error {
                return Err(Error::new(format!("linear: {}", c.text)));
            }
            let page: IssuePage = gojson::unmarshal(c.text.as_bytes())
                .map_err(|e| Error::new(format!("linear: {e}")))?;
            for is in page.issues {
                if gostrings::strings::to_lower(&format!("{}\n{}", is.title, is.description))
                    .contains(&lower)
                {
                    issues.push(LinearIssue {
                        identifier: is.identifier,
                        title: is.title,
                        url: is.url,
                        state: is.state,
                    });
                }
            }
        }
        Ok(issues)
    }
}

gojson::go_struct! {
    struct RpcError as r#"struct { Message string "json:\"message\"" }"# {
        pub message: String = "message" as "string",
    }
}

gojson::go_struct! {
    struct RpcAnswer as r#"struct { Result json.RawMessage "json:\"result\""; Error *struct { Message string "json:\"message\"" } "json:\"error\"" }"# {
        pub result: gojson::RawMessage = "result" as "json.RawMessage",
        pub error: Option<RpcError> = "error" as r#"*struct { Message string "json:\"message\"" }"#,
    }
}

gojson::go_struct! {
    struct ToolContent as r#"struct { Type string "json:\"type\""; Text string "json:\"text\"" }"# {
        pub r#type: String = "type" as "string",
        pub text: String = "text" as "string",
    }
}

gojson::go_struct! {
    struct ToolAnswer as r#"struct { Content []struct { Type string "json:\"type\""; Text string "json:\"text\"" } "json:\"content\""; IsError bool "json:\"isError\"" }"# {
        pub content: Vec<ToolContent> = "content" as r#"[]struct { Type string "json:\"type\""; Text string "json:\"text\"" }"#,
        pub is_error: bool = "isError" as "bool",
    }
}

gojson::go_struct! {
    struct PageIssue as r#"struct { pr.linearIssue; Description string "json:\"description\"" }"# {
        pub identifier: String = "id" as "string",
        pub title: String = "title" as "string",
        pub url: String = "url" as "string",
        pub state: String = "status" as "string",
        pub description: String = "description" as "string",
    }
}

gojson::go_struct! {
    struct IssuePage as r#"struct { Issues []struct { pr.linearIssue; Description string "json:\"description\"" } "json:\"issues\"" }"# {
        pub issues: Vec<PageIssue> = "issues" as r#"[]struct { pr.linearIssue; Description string "json:\"description\"" }"#,
    }
}

/// Forgets the session.
pub fn linear_logout() -> Result<()> {
    match goos::remove(&linear_file()) {
        Err(e) if !goos::is_not_exist(&e) => Err(e.into()),
        _ => Ok(()),
    }
}

/// Holds the session's lock file: Linear rotates refresh tokens, and two reads refreshing
/// at once would sign one of them out. A lock older than a minute is a crashed holder's.
fn lock_linear(ctx: &Cancel) -> Result<Unlock> {
    goos::mkdir_all(&linear_dir(), 0o700)?;
    let path = format!("{}.lock", linear_file());
    loop {
        if goos::open_file(&path, goos::O_CREATE | goos::O_EXCL | goos::O_WRONLY, 0o600).is_ok() {
            return Ok(Unlock(path));
        }
        if let Ok(info) = goos::stat(&path)
            && info
                .modified()
                .is_some_and(|m| m.elapsed().is_ok_and(|d| d > Duration::from_secs(60)))
        {
            let _ = goos::remove(&path);
            continue;
        }
        if ctx.sleep(Duration::from_millis(100)).is_err() {
            return Err(Error::new("waited too long for the Linear session's lock"));
        }
    }
}

/// Removes the lock file when the holder is done.
struct Unlock(String);

impl Drop for Unlock {
    fn drop(&mut self) {
        let _ = goos::remove(&self.0);
    }
}

gojson::go_struct! {
    struct OauthToken as "pr.oauthToken" {
        pub access_token: String = "access_token" as "string",
        pub refresh_token: String = "refresh_token" as "string",
        pub expires_in: i64 = "expires_in" as "int64",
        pub error: String = "error" as "string",
        pub error_desc: String = "error_description" as "string",
    }
}

/// Go's `url.Values.Encode`: the pairs sorted by key, each escaped as a query.
fn encode_form(pairs: &[(&str, &str)]) -> String {
    let mut sorted: Vec<&(&str, &str)> = pairs.iter().collect();
    sorted.sort_by(|a, b| a.0.cmp(b.0));
    sorted
        .iter()
        .map(|(k, v)| format!("{}={}", forgejo::query_escape(k), forgejo::query_escape(v)))
        .collect::<Vec<_>>()
        .join("&")
}

/// The token endpoint's answer, as far as it was read, and what went wrong.
fn oauth_token_request(
    ctx: &Cancel,
    hc: &netclient::Client,
    endpoint: &str,
    form: &[(&str, &str)],
) -> (OauthToken, Option<Error>) {
    let mut tr = OauthToken::default();
    let req = Request::post(
        endpoint,
        "application/x-www-form-urlencoded",
        encode_form(form),
    );
    let resp = match send(hc, ctx, req) {
        Ok(r) => r,
        Err(e) => return (tr, Some(e)),
    };
    let status = resp.status();
    let status_line = resp.status_line().to_string();
    let body = match read_limited(resp, 1 << 20) {
        Ok(b) => b,
        Err(e) => return (tr, Some(e)),
    };
    if gojson::unmarshal_into(&body, &mut tr).is_err() {
        return (
            tr,
            Some(Error::new(format!("token endpoint: {status_line}"))),
        );
    }
    if !tr.error.is_empty() {
        let e = Error::new(format!("{}: {}", tr.error, tr.error_desc));
        return (tr, Some(e));
    }
    if status != 200 || tr.access_token.is_empty() {
        return (
            tr,
            Some(Error::new(format!(
                "token endpoint: {status_line}, no access_token"
            ))),
        );
    }
    (tr, None)
}

/// Registers these tools with Linear's MCP server as a public OAuth client (RFC 7591, no
/// secret) and runs the authorization-code flow with PKCE on a loopback redirect. The
/// redirect's port is chosen at sign-in, so the registration is made then too, naming it.
/// With no_browser the sign-in URL is only printed.
pub fn linear_login(no_browser: bool) -> Result<()> {
    let ctx = Cancel::with_timeout(Duration::from_secs(5 * 60));
    let open: &dyn Fn(&str) = if no_browser { &|_| {} } else { &open_browser };
    login(&ctx, &linear_http(), open).map(|_| ())
}

gojson::go_struct! {
    struct OauthMeta as r#"struct { AuthorizationEndpoint string "json:\"authorization_endpoint\""; TokenEndpoint string "json:\"token_endpoint\""; RegistrationEndpoint string "json:\"registration_endpoint\"" }"# {
        pub authorization_endpoint: String = "authorization_endpoint" as "string",
        pub token_endpoint: String = "token_endpoint" as "string",
        pub registration_endpoint: String = "registration_endpoint" as "string",
    }
}

gojson::go_struct! {
    struct Registered as r#"struct { ClientID string "json:\"client_id\""; Error string "json:\"error\""; Desc string "json:\"error_description\"" }"# {
        pub client_id: String = "client_id" as "string",
        pub error: String = "error" as "string",
        pub desc: String = "error_description" as "string",
    }
}

fn login(ctx: &Cancel, hc: &netclient::Client, open: &dyn Fn(&str)) -> Result<LinearSession> {
    let meta: OauthMeta = get_json(
        ctx,
        hc,
        &format!("{}/.well-known/oauth-authorization-server", linear_base()),
    )
    .map_err(|e| e.wrap("linear oauth discovery: "))?;
    if meta.registration_endpoint.is_empty() {
        return Err(Error::new(
            "linear oauth discovery: no registration endpoint",
        ));
    }
    let (verifier, state) = (rand_string(32), rand_string(16));
    let challenge = sha2::Sha256::digest(verifier.as_bytes());
    let mut client_id = String::new();
    let (code, redirect) = loopback_auth(ctx, open, &state, &mut |redirect: &str| {
        let reg = gojson::marshal(&json!({
            "client_name": "agent-tools pr tools",
            "grant_types": ["authorization_code", "refresh_token"],
            "redirect_uris": [redirect],
            "response_types": ["code"],
            "scope": "read",
            "token_endpoint_auth_method": "none",
        }))?;
        let req = Request::post(&meta.registration_endpoint, "application/json", reg);
        let resp = send(hc, ctx, req).map_err(|e| e.wrap("linear client registration: "))?;
        let status_line = resp.status_line().to_string();
        let mut out = Registered::default();
        let body = read_limited(resp, 1 << 20).unwrap_or_default();
        let decoded = gojson::decode_first_into(&body, None, &mut out);
        if decoded.is_err() || out.client_id.is_empty() {
            return Err(Error::new(format!(
                "linear client registration: {status_line} {} {}",
                out.error, out.desc
            )));
        }
        client_id = out.client_id.clone();
        Ok(format!(
            "{}?{}",
            meta.authorization_endpoint,
            encode_form(&[
                ("response_type", "code"),
                ("client_id", &client_id),
                ("redirect_uri", redirect),
                ("scope", "read"),
                ("state", &state),
                ("code_challenge", &base64_raw_url(&challenge)),
                ("code_challenge_method", "S256"),
            ])
        ))
    })?;
    let (tr, err) = oauth_token_request(
        ctx,
        hc,
        &meta.token_endpoint,
        &[
            ("grant_type", "authorization_code"),
            ("code", &code),
            ("redirect_uri", &redirect),
            ("client_id", &client_id),
            ("code_verifier", &verifier),
        ],
    );
    if let Some(e) = err {
        return Err(e);
    }
    let mut s = LinearSession {
        client_id,
        token_endpoint: meta.token_endpoint,
        access_token: tr.access_token,
        refresh_token: tr.refresh_token,
        expiry: gotime::Time::now()
            .add(gotime::Duration(tr.expires_in.wrapping_mul(1_000_000_000))),
        hc: hc.clone(),
    };
    s.initialize(ctx)
        .map_err(|e| e.wrap("signed in, but Linear refused the token: "))?;
    s.save()?;
    Ok(s)
}

fn get_json<T: gojson::Decode + Default + Send>(
    ctx: &Cancel,
    hc: &netclient::Client,
    u: &str,
) -> Result<T> {
    let resp = send(hc, ctx, Request::get(u))?;
    if resp.status() != 200 {
        return Err(Error::new(format!("GET {u}: {}", resp.status_line())));
    }
    let body = read_limited(resp, u64::MAX)?;
    Ok(gojson::decode_first(&body, None)?)
}

/// What the browser's callback brought: the code, or the error it named.
type Got = std::result::Result<String, Error>;

/// Serves one OAuth callback on a 127.0.0.1 port of its choosing, sends the browser to the
/// URL auth_url builds for that redirect, and returns the code that comes back with the
/// redirect.
fn loopback_auth(
    ctx: &Cancel,
    open: &dyn Fn(&str),
    state: &str,
    auth_url: &mut dyn FnMut(&str) -> Result<String>,
) -> Result<(String, String)> {
    let ln = TcpListener::bind("127.0.0.1:0")?;
    let redirect = format!("http://{}/callback", ln.local_addr()?);
    let u = auth_url(&redirect)?;
    let (tx, rx) = mpsc::sync_channel::<Got>(1);
    let state = state.to_string();
    let server = ln.try_clone()?;
    std::thread::spawn(move || {
        for conn in server.incoming() {
            let Ok(conn) = conn else { break };
            let (tx, state) = (tx.clone(), state.clone());
            std::thread::spawn(move || serve_callback(conn, &state, &tx));
        }
    });
    eprint!("Sign in in your browser. If it doesn't open, visit:\n\n  {u}\n\n");
    open(&u);
    let got = loop {
        match rx.recv_timeout(Duration::from_millis(100)) {
            Ok(got) => break got,
            Err(mpsc::RecvTimeoutError::Timeout) if ctx.ended().is_none() => continue,
            _ => return Err(Error::new("timed out waiting for the browser sign-in")),
        }
    };
    // Go's server closes with the listener; this one stops taking connections once the
    // listener is unblocked, which a connection to it does.
    drop(ln);
    let code = got?;
    Ok((code, redirect))
}

/// One request to the loopback server, answered as Go's handler answers it.
fn serve_callback(mut conn: TcpStream, state: &str, tx: &mpsc::SyncSender<Got>) {
    let _ = conn.set_read_timeout(Some(Duration::from_secs(10)));
    let mut reader = BufReader::new(match conn.try_clone() {
        Ok(c) => c,
        Err(_) => return,
    });
    let mut request_line = String::new();
    if reader.read_line(&mut request_line).is_err() {
        return;
    }
    loop {
        let mut line = String::new();
        match reader.read_line(&mut line) {
            Ok(0) | Err(_) => break,
            Ok(_) if line == "\r\n" || line == "\n" => break,
            Ok(_) => {}
        }
    }
    let target = request_line.split(' ').nth(1).unwrap_or("");
    let (path, query, _) = cut(target, "?");
    let q = parse_query(query);
    let get = |k: &str| {
        q.iter()
            .find(|(key, _)| key == k)
            .map_or(String::new(), |(_, v)| v.clone())
    };
    let (status, body) = if path != "/callback" {
        ("404 Not Found", "404 page not found\n".to_string())
    } else if get("state") != state {
        ("400 Bad Request", "state mismatch\n".to_string())
    } else if !get("error").is_empty() {
        let _ = tx.try_send(Err(Error::new(format!(
            "{}: {}",
            get("error"),
            get("error_description")
        ))));
        (
            "400 Bad Request",
            "sign-in failed; see the terminal\n".to_string(),
        )
    } else {
        let _ = tx.try_send(Ok(get("code")));
        (
            "200 OK",
            "Signed in to Linear. You can close this tab.\n".to_string(),
        )
    };
    let _ = write!(
        conn,
        "HTTP/1.1 {status}\r\nContent-Type: text/plain; charset=utf-8\r\nX-Content-Type-Options: nosniff\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    );
}

/// Go's `url.ParseQuery` as `URL.Query` reads it, errors dropped: pairs split at `&`, a
/// pair holding `;` or a bad escape left out, keys and values unescaped with `+` as space.
fn parse_query(query: &str) -> Vec<(String, String)> {
    let mut out = Vec::new();
    for pair in query.split('&') {
        if pair.is_empty() || pair.contains(';') {
            continue;
        }
        let (k, v, _) = cut(pair, "=");
        if let (Some(k), Some(v)) = (query_unescape(k), query_unescape(v)) {
            out.push((k, v));
        }
    }
    out
}

/// Go's `url.QueryUnescape`; None where Go answers an error.
fn query_unescape(s: &str) -> Option<String> {
    let b = s.as_bytes();
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        match b[i] {
            b'%' => {
                let hex = |c: u8| (c as char).to_digit(16);
                let (h, l) = (
                    b.get(i + 1).copied().and_then(hex)?,
                    b.get(i + 2).copied().and_then(hex)?,
                );
                out.push((h * 16 + l) as u8);
                i += 3;
            }
            b'+' => {
                out.push(b' ');
                i += 1;
            }
            c => {
                out.push(c);
                i += 1;
            }
        }
    }
    Some(String::from_utf8_lossy(&out).into_owned())
}

fn rand_string(n: usize) -> String {
    let mut b = vec![0u8; n];
    let _ = getrandom::fill(&mut b);
    base64_raw_url(&b)
}

/// Hands the sign-in link to the PC to open, through the world the caller runs in
/// (OutsideOpen): the browser is no longer the world's, so it outlives the command that
/// asked (kb ordos-windows-apps-handed-to-windows). Outside a world nothing opens it; the
/// link printed above is the way in.
fn open_browser(u: &str) {
    if let Some(w) = crate::world::connect() {
        w.open_outside(vec![u.to_string()]);
    }
}

/// One Linear issue a rule search found.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct LinearIssue {
    pub identifier: String,
    pub title: String,
    pub url: String,
    pub state: String,
}

fn uuid_rule() -> &'static regex::Regex {
    re!(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
}

/// The tickets whose title or description names a Wiz rule id. The MCP search is fuzzy,
/// so a hit counts only where the rule id really appears. A ticket written by hand names a
/// UUID rule by its first eight characters (ISEC-2051: "214082b1"), so a UUID with no hit in
/// full is searched again by that prefix.
pub(crate) fn linear_search(rule_id: &str) -> Result<Vec<LinearIssue>> {
    let mut s = read_linear_session(&linear_http())?;
    let ctx = Cancel::with_timeout(Duration::from_secs(30));
    s.initialize(&ctx)?;
    let issues = s.search_issues(&ctx, rule_id)?;
    if !issues.is_empty() || !uuid_rule().is_match(rule_id) {
        return Ok(issues);
    }
    s.search_issues(&ctx, &rule_id[..8])
}

/// One Linear issue as the strip shows it.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct LinearTicket {
    pub key: String,
    pub title: String,
    pub url: String,
    pub status: String,
    pub assignee: String,
    pub priority: String,
    pub project: String,
    pub description: String,
}

gojson::go_struct! {
    struct Priority as r#"struct { Name string "json:\"name\"" }"# {
        pub name: String = "name" as "string",
    }
}

gojson::go_struct! {
    struct IssueRead as r#"struct { ID string "json:\"id\""; Title string "json:\"title\""; URL string "json:\"url\""; Status string "json:\"status\""; Assignee string "json:\"assignee\""; Description string "json:\"description\""; Project string "json:\"project\""; Priority struct { Name string "json:\"name\"" } "json:\"priority\"" }"# {
        pub id: String = "id" as "string",
        pub title: String = "title" as "string",
        pub url: String = "url" as "string",
        pub status: String = "status" as "string",
        pub assignee: String = "assignee" as "string",
        pub description: String = "description" as "string",
        pub project: String = "project" as "string",
        pub priority: Priority = "priority" as r#"struct { Name string "json:\"name\"" }"#,
    }
}

/// Reads one issue by its key (PE-1463) through the Linear MCP session.
pub fn read_linear_issue(key: &str) -> Result<LinearTicket> {
    let mut s = read_linear_session(&linear_http())?;
    let ctx = Cancel::with_timeout(Duration::from_secs(30));
    s.initialize(&ctx)?;
    let res = s.call(
        &ctx,
        "tools/call",
        json!({"arguments": {"fields": ["title", "url", "status", "assignee", "priority", "project", "description"], "id": key}, "name": "get_issue"}),
    )?;
    let out: ToolAnswer = gojson::from_raw(&res).map_err(|e| Error::new(format!("linear: {e}")))?;
    for c in &out.content {
        if c.r#type != "text" {
            continue;
        }
        if out.is_error {
            return Err(Error::new(format!("linear: {}", c.text)));
        }
        let is: IssueRead =
            gojson::unmarshal(c.text.as_bytes()).map_err(|e| Error::new(format!("linear: {e}")))?;
        return Ok(LinearTicket {
            key: is.id,
            title: is.title,
            url: is.url,
            status: is.status,
            assignee: is.assignee,
            priority: is.priority.name,
            project: is.project,
            description: is.description,
        });
    }
    Err(Error::new(format!("linear: no issue {key}")))
}
