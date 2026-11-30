// Package pr is the pr tools (pull-request status, pull-request watch, pull-request ready, apply-watch, manual-apply,
// pr-merge-watch, pr-linear) and the hold they take: one fixed read of a pull request's
// state, waits on its CI, its hand-over, a loop keeping open PRs fresh, following a merged
// PR to delivered or through its apply, and the strip's record of each.
package pr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// run runs gh and returns its output. A variable so tests can stand in for it.
var run = func(args ...string) ([]byte, error) { return ghAs(accountFor(argOwner(args)), args...) }

// accountsEnv maps a GitHub owner to the signed-in gh account that reads its repos, as
// owner=account pairs separated by commas, on a machine whose active account can't see
// them all (the work Mac: romaine-life=nelsong6). An absolute path in place of the
// account is a gh config directory whose active account reads them, for an account kept
// out of the default one (the work Mac's EMU account). Unset, gh runs as the active account.
const accountsEnv = "PR_GH_ACCOUNTS"

func accountFor(owner string) string {
	for _, pair := range strings.Split(os.Getenv(accountsEnv), ",") {
		o, account, _ := strings.Cut(strings.TrimSpace(pair), "=")
		if owner != "" && o == owner && (validName.MatchString(account) || filepath.IsAbs(account)) {
			return account
		}
	}
	return ""
}

// ghAs runs gh as user, a gh config directory's active account when user is a path, or
// the active account when user is "".
func ghAs(user string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("gh", args...)
	if filepath.IsAbs(user) {
		cmd.Env = append(os.Environ(), "GH_CONFIG_DIR="+user, "GH_TOKEN=")
	} else if user != "" {
		token, err := exec.Command("gh", "auth", "token", "-u", user).Output()
		if err != nil {
			return nil, fmt.Errorf("gh auth token -u %s: %w", user, err)
		}
		cmd.Env = append(os.Environ(), "GH_TOKEN="+strings.TrimSpace(string(token)))
	}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("gh %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.Bytes(), nil
}

// argOwner is the repo owner a gh command line names: --repo's, or an API path's.
func argOwner(args []string) string {
	for i, a := range args {
		if a == "--repo" && i+1 < len(args) {
			owner, _, _ := strings.Cut(args[i+1], "/")
			return owner
		}
		for _, prefix := range []string{"repos/", "orgs/", "/repos/", "/orgs/"} {
			if rest, ok := strings.CutPrefix(a, prefix); ok {
				owner, _, _ := strings.Cut(rest, "/")
				return owner
			}
		}
	}
	return ""
}

// ghJSON decodes gh's output into v.
func ghJSON(v any, args ...string) error {
	out, err := run(args...)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, v)
}

// ghPages decodes every page `gh api --paginate` prints (one JSON value per page) and
// hands each to add.
func ghPages[T any](add func(T), args ...string) error {
	out, err := run(append([]string{"api", "--paginate"}, args...)...)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page T
		if err := dec.Decode(&page); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		add(page)
	}
}

// Ref names one pull request: on GitHub, or on the home Forgejo when Host is
// forgejo.Host.
type Ref struct {
	Repo   string // owner/repo
	Number int
	Host   string // "" for GitHub
}

func (r Ref) String() string {
	if r.Host != "" {
		return fmt.Sprintf("%s/%s#%d", r.Host, r.Repo, r.Number)
	}
	return fmt.Sprintf("%s#%d", r.Repo, r.Number)
}

// onForgejo is whether the PR is on the home Forgejo.
func (r Ref) onForgejo() bool { return r.Host == forgejo.Host }
func (r Ref) n() string       { return strconv.Itoa(r.Number) }

var prURL = regexp.MustCompile(`^https://github\.com/([^/]+/[^/]+)/pull/([0-9]+)`)
var forgejoURL = regexp.MustCompile(`^https://` + regexp.QuoteMeta(forgejo.Host) + `/([^/]+/[^/]+)/pulls/([0-9]+)`)
var digits = regexp.MustCompile(`^[0-9]+$`)

