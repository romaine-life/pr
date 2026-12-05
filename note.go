package pr

import (
	"fmt"
	"os"
	"regexp"
	"time"

	"forgejo.romaine.life/ordos/forgejo-api"
	"forgejo.romaine.life/ordos/strip-protocol"
)

var sessionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Note is one PR's row in the strip, held by strip-owner.
type Note = records.Note

// Identities are what make a tool's record link to a session (its pane is read only with
// one). A process that isn't one, whatever it inherited, clears them before it reads a PR.
var Identities = []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "CLAUDE_CODE_SESSION_ID"}

// Prefer Codex's identity over a Claude id inherited by its long-lived host.
func CurrentSession() string {
	for _, key := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "CLAUDE_CODE_SESSION_ID"} {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

// CurrentAgent is which agent CurrentSession's conversation is: codex or claude.
func CurrentAgent() string {
	if os.Getenv("CODEX_THREAD_ID") != "" || os.Getenv("CODEX_SESSION_ID") != "" {
		return "codex"
	}
	return "claude"
}

// note records the state for the strip. Title and URL come from gh when not given. A
// tool's answer doesn't depend on the strip, so a failure here is said, not returned.
func note(ref Ref, state, detail, title, url string) {
	noteRead(ref, state, detail, title, url, fullRead{})
}

// fullRead is what only a read of the whole PR knows.
type fullRead struct {
	head           string
	checks         []records.Check
	opened, merged int64
	stages         stages
	// queue and ahead are merge-queue's place for a PR waiting in line and the PR it links.
	queue, ahead string
}

// stages are the head's CI run and, once merged, the release run on the merge commit.
type stages struct {
	ciStarted, ciFinished    int64
	merge, release           string
	releaseStarted, released int64
	releaseRun               string
}

// noteRead is note from a read of the whole PR, which replaces its checks and times.
func noteRead(ref Ref, state, detail, title, url string, read fullRead) {
	if err := record(ref, state, detail, title, url, read); err != nil {
		fmt.Fprintf(os.Stderr, "the strip didn't get %s: %v\n", ref, err)
	}
}

func record(ref Ref, state, detail, title, url string, read fullRead) error {
	if (title == "" || url == "") && ref.onForgejo() {
		c, err := forgejo.New()
		if err != nil {
			return err
		}
		pr, err := c.PR(ref.Repo, ref.Number)
		if err != nil {
			return err
		}
		title, url = pr.Title, pr.HTMLURL
	}
	if title == "" || url == "" {
		var v struct{ Title, URL string }
		if err := ghJSON(&v, "pr", "view", ref.n(), "--repo", ref.Repo, "--json", "url,title"); err != nil {
			return err
		}
		title, url = v.Title, v.URL
	}
	return records.Call("note", Note{Host: ref.Host, Repo: ref.Repo, Number: ref.Number, Title: title, URL: url, State: state, Detail: detail,
		Updated: time.Now().Unix(), Pane: sessionPane(CurrentSession()), Session: CurrentSession(),
		Head: read.head, Checks: read.checks, Opened: read.opened, Merged: read.merged,
		CIStarted: read.stages.ciStarted, CIFinished: read.stages.ciFinished, Merge: read.stages.merge,
		Release: read.stages.release, ReleaseStarted: read.stages.releaseStarted, Released: read.stages.released,
		ReleaseRun: read.stages.releaseRun, Queue: read.queue, Ahead: read.ahead}, nil)
}

// Changed tells the owner something the strip shows changed outside the records, such
// as a pane starting a conversation.
func Changed() error { return records.Call("changed", nil, nil) }
