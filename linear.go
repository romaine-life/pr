package pr

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	lang "forgejo.romaine.life/ordos/language/gen/go"
	"forgejo.romaine.life/ordos/strip-protocol"
)

// Linear is where a Wiz finding's disposition is decided: the ticket that names the
// finding's rule settles it. It is reached through Linear's MCP server rather than its
// GraphQL API, because the API takes only keys and applications a workspace admin must
// allow, while the MCP server lets any program register itself as an OAuth client and
// sign the user in through their own SSO. The token held is the user's consent, read
// scope only, and nobody had to create anything for it. MCP is JSON-RPC over HTTP; no
// model is involved.

var linearBase = "https://mcp.linear.app"

// ErrLinearNotSignedIn is a lookup with no session, a normal way to run: the read says
// what to search for instead.
var ErrLinearNotSignedIn = errors.New("not signed in to Linear; run `pull-request linear login`")

// refreshEarly is how long before its expiry a token is renewed.
const refreshEarly = 2 * time.Minute

func linearDir() string        { return filepath.Join(records.Base(), "pr-tools") }
func linearFile() string       { return filepath.Join(linearDir(), "linear-session.json") }
func linearHTTP() *http.Client { return &http.Client{Timeout: 15 * time.Second} }

type linearSession struct {
	ClientID      string    `json:"clientId"`
	TokenEndpoint string    `json:"tokenEndpoint"`
	AccessToken   string    `json:"accessToken"`
	RefreshToken  string    `json:"refreshToken,omitempty"`
	Expiry        time.Time `json:"expiry"`

	hc *http.Client
}

func readLinearSession(hc *http.Client) (*linearSession, error) {
	b, err := os.ReadFile(linearFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrLinearNotSignedIn
	}
	if err != nil {
		return nil, err
	}
	var s linearSession
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", linearFile(), err)
	}
	s.hc = hc
	return &s, nil
}

func (s *linearSession) save() error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(linearDir(), 0700); err != nil {
		return err
	}
	tmp := linearFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, linearFile())
}

// LinearLogout forgets the session.
func LinearLogout() error {
	if err := os.Remove(linearFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *linearSession) bearer(ctx context.Context) (string, error) {
	if time.Until(s.Expiry) > refreshEarly {
		return s.AccessToken, nil
	}
	return s.refresh(ctx)
}

// lockLinear holds the session's lock file: Linear rotates refresh tokens, and two
// reads refreshing at once would sign one of them out. A lock older than a minute is a
// crashed holder's.
func lockLinear(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(linearDir(), 0700); err != nil {
		return nil, err
	}
	path := linearFile() + ".lock"
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if info, serr := os.Stat(path); serr == nil && time.Since(info.ModTime()) > time.Minute {
			os.Remove(path)
			continue
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("waited too long for the Linear session's lock")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *linearSession) refresh(ctx context.Context) (string, error) {
	unlock, err := lockLinear(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	if fresh, err := readLinearSession(s.hc); err == nil && time.Until(fresh.Expiry) > refreshEarly {
		s.AccessToken, s.RefreshToken, s.Expiry = fresh.AccessToken, fresh.RefreshToken, fresh.Expiry
		return s.AccessToken, nil
	}
	if s.RefreshToken == "" {
		return "", ErrLinearNotSignedIn
	}
	tr, err := oauthTokenRequest(ctx, s.hc, s.TokenEndpoint, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {s.RefreshToken},
		"client_id":     {s.ClientID},
	})
	if tr.Error == "invalid_grant" {
		return "", fmt.Errorf("%w: the refresh token was refused", ErrLinearNotSignedIn)
	}
	if err != nil {
		return "", fmt.Errorf("refreshing the Linear session: %w", err)
	}
	s.AccessToken, s.Expiry = tr.AccessToken, time.Now().Add(time.Duration(tr.ExpiresIn)*time.Second)
	if tr.RefreshToken != "" {
		s.RefreshToken = tr.RefreshToken
	}
	return s.AccessToken, s.save()
}

type oauthToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func oauthTokenRequest(ctx context.Context, hc *http.Client, endpoint string, form url.Values) (oauthToken, error) {
	var tr oauthToken
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tr, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return tr, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return tr, err
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return tr, fmt.Errorf("token endpoint: %s", resp.Status)
	}
	if tr.Error != "" {
		return tr, fmt.Errorf("%s: %s", tr.Error, tr.ErrorDesc)
	}
	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		return tr, fmt.Errorf("token endpoint: %s, no access_token", resp.Status)
	}
	return tr, nil
}

