package pr

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// AGENT-225: while the NAS is down, Forgejo's name can lead to its public address, where
// nginx answers 404 with nothing to every path. Only Forgejo answering, with the PR
// itself missing, is the PR gone.
func TestOnlyForgejoAnsweringCanSayAPRIsGone(t *testing.T) {
	ref := Ref{Repo: "o/r", Number: 7, Host: forgejo.Host}
	for _, tc := range []struct {
		name    string
		version int
		pr      int
		want    Failure
	}{
		{"an nginx answering 404 to everything", 404, 404, Unreachable},
		{"Forgejo starting behind its proxy", 502, 502, Unreachable},
		{"Forgejo answering without the PR", 200, 404, Gone},
		{"another call of the read missing", 200, 200, Unread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/version":
					w.WriteHeader(tc.version)
					fmt.Fprint(w, `{"version":"x"}`)
				case "/repos/o/r/pulls/7":
					w.WriteHeader(tc.pr)
					fmt.Fprint(w, `{"number":7}`)
				default:
					t.Errorf("asked %s", r.URL.Path)
				}
			}))
			defer server.Close()
			c := &forgejo.Client{Base: server.URL, HTTP: server.Client()}
			if got := confirmGone(c, ref); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDiagnoseWithoutAsking(t *testing.T) {
	forgejoRef := Ref{Repo: "o/r", Number: 7, Host: forgejo.Host}
	github := Ref{Repo: "o/r", Number: 7}
	for _, tc := range []struct {
		ref  Ref
		err  error
		want Failure
	}{
		{forgejoRef, fmt.Errorf("GET x: %w", forgejo.ErrUnreachable), Unreachable},
		{forgejoRef, errors.New("GET x: 500 Internal Server Error"), Unread},
		{github, errors.New("GraphQL: Could not resolve to a PullRequest with the number of 7."), Gone},
		{github, errors.New("HTTP 502"), Unread},
		// An account that can't see a private repo is not the PR gone.
		{github, errors.New("GraphQL: Could not resolve to a Repository with the name 'o/r'."), Unread},
	} {
		if got := Diagnose(tc.ref, tc.err); got != tc.want {
			t.Errorf("%v: got %v, want %v", tc.err, got, tc.want)
		}
	}
}

// The work Mac reads its private personal repos as the account that sees them.
func TestAnOwnerIsReadAsTheAccountTheMachineNames(t *testing.T) {
	emu := filepath.Join(t.TempDir(), "gh-emu")
	t.Setenv(accountsEnv, "mine=personal, other=someone, emu="+emu+", bad=../gh")
	for args, want := range map[string]string{
		"pr view 53 --repo mine/tools":             "personal",
		"pr view 11 --repo emu/infra":              emu,
		"pr view 2 --repo bad/infra":               "",
		"api --paginate repos/mine/tools/pulls/53": "personal",
		"api orgs/other/teams?per_page=100":        "someone",
		"pr view 1 --repo work/app":                "",
		"auth status":                              "",
	} {
		if got := accountFor(argOwner(strings.Fields(args))); got != want {
			t.Errorf("%s: got %q, want %q", args, got, want)
		}
	}
	t.Setenv(accountsEnv, "")
	if got := accountFor("mine"); got != "" {
		t.Errorf("unset, mine read as %q", got)
	}
}