// ParseRef reads a PR from the front of args and returns it and how many arguments it
// used: its URL on either host, or its repo and number, the repo named as create names
// one (owner/repo, github.com/owner/repo, forgejo.romaine.life/owner/repo, or either
// host's https:// repo URL). A bare owner/repo is on GitHub.
func ParseRef(args []string) (Ref, int, error) {
	if len(args) > 0 {
		if m := prURL.FindStringSubmatch(args[0]); m != nil {
			n, _ := strconv.Atoi(m[2])
			return Ref{Repo: m[1], Number: n}, 1, nil
		}
		if m := forgejoURL.FindStringSubmatch(args[0]); m != nil {
			n, _ := strconv.Atoi(m[2])
			return Ref{Repo: m[1], Number: n, Host: forgejo.Host}, 1, nil
		}
	}
	if len(args) > 1 && digits.MatchString(args[1]) {
		n, _ := strconv.Atoi(args[1])
		if repo, host, ok := repoRef(args[0]); ok {
			return Ref{Repo: repo, Number: n, Host: host}, 2, nil
		}
		if owner := os.Getenv(ownerEnv); owner != "" && validName.MatchString(args[0]) {
			return Ref{Repo: owner + "/" + args[0], Number: n}, 2, nil
		}
	}
	return Ref{}, 0, errors.New("expected <owner/repo> <number> | github.com/<owner/repo> <number> | " + forgejo.Host + "/<owner/repo> <number> | <PR URL>, or <repo> <number> with " + ownerEnv + " set")
}

// repoRef reads a repo named as owner/repo, behind its host (github.com/ or
// forgejo.romaine.life/), or as that host's https:// URL, and returns owner/repo and
// the Ref host: "" for GitHub, the bare form included.
func repoRef(s string) (repo, host string, ok bool) {
	s = strings.TrimPrefix(s, "https://")
	if rest, found := strings.CutPrefix(s, forgejo.Host+"/"); found {
		s, host = rest, forgejo.Host
	} else {
		s = strings.TrimPrefix(s, "github.com/")
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	owner, name, found := strings.Cut(s, "/")
	if !found || !validName.MatchString(owner) || !validName.MatchString(name) {
		return "", "", false
	}
	return s, host, true
}

// ownerEnv names the GitHub owner a bare repo name belongs to, on a machine whose PRs
// are mostly one organization's.
const ownerEnv = "PR_OWNER"

var validName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ghOptional is a gh call that may fail for want of anything to read (an optional file,
// a team the token can't see); false says so.
func ghOptional(args ...string) ([]byte, bool) {
	out, err := run(args...)
	return out, err == nil
}

// HeadSHA is the PR's head commit.
func HeadSHA(ref Ref) (string, error) {
	if ref.onForgejo() {
		c, err := forgejo.New()
		if err != nil {
			return "", err
		}
		pr, err := c.PR(ref.Repo, ref.Number)
		if err != nil {
			return "", err
		}
		return pr.Head.SHA, nil
	}
	var v struct {
		HeadRefOid string `json:"headRefOid"`
	}
	err := ghJSON(&v, "pr", "view", ref.n(), "--repo", ref.Repo, "--json", "headRefOid")
	return v.HeadRefOid, err
}

type checkRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Started    string `json:"started_at"`
	Completed  string `json:"completed_at"`
	URL        string `json:"html_url"`
}

// newestRuns keeps each check's newest run: the API returns every run ever made on
// the sha, superseded ones included, and GitHub's PR view shows the newest per name.
func newestRuns(runs []checkRun) []checkRun {
	newest := map[string]checkRun{}
	for _, r := range runs {
		if cur, ok := newest[r.Name]; !ok || r.ID > cur.ID {
			newest[r.Name] = r
		}
	}
	out := make([]checkRun, 0, len(newest))
	for _, r := range newest {
		out = append(out, r)
	}
	return out
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// GH runs gh as the account that reads the repo its arguments name (PR_GH_ACCOUNTS),
// for the other agent tools that read GitHub (repo-read).
func GH(args ...string) ([]byte, error) { return run(args...) }
