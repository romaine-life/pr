package pr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/strip-protocol"
	"forgejo.romaine.life/romaine-life/strip-store"
)

// fakeGH stands in for gh: each call is answered from the first fixture whose needle the
// command line contains (a needle starting with = must be the whole line), and fails
// loudly on one it has no fixture for. It returns the calls made.
func fakeGH(t *testing.T, fixtures map[string]string, more ...map[string]string) *[]string {
	t.Helper()
	for _, m := range more {
		for k, v := range m {
			if _, ok := fixtures[k]; !ok {
				fixtures[k] = v
			}
		}
	}
	var calls []string
	old := run
	run = func(args ...string) ([]byte, error) {
		line := strings.Join(args, " ")
		calls = append(calls, line)
		for needle, body := range fixtures {
			if exact, ok := strings.CutPrefix(needle, "="); ok && line == exact {
				return []byte(body), nil
			}
		}
		for needle, body := range fixtures {
			if !strings.HasPrefix(needle, "=") && strings.Contains(line, needle) {
				return []byte(body), nil
			}
		}
		return nil, fmt.Errorf("no fixture for gh %s", line)
	}
	t.Cleanup(func() { run = old })
	return &calls
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

// isolate gives a test its own strip owner and state folder, so notes and the Linear
// session stay in it.
func isolate(t *testing.T) *stripstore.Server {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SESSION_ID", "test-session")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "")
	return useOwner(t)
}

func wizComment(id int64, path string, line int, ruleID string) map[string]any {
	return map[string]any{
		"id": id, "path": path, "line": line, "in_reply_to_id": 0,
		"user": map[string]string{"login": "wiz-f506a57759[bot]"},
		"body": "<img alt=\"Low\"> **`Workflow should not use version pinning for third-party actions`** on resource `jobs.plan.steps[1].uses`\n\nRule ID: " + ruleID,
	}
}

func reply(id, to int64, body string) map[string]any {
	return map[string]any{"id": id, "in_reply_to_id": to, "user": map[string]string{"login": "nelson"}, "body": body}
}

func noThreads() string {
	return js(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}}}}}})
}

func held(t *testing.T, server *stripstore.Server, repo string, n int) records.Note {
	t.Helper()
	for _, r := range server.Store.Conversation("test", "test-session").PRs {
		if r.Repo == repo && r.Number == n {
			return r
		}
	}
	t.Fatalf("the strip holds nothing for %s#%d", repo, n)
	return records.Note{}
}