// LinearLogin registers these tools with Linear's MCP server as a public OAuth client
// (RFC 7591, no secret) and runs the authorization-code flow with PKCE on a loopback
// redirect. The redirect's port is chosen at sign-in, so the registration is made then
// too, naming it. With noBrowser the sign-in URL is only printed.
func LinearLogin(noBrowser bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	open := openBrowser
	if noBrowser {
		open = func(string) {}
	}
	_, err := linearLogin(ctx, linearHTTP(), open)
	return err
}

func linearLogin(ctx context.Context, hc *http.Client, open func(string)) (*linearSession, error) {
	var meta struct {
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		RegistrationEndpoint  string `json:"registration_endpoint"`
	}
	if err := getJSON(ctx, hc, linearBase+"/.well-known/oauth-authorization-server", &meta); err != nil {
		return nil, fmt.Errorf("linear oauth discovery: %w", err)
	}
	if meta.RegistrationEndpoint == "" {
		return nil, errors.New("linear oauth discovery: no registration endpoint")
	}
	verifier, state := randString(32), randString(16)
	challenge := sha256.Sum256([]byte(verifier))
	clientID := ""
	code, redirect, err := loopbackAuth(ctx, open, state, func(redirect string) (string, error) {
		reg, _ := json.Marshal(map[string]any{
			"client_name":                "agent-tools pr tools",
			"redirect_uris":              []string{redirect},
			"grant_types":                []string{"authorization_code", "refresh_token"},
			"response_types":             []string{"code"},
			"token_endpoint_auth_method": "none",
			"scope":                      "read",
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, meta.RegistrationEndpoint, bytes.NewReader(reg))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			return "", fmt.Errorf("linear client registration: %w", err)
		}
		defer resp.Body.Close()
		var out struct {
			ClientID string `json:"client_id"`
			Error    string `json:"error"`
			Desc     string `json:"error_description"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.ClientID == "" {
			return "", fmt.Errorf("linear client registration: %s %s %s", resp.Status, out.Error, out.Desc)
		}
		clientID = out.ClientID
		return meta.AuthorizationEndpoint + "?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {clientID},
			"redirect_uri":          {redirect},
			"scope":                 {"read"},
			"state":                 {state},
			"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
			"code_challenge_method": {"S256"},
		}.Encode(), nil
	})
	if err != nil {
		return nil, err
	}
	tr, err := oauthTokenRequest(ctx, hc, meta.TokenEndpoint, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirect},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	})
	if err != nil {
		return nil, err
	}
	s := &linearSession{
		ClientID: clientID, TokenEndpoint: meta.TokenEndpoint,
		AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken,
		Expiry: time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second), hc: hc,
	}
	if err := s.initialize(ctx); err != nil {
		return nil, fmt.Errorf("signed in, but Linear refused the token: %w", err)
	}
	return s, s.save()
}

func getJSON(ctx context.Context, hc *http.Client, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// loopbackAuth serves one OAuth callback on a 127.0.0.1 port of its choosing, sends the
// browser to the URL authURL builds for that redirect, and returns the code that comes
// back.
func loopbackAuth(ctx context.Context, open func(string), state string, authURL func(redirect string) (string, error)) (code, redirect string, err error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	defer ln.Close()
	redirect = fmt.Sprintf("http://%s/callback", ln.Addr())
	u, err := authURL(redirect)
	if err != nil {
		return "", "", err
	}
	type result struct {
		code string
		err  error
	}
	got := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path != "/callback":
			http.NotFound(w, r)
			return
		case q.Get("state") != state:
			http.Error(w, "state mismatch", http.StatusBadRequest)
			return
		case q.Get("error") != "":
			got <- result{err: fmt.Errorf("%s: %s", q.Get("error"), q.Get("error_description"))}
			http.Error(w, "sign-in failed; see the terminal", http.StatusBadRequest)
			return
		}
		got <- result{code: q.Get("code")}
		fmt.Fprintln(w, "Signed in to Linear. You can close this tab.")
	})}
	go srv.Serve(ln)
	defer srv.Close()
	fmt.Fprintf(os.Stderr, "Sign in in your browser. If it doesn't open, visit:\n\n  %s\n\n", u)
	open(u)
	var res result
	select {
	case res = <-got:
	case <-ctx.Done():
		return "", "", errors.New("timed out waiting for the browser sign-in")
	}
	if res.err != nil {
		return "", "", res.err
	}
	return res.code, redirect, nil
}

func randString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// openBrowser hands the sign-in link to the PC to open, through the world the caller runs
// in (OutsideOpen, outside open): the browser is no longer the world's, so it outlives the
// command that asked (kb ordos-windows-apps-handed-to-windows). Outside a world nothing
// opens it; the link printed above is the way in.
func openBrowser(u string) {
	w, err := connect()
	if err != nil {
		return
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), worldWait)
	defer cancel()
	w.OutsideOpen(ctx, &lang.OutsideOpen{Program: &lang.Program{Argv: []string{u}}})
}

func (s *linearSession) initialize(ctx context.Context) error {
	_, err := s.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "agent-tools", "version": "1"},
	})
	return err
}

// call sends one JSON-RPC request to the MCP endpoint and returns its result. The server
// answers as plain JSON or as a one-message event stream; both carry the same object.
func (s *linearSession) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	tok, err := s.bearer(ctx)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, linearBase+"/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("linear: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: Linear refused the token", ErrLinearNotSignedIn)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("linear: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var data []string
		for _, line := range strings.Split(string(raw), "\n") {
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimSpace(rest))
			}
		}
		raw = []byte(strings.Join(data, ""))
	}
	var msg struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, fmt.Errorf("linear: %w", err)
	}
	if msg.Error != nil {
		return nil, errors.New("linear: " + msg.Error.Message)
	}
	return msg.Result, nil
}

type linearIssue struct {
	Identifier string `json:"id"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	State      string `json:"status"`
}

var uuidRule = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// linearSearch finds the tickets whose title or description names a Wiz rule id. The
// MCP search is fuzzy, so a hit counts only where the rule id really appears. A ticket
// written by hand names a UUID rule by its first eight characters (ISEC-2051:
// "214082b1"), so a UUID with no hit in full is searched again by that prefix.
func linearSearch(ruleID string) ([]linearIssue, error) {
	s, err := readLinearSession(linearHTTP())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.initialize(ctx); err != nil {
		return nil, err
	}
	issues, err := s.searchIssues(ctx, ruleID)
	if err != nil || len(issues) > 0 || !uuidRule.MatchString(ruleID) {
		return issues, err
	}
	return s.searchIssues(ctx, ruleID[:8])
}

func (s *linearSession) searchIssues(ctx context.Context, needle string) ([]linearIssue, error) {
	res, err := s.call(ctx, "tools/call", map[string]any{
		"name": "list_issues",
		"arguments": map[string]any{
			"query": needle, "limit": 10,
			"fields": []string{"id", "title", "url", "status", "description"},
		},
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, fmt.Errorf("linear: %w", err)
	}
	var issues []linearIssue
	lower := strings.ToLower(needle)
	for _, c := range out.Content {
		if c.Type != "text" {
			continue
		}
		if out.IsError {
			return nil, errors.New("linear: " + c.Text)
		}
		var page struct {
			Issues []struct {
				linearIssue
				Description string `json:"description"`
			} `json:"issues"`
		}
		if err := json.Unmarshal([]byte(c.Text), &page); err != nil {
			return nil, fmt.Errorf("linear: %w", err)
		}
		for _, is := range page.Issues {
			if strings.Contains(strings.ToLower(is.Title+"\n"+is.Description), lower) {
				issues = append(issues, is.linearIssue)
			}
		}
	}
	return issues, nil
}

// LinearTicket is one Linear issue as the strip shows it.
type LinearTicket struct {
	Key, Title, URL, Status, Assignee, Priority, Project, Description string
}

// ReadLinearIssue reads one issue by its key (PE-1463) through the Linear MCP session.
func ReadLinearIssue(key string) (*LinearTicket, error) {
	s, err := readLinearSession(linearHTTP())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.initialize(ctx); err != nil {
		return nil, err
	}
	res, err := s.call(ctx, "tools/call", map[string]any{
		"name": "get_issue",
		"arguments": map[string]any{
			"id":     key,
			"fields": []string{"title", "url", "status", "assignee", "priority", "project", "description"},
		},
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, fmt.Errorf("linear: %w", err)
	}
	for _, c := range out.Content {
		if c.Type != "text" {
			continue
		}
		if out.IsError {
			return nil, errors.New("linear: " + c.Text)
		}
		var is struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			URL         string `json:"url"`
			Status      string `json:"status"`
			Assignee    string `json:"assignee"`
			Description string `json:"description"`
			Project     string `json:"project"`
			Priority    struct {
				Name string `json:"name"`
			} `json:"priority"`
		}
		if err := json.Unmarshal([]byte(c.Text), &is); err != nil {
			return nil, fmt.Errorf("linear: %w", err)
		}
		return &LinearTicket{Key: is.ID, Title: is.Title, URL: is.URL, Status: is.Status, Assignee: is.Assignee,
			Priority: is.Priority.Name, Project: is.Project, Description: is.Description}, nil
	}
	return nil, fmt.Errorf("linear: no issue %s", key)
}
