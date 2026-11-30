package pr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// Failure is what a failed read says about the PR.
type Failure int

const (
	// Unread is a read that failed while the host answers; the PR is read again later.
	Unread Failure = iota
	// Gone is a PR that no longer exists, which no retry can change.
	Gone
	// Unreachable is Forgejo not answering, so nothing is known about the PR.
	Unreachable
)

// Diagnose says what err, from reading ref, means. A not-found is the PR gone only when
// Forgejo answers and a second read of the PR itself misses too, since a read makes
// several calls and any of them can be the 404.
func Diagnose(ref Ref, err error) Failure {
	if !ref.onForgejo() {
		// A repo it can't resolve is an account that can't see it, not a PR gone.
		if strings.Contains(err.Error(), "Could not resolve to a PullRequest") {
			return Gone
		}
		return Unread
	}
	if errors.Is(err, forgejo.ErrUnreachable) {
		return Unreachable
	}
	if !errors.Is(err, forgejo.ErrNotFound) {
		return Unread
	}
	c, err := forgejo.New()
	if err != nil {
		return Unread
	}
	return confirmGone(c, ref)
}

func confirmGone(c *forgejo.Client, ref Ref) Failure {
	if !c.Answers() {
		return Unreachable
	}
	_, err := c.PR(ref.Repo, ref.Number)
	switch {
	case errors.Is(err, forgejo.ErrNotFound):
		return Gone
	case errors.Is(err, forgejo.ErrUnreachable):
		return Unreachable
	}
	return Unread
}

// Refresh reads a PR again for the strip. With update it also keeps the PR fresh: it
// updates a branch behind the default branch and flags one that conflicts, leaving
// stacked PRs (base not the default branch) alone. strip-owner updates only when the
// base has moved, never because a session came back to a PR it read long ago.
func Refresh(ref Ref, update bool) error {
	if _, err := read(ref, "", false, io.Discard); err != nil {
		return err
	}
	if !update {
		return nil
	}
	stamp := func() string { return time.Now().Format("15:04:05") }
	if ref.onForgejo() {
		forgejoFresh(ref, os.Stderr, stamp)
		return nil
	}
	return githubFresh(ref, os.Stderr, stamp)
}

func githubFresh(ref Ref, w io.Writer, stamp func() string) error {
	var pr struct {
		State            string
		MergeStateStatus string `json:"mergeStateStatus"`
		BaseRefName      string `json:"baseRefName"`
		HeadRefOid       string `json:"headRefOid"`
		MergeCommit      *struct {
			Oid string `json:"oid"`
		} `json:"mergeCommit"`
	}
	if err := ghJSON(&pr, "pr", "view", ref.n(), "--repo", ref.Repo, "--json", "state,mergeStateStatus,baseRefName,headRefOid,mergeCommit"); err != nil {
		return err
	}
	switch pr.State {
	case "MERGED":
		oid := "-"
		if pr.MergeCommit != nil {
			oid = short(pr.MergeCommit.Oid)
		}
		note(ref, "merged", "merged as "+oid, "", "")
		return nil
	case "CLOSED":
		note(ref, "closed", "closed without merge", "", "")
		return nil
	}
	switch pr.MergeStateStatus {
	case "BEHIND":
		var repo struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := ghJSON(&repo, "api", "repos/"+ref.Repo); err != nil || pr.BaseRefName != repo.DefaultBranch {
			fmt.Fprintf(w, "%s %s behind %s, stacked: left alone\n", stamp(), ref, pr.BaseRefName)
			return nil
		}
		fmt.Fprintf(w, "%s %s behind %s: updating\n", stamp(), ref, pr.BaseRefName)
		if _, err := run("pr", "update-branch", ref.n(), "--repo", ref.Repo); err != nil {
			return err
		}
	case "DIRTY":
		fmt.Fprintf(w, "%s %s conflicts with %s: needs a rebase\n", stamp(), ref, pr.BaseRefName)
		note(ref, "conflict", "rebase onto "+pr.BaseRefName, "", "")
	}
	return nil
}