func TestStatusReadsFindingsReviewsAndState(t *testing.T) {
	server := isolate(t)
	const rule = "417ada32-3176-4439-a2a2-0b7c6a84b840"
	pr := map[string]any{
		"title": "feat: a thing", "state": "OPEN", "isDraft": false,
		"reviewDecision": "REVIEW_REQUIRED", "autoMergeRequest": nil, "reviewRequests": []any{},
		"headRefOid": "65b038856d0dbb26ace7885ea664731efef6544e", "headRefName": "feat/x", "baseRefName": "main",
		"mergedAt": nil, "url": "https://github.com/o/r/pull/7",
		"reviews": []map[string]any{{"author": map[string]string{"login": "sec1"}, "state": "APPROVED"}},
		"files":   []map[string]string{{"path": ".github/workflows/ci.yaml"}, {"path": "firewall/rules.tf"}},
	}
	conversation := []map[string]any{
		{"user": map[string]string{"login": "claude[bot]", "type": "Bot"}, "body": "<!-- claude-code-security-review-summary -->\n**Gate:** PASS"},
		{"user": map[string]string{"login": "tf[bot]", "type": "Bot"}, "body": "<!-- terraform-plan-report:prod -->\n**Terraform plan** `prod`\n+ 1 to add\n~ 0 to change\n[plan](https://backstage.example/plan/1)"},
	}
	// Two runs of ci on the same head: the newer (higher id) is what the PR shows.
	checks := []map[string]any{
		{"id": 10, "name": "Wiz IaC Scanner", "status": "completed", "conclusion": "neutral"},
		{"id": 2, "name": "ci", "status": "completed", "conclusion": "failure"},
		{"id": 3, "name": "ci", "status": "completed", "conclusion": "success"},
	}
	comments := []map[string]any{
		wizComment(100, ".github/workflows/ci.yaml", 12, rule),
		reply(101, 100, "ISEC-2029"),
		wizComment(200, ".github/workflows/ci.yaml", 40, rule),
		wizComment(300, "firewall/rules.tf", 3, "WS-GO-01181"),
		reply(301, 300, "Code change: the block was removed"),
	}
	threads := map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": false},
		"nodes": []map[string]any{
			{"isResolved": false, "isOutdated": false, "comments": map[string]any{"nodes": []map[string]any{{"databaseId": 100}}}},
			{"isResolved": false, "isOutdated": true, "comments": map[string]any{"nodes": []map[string]any{{"databaseId": 200}}}},
			{"isResolved": true, "isOutdated": true, "resolvedBy": map[string]string{"login": "wiz-f506a57759[bot]"},
				"comments": map[string]any{"nodes": []map[string]any{{"databaseId": 300}}}},
		},
	}}}}}
	rules := []map[string]any{{"type": "pull_request", "parameters": map[string]any{
		"required_approving_review_count": 1,
		"required_reviewers":              []map[string]any{{"file_patterns": []string{"firewall/*"}, "minimum_approvals": 1, "reviewer": map[string]any{"id": 7}}},
	}}}
	fakeGH(t, map[string]string{
		"pr view":                    js(pr),
		"compare/":                   `{"behind_by":0}`,
		"check-runs":                 js(map[string]any{"check_runs": checks}),
		"/status":                    js(map[string]any{"statuses": []any{}}),
		"pulls/7/comments":           js(comments),
		"issues/7/comments":          js(conversation),
		"graphql":                    js(threads),
		"rules/branches":             js(rules),
		"teams?per_page":             js([]map[string]any{{"id": 7, "slug": "stlr-persona-terraform-security"}}),
		"terraform-security/members": js([]map[string]any{{"login": "someone-else"}}),
	})

	// Linear's MCP server answers the rule id with a fuzzy page; only the ticket that
	// names the rule in its text counts.
	var asked []string
	linear := fakeLinearMCP(t, func(query, auth string) string {
		asked = append(asked, auth+" "+query)
		return `{"issues":[{"id":"ISEC-2029","title":"Wiz CIWorkflow-008 on in-house actions","url":"https://linear.app/x/issue/ISEC-2029","status":"Triage","description":"Wiz rule ` + "`" + rule + "`" + ` fires on…"},{"id":"COMPASS-51","title":"STRIDE threat assessment","url":"https://linear.app/x/issue/COMPASS-51","status":"Done","description":"unrelated"}],"hasNextPage":false}`
	})
	writeLinearSession(t, linear, "tok_test")

	var b bytes.Buffer
	ci, err := read(Ref{Repo: "o/r", Number: 7}, "", true, &b)
	out := b.String()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"NEUTRAL (non-blocking findings; read the check) Wiz IaC Scanner",
		"SUCCESS      ci",
		"stlr-persona-terraform-security must approve (1) on firewall/*: owes approval",
		"disposition: request to Security on record: ISEC-2029",
		"disposition: NONE ON RECORD",
		"Linear: ISEC-2029 (Triage) Wiz CIWorkflow-008 on in-house actions",
		"reply ISEC-2029 on this thread to record it",
		"closed by code change: Wiz resolved it after its scan on 65b0388; reply: Code change: the block was removed",
		"4. Merge only when every Wiz thread carries a disposition.",
		"open finding comment ids: 200",
		"CLAUDE SECURITY REVIEW: gate=PASS",
		"[prod] prod: + 1 to add; ~ 0 to change",
		"https://backstage.example/plan/1",
		"security scans clean: false   # claude gate=PASS wiz findings without a disposition=1",
		"required reviews in: false   # owed: stlr-persona-terraform-security",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FAILURE") {
		t.Errorf("a superseded check run's conclusion leaked:\n%s", out)
	}
	if len(ci.OpenFindings) != 1 || ci.OpenFindings[0] != 200 || ci.Plan != "https://backstage.example/plan/1" {
		t.Errorf("result = %+v", ci)
	}
	if n := held(t, server, "o/r", 7); n.State != "wiz 1" || n.Detail != "no disposition yet" {
		t.Errorf("strip = %s / %s", n.State, n.Detail)
	}
	if len(asked) != 1 || asked[0] != "Bearer tok_test "+rule {
		t.Errorf("linear asked %q, want one lookup of the open finding's rule id with the token", asked)
	}
	if strings.Contains(out, "COMPASS-51") {
		t.Errorf("a fuzzy hit that doesn't name the rule was printed:\n%s", out)
	}

	// strip-owner's own read doesn't ask Linear.
	asked = nil
	if _, err := read(Ref{Repo: "o/r", Number: 7}, "", false, &bytes.Buffer{}); err != nil || len(asked) != 0 {
		t.Errorf("a read without lookup asked Linear %q (%v)", asked, err)
	}
}

