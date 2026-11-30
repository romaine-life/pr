package pr

import (
	"errors"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// A commit made straight to a Forgejo repo's default branch, with no PR before it, is
// handed over like a merged PR (AGT-55): an at menu edit, which fzt-frontend commits to
// romaine-life/at main. strip-owner follows it from the run on the commit to delivered,
// holds the session meanwhile, and wakes it with what stops it, with
// the same posts a PR gets; delivered, it wakes nobody and its window is alerted (AGT-83). Its
// record has no number; its merge commit is the commit.

// HandCommit gives repo's commit sha over to strip-owner to follow to delivered. The
// caller stops.
func HandCommit(repo, sha string) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	n, err := readCommit(c, repo, sha)
	if err != nil {
		return err
	}
	n.Updated, n.Pane, n.Session = time.Now().Unix(), os.Getenv("TMUX_PANE"), CurrentSession()
	if err := records.Call("note", n, nil); err != nil {
		return err
	}
	var listening bool
	if err := records.Call("land", Note{Host: n.Host, Repo: n.Repo, Merge: n.Merge, Session: n.Session}, &listening); err != nil {
		return err
	}
	if !listening {
		return errors.New("strip-owner isn't listening for Forgejo's events: no ntfy token on this PC")
	}
	showHold("delivering " + path.Base(repo) + " " + short(sha))
	return nil
}

// RefreshCommit reads a commit handed over again for the strip: the run on it.
func RefreshCommit(n Note) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	read, err := readCommit(c, n.Repo, n.Merge)
	if err != nil {
		return err
	}
	read.Updated = time.Now().Unix()
	return records.Call("note", read, nil)
}

// readCommit is a commit's record: merged when it was committed, titled by its subject,
// with the run on it as its release.
func readCommit(c *forgejo.Client, repo, sha string) (Note, error) {
	info, err := c.CommitOf(repo, sha)
	if err != nil {
		return Note{}, err
	}
	if info.SHA == "" {
		return Note{}, errors.New(repo + " has no commit " + sha)
	}
	committed := unix(info.Commit.Committer.Date)
	title, _, _ := strings.Cut(strings.TrimSpace(info.Commit.Message), "\n")
	st := mergeStages(c, repo, info.SHA, committed, stages{})
	return Note{Host: forgejo.Host, Repo: repo, Title: title, URL: info.HTMLURL, State: "merged",
		Detail: "committed as " + short(info.SHA), Head: info.SHA, Merged: committed, Merge: st.merge,
		Release: st.release, ReleaseStarted: st.releaseStarted, Released: st.released, ReleaseRun: st.releaseRun}, nil
}

// commitURL is a commit's page on the home Forgejo.
var commitURL = regexp.MustCompile(`^https://` + regexp.QuoteMeta(forgejo.Host) + `/([^/]+/[^/]+)/commit/([0-9a-f]{40})$`)

// ParseCommit reads a commit handed over from its page, the first argument: a record that
// names it, with no number.
func ParseCommit(args []string) (Note, bool) {
	if len(args) == 0 {
		return Note{}, false
	}
	m := commitURL.FindStringSubmatch(args[0])
	if m == nil {
		return Note{}, false
	}
	return Note{Host: forgejo.Host, Repo: m[1], Merge: m[2], URL: args[0]}, true
}