func TestAPRWithNoScannersReadsAsBefore(t *testing.T) {
	isolate(t)
	linearBase = "http://127.0.0.1:1"
	t.Cleanup(func() { linearBase = "https://mcp.linear.app" })
	pr := map[string]any{
		"title": "chore: bump", "state": "OPEN", "isDraft": true, "reviewDecision": "",
		"headRefOid": "abcdef0123456789", "headRefName": "b", "baseRefName": "main",
		"url": "https://github.com/o/r/pull/8", "reviews": []any{}, "files": []any{},
	}
	fakeGH(t, map[string]string{
		"pr view":        js(pr),
		"compare/":       `{"behind_by":2}`,
		"check-runs":     js(map[string]any{"check_runs": []map[string]any{{"id": 1, "name": "ci", "status": "in_progress"}}}),
		"/status":        js(map[string]any{"statuses": []any{}}),
		"/comments":      `[]`,
		"rules/branches": `[]`,
	})
	var b bytes.Buffer
	if _, err := read(Ref{Repo: "o/r", Number: 8}, "", true, &b); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	out := b.String()
	for _, want := range []string{"IN_PROGRESS  ci", "none (no pull_request rule on main)", "security scans clean: n/a"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, absent := range []string{"WIZ FINDINGS", "CLAUDE SECURITY REVIEW", "PLAN:", "required reviews in"} {
		if strings.Contains(out, absent) {
			t.Errorf("%q printed for a repo with no such thing:\n%s", absent, out)
		}
	}
}

func TestAReadWithoutLinearSaysWhatToSearch(t *testing.T) {
	server := isolate(t)
	linearBase = "http://127.0.0.1:1"
	t.Cleanup(func() { linearBase = "https://mcp.linear.app" })
	pr := map[string]any{
		"title": "x", "state": "OPEN", "headRefOid": "65b038856d0dbb26ace7885ea664731efef6544e", "headRefName": "b", "baseRefName": "main",
		"url": "https://github.com/o/r/pull/9", "reviews": []any{}, "files": []any{},
	}
	fakeGH(t, map[string]string{
		"pr view":           js(pr),
		"compare/":          `{"behind_by":0}`,
		"check-runs":        js(map[string]any{"check_runs": []map[string]any{{"id": 1, "name": "Wiz SAST Scanner", "status": "completed", "conclusion": "neutral"}}}),
		"/status":           js(map[string]any{"statuses": []any{}}),
		"pulls/9/comments":  js([]map[string]any{wizComment(500, "a.go", 1, "WS-GO-00056")}),
		"issues/9/comments": `[]`,
		"graphql":           noThreads(),
		"rules/branches":    `[]`,
	})
	var b bytes.Buffer
	if _, err := read(Ref{Repo: "o/r", Number: 9}, "", true, &b); err != nil {
		t.Fatalf("not being signed in to Linear must not fail the read: %v\n%s", err, b.String())
	}
	if !strings.Contains(b.String(), "Linear: search Linear for rule WS-GO-00056") || held(t, server, "o/r", 9).State != "wiz 1" {
		t.Errorf("output:\n%s", b.String())
	}
}

func TestGitHubStateFollowsTheReviewDecision(t *testing.T) {
	base := githubPR{State: "OPEN", ReviewDecision: "APPROVED", AutoMergeRequest: map[string]any{"enabledAt": "x"}}
	if s, d := githubState(base, 0, 0, 0, "PASS", 0, 1, nil); s != "APPROVED" || d != "auto-merge armed" {
		t.Errorf("approved+armed = %s/%s", s, d)
	}
	base.ReviewDecision = "CHANGES_REQUESTED"
	base.Reviews = append(base.Reviews, struct {
		Author user
		State  string
	}{user{Login: "chris"}, "CHANGES_REQUESTED"})
	if s, d := githubState(base, 0, 0, 0, "PASS", 0, 1, nil); s != "changes req." || d != "chris requested changes" {
		t.Errorf("changes = %s/%s", s, d)
	}
	base.ReviewDecision, base.AutoMergeRequest = "REVIEW_REQUIRED", nil
	if s, d := githubState(base, 0, 0, 0, "PASS", 0, 1, []string{"terraform-security"}); s != "awaiting" || d != "terraform-security" {
		t.Errorf("awaiting = %s/%s", s, d)
	}
	base.IsDraft = true
	if s, d := githubState(base, 0, 0, 0, "PASS", 0, 1, nil); s != "draft" || d != "checks green, still draft" {
		t.Errorf("draft = %s/%s", s, d)
	}
	if s, _ := githubState(base, 0, 0, 0, "FAIL", 0, 1, nil); s != "claude review" {
		t.Errorf("gate FAIL = %s", s)
	}
	if s, d := githubState(base, 0, 0, 2, "PASS", 0, 1, nil); s != "wiz 2" || d != "no disposition yet" {
		t.Errorf("findings = %s/%s", s, d)
	}
	if s, _ := githubState(githubPR{State: "MERGED", MergedAt: "2026-10-30T02:06:32Z"}, 0, 0, 0, "", 0, 1, nil); s != "merged" {
		t.Errorf("merged = %s", s)
	}
}

func TestWhatGitHubSaysIsCheckedBeforeItReachesArgv(t *testing.T) {
	for _, ok := range []string{"main", "feat/pe-1243-x", "release-1.2", "a.b/c_d"} {
		if err := checkBranch(ok); err != nil {
			t.Errorf("checkBranch(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-x", "--repo=o/r", "a..b", "a b", "a~1", "x/", ".hidden", "a/.b", "a.lock", "a^", "a:b", "a?", "a[b", "a\\b", "a@{b", "a//b"} {
		if err := checkBranch(bad); err == nil {
			t.Errorf("checkBranch(%q) passed", bad)
		}
	}
	for _, bad := range []string{"-x", "65B0388", "abc", "65b0388 --x", ""} {
		if _, err := checkSHA(bad); err == nil {
			t.Errorf("checkSHA(%q) passed", bad)
		}
	}
}

// fakeLinearMCP stands in for mcp.linear.app: OAuth discovery, client registration, the
// token endpoint, and an MCP endpoint whose list_issues tool answers with issues(query,
// bearer).
func fakeLinearMCP(t *testing.T, issues func(query, auth string) string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"authorization_endpoint":%q,"token_endpoint":%q,"registration_endpoint":%q}`, srv.URL+"/authorize", srv.URL+"/token", srv.URL+"/register")
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var reg struct {
			URIs   []string `json:"redirect_uris"`
			Method string   `json:"token_endpoint_auth_method"`
		}
		json.NewDecoder(r.Body).Decode(&reg)
		if len(reg.URIs) != 1 || reg.Method != "none" {
			http.Error(w, "bad registration", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"client_id":"cid-1"}`)
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "cid-1" || q.Get("scope") != "read" || q.Get("code_challenge_method") != "S256" {
			http.Error(w, "bad authorize", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=c0de&state="+q.Get("state"), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "c0de" || r.Form.Get("code_verifier") == "" || r.Form.Get("client_id") != "cid-1" {
				http.Error(w, "bad code", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"access_token":"tok_1","refresh_token":"r_1","expires_in":3600}`)
		case "refresh_token":
			if r.Form.Get("refresh_token") != "r_1" {
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"no"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"tok_2","refresh_token":"r_2","expires_in":3600}`)
		}
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		switch req.Method {
		case "initialize":
			fmt.Fprint(w, "event: message\ndata: {\"result\":{\"protocolVersion\":\"2025-06-18\"},\"jsonrpc\":\"2.0\",\"id\":1}\n\n")
		case "tools/call":
			q, _ := req.Params.Arguments["query"].(string)
			body, _ := json.Marshal(issues(q, r.Header.Get("Authorization")))
			fmt.Fprintf(w, "event: message\ndata: {\"result\":{\"content\":[{\"type\":\"text\",\"text\":%s}]},\"jsonrpc\":\"2.0\",\"id\":1}\n\n", body)
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	linearBase = srv.URL
	t.Cleanup(func() { linearBase = "https://mcp.linear.app" })
	return srv
}

func writeLinearSession(t *testing.T, srv *httptest.Server, token string) {
	t.Helper()
	s := &linearSession{ClientID: "cid-1", TokenEndpoint: srv.URL + "/token", AccessToken: token, RefreshToken: "r_1", Expiry: time.Now().Add(time.Hour)}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
}

func TestLinearLoginRegistersItselfAndRefreshes(t *testing.T) {
	isolate(t)
	srv := fakeLinearMCP(t, func(query, auth string) string {
		return `{"issues":[{"id":"ISEC-1","title":"names WS-X","url":"u","status":"Triage","description":""}],"hasNextPage":false}`
	})
	browse := func(u string) {
		go func() {
			if resp, err := http.Get(u); err == nil {
				resp.Body.Close()
			}
		}()
	}
	s, err := linearLogin(context.Background(), http.DefaultClient, browse)
	if err != nil {
		t.Fatal(err)
	}
	if s.ClientID != "cid-1" || s.AccessToken != "tok_1" || s.RefreshToken != "r_1" || s.TokenEndpoint != srv.URL+"/token" {
		t.Fatalf("session %+v", s)
	}
	// Windows has no owner-only mode bits to read back.
	if info, _ := os.Stat(linearFile()); info == nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("session file missing or mode wrong: %v", info)
	}
	// Expired: the next lookup refreshes with the rotated token and goes on.
	s.Expiry = time.Now().Add(-time.Minute)
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	issues, err := linearSearch("WS-X")
	if err != nil || len(issues) != 1 || issues[0].Identifier != "ISEC-1" || issues[0].State != "Triage" {
		t.Fatalf("search after refresh: %v %+v", err, issues)
	}
	fresh, err := readLinearSession(http.DefaultClient)
	if err != nil || fresh.AccessToken != "tok_2" || fresh.RefreshToken != "r_2" {
		t.Fatalf("refreshed session %+v %v", fresh, err)
	}
}

func TestLinearSearchFallsBackToTheRulePrefix(t *testing.T) {
	isolate(t)
	const rule = "214082b1-2c96-4180-89e1-46401fd5dbe5"
	var asked []string
	srv := fakeLinearMCP(t, func(query, auth string) string {
		asked = append(asked, query)
		if query == rule {
			return `{"issues":[],"hasNextPage":false}`
		}
		return `{"issues":[{"id":"ISEC-2051","title":"Wiz IaC findings on a storage account","url":"u","status":"Triage","description":"Request logging, five rules (214082b1, 47b49a65)."}],"hasNextPage":false}`
	})
	writeLinearSession(t, srv, "tok")
	issues, err := linearSearch(rule)
	if err != nil || len(issues) != 1 || issues[0].Identifier != "ISEC-2051" {
		t.Fatalf("issues %+v err %v", issues, err)
	}
	if strings.Join(asked, ",") != rule+",214082b1" {
		t.Errorf("asked %v", asked)
	}
	asked = nil
	if _, err := linearSearch("WS-GO-00056"); err != nil || len(asked) != 1 {
		t.Errorf("a rule id that isn't a UUID: asked %v err %v", asked, err)
	}
}

// nudge#34: a ruleset asking only for a code owner's approval names no team, so only
// GitHub's review decision says it is still owed.
func TestACodeOwnerReviewStillOwedIsNotReviewsIn(t *testing.T) {
	isolate(t)
	linearBase = "http://127.0.0.1:1"
	t.Cleanup(func() { linearBase = "https://mcp.linear.app" })
	pr := map[string]any{
		"title": "fix: x", "state": "OPEN", "reviewDecision": "REVIEW_REQUIRED",
		"headRefOid": "abcdef0123456789", "headRefName": "b", "baseRefName": "main",
		"url": "https://github.com/o/r/pull/34", "reviews": []any{}, "files": []map[string]string{{"path": "main.go"}},
	}
	fakeGH(t, map[string]string{
		"pr view":    js(pr),
		"compare/":   `{"behind_by":0}`,
		"check-runs": js(map[string]any{"check_runs": []map[string]any{{"id": 1, "name": "ci", "status": "completed", "conclusion": "success"}}}),
		"/status":    js(map[string]any{"statuses": []any{}}),
		"/comments":  `[]`,
		"rules/branches": js([]map[string]any{{"type": "pull_request", "parameters": map[string]any{
			"required_approving_review_count": 1, "require_code_owner_review": true,
		}}}),
		"CODEOWNERS": "", // no CODEOWNERS file at any of the paths
	})
	var b bytes.Buffer
	if _, err := read(Ref{Repo: "o/r", Number: 34}, "", true, &b); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	if want := "required reviews in: false   # GitHub's review decision is REVIEW_REQUIRED"; !strings.Contains(b.String(), want) {
		t.Errorf("missing %q in:\n%s", want, b.String())
	}
}

// PE-1657: a lead's approval met the code owner rule, but the row only said "code
// owner review required" and was read as still owed.
func TestACodeOwnerRowSaysWhoApproved(t *testing.T) {
	isolate(t)
	linearBase = "http://127.0.0.1:1"
	t.Cleanup(func() { linearBase = "https://mcp.linear.app" })
	codeowners := base64.StdEncoding.EncodeToString([]byte("/docs/ @o/leads\n/infra/ @o/infra\n"))
	for _, tc := range []struct {
		decision, reviewer, want string
	}{
		{"APPROVED", "lead1", "  code owners o/leads on docs/a.md: APPROVED by lead1"},
		{"REVIEW_REQUIRED", "someone", "  code owners o/leads on docs/a.md: owes approval"},
	} {
		pr := map[string]any{
			"title": "docs: x", "state": "OPEN", "reviewDecision": tc.decision,
			"headRefOid": "abcdef0123456789", "headRefName": "b", "baseRefName": "main",
			"url":     "https://github.com/o/r/pull/1",
			"reviews": []map[string]any{{"author": map[string]string{"login": tc.reviewer}, "state": "APPROVED"}},
			"files":   []map[string]string{{"path": "docs/a.md"}},
		}
		fakeGH(t, map[string]string{
			"pr view":    js(pr),
			"compare/":   `{"behind_by":0}`,
			"check-runs": js(map[string]any{"check_runs": []map[string]any{{"id": 1, "name": "ci", "status": "completed", "conclusion": "success"}}}),
			"/status":    js(map[string]any{"statuses": []any{}}),
			"/comments":  `[]`,
			"rules/branches": js([]map[string]any{{"type": "pull_request", "parameters": map[string]any{
				"required_approving_review_count": 1, "require_code_owner_review": true,
			}}}),
			"CODEOWNERS":          codeowners,
			"teams/leads/members": `[{"login":"lead1"},{"login":"lead2"}]`,
		})
		var b bytes.Buffer
		if _, err := read(Ref{Repo: "o/r", Number: 1}, "", true, &b); err != nil {
			t.Fatalf("%v\n%s", err, b.String())
		}
		if !strings.Contains(b.String(), tc.want+"\n") {
			t.Errorf("%s: missing %q in:\n%s", tc.decision, tc.want, b.String())
		}
	}
}

func TestReviewsLineAgreesWithTheReviewDecision(t *testing.T) {
	for _, tc := range []struct {
		decision string
		owed     []string
		want     string
	}{
		{"REVIEW_REQUIRED", nil, "false"},
		{"CHANGES_REQUESTED", nil, "false"},
		{"APPROVED", []string{"stlr-persona-terraform-security"}, "false   # owed: stlr-persona-terraform-security"},
		{"APPROVED", nil, "true"},
		{"", nil, "true"},
	} {
		if got := reviewsLine(tc.decision, tc.owed); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s %v: got %q", tc.decision, tc.owed, got)
		}
	}
}

func TestGlobMatchCrossesSegmentsOnlyWithDoubleStar(t *testing.T) {
	for _, tc := range []struct {
		pat, name string
		want      bool
	}{
		{"firewall-rules/**", "firewall-rules/ncus/apps-aks-prior-auth-availity.yaml", true},
		{"firewall-rules/**", "firewall-rules/_sets.yaml", true},
		{"firewall-rules/**", "other/firewall-rules/x.yaml", false},
		{"**/*.tf", "main.tf", true},
		{"**/*.tf", "modules/a/main.tf", true},
		{"firewall/*", "firewall/rules.tf", true},
		{"firewall/*", "firewall/ncus/rules.tf", false},
		{"a?c", "abc", true},
		{"a.c", "abc", false},
	} {
		if got := globMatch(tc.pat, tc.name); got != tc.want {
			t.Errorf("globMatch(%q, %q) = %t", tc.pat, tc.name, got)
		}
	}
}
