package pr

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// moveWait is how long, in polls of moveEvery, a branch update is given to move the head.
var (
	moveTries = 30
	moveEvery = 3 * time.Second
)

// waitForHeadToMove: update-branch returns before the merge commit lands; waiting for
// the head to move keeps a watch from reading the old head's settled checks.
func waitForHeadToMove(ref Ref, before string) {
	for range moveTries {
		if sha, err := HeadSHA(ref); err == nil && sha != before {
			return
		}
		time.Sleep(moveEvery)
	}
}

// ReadyOptions are pull-request ready's switches.
type ReadyOptions struct {
	LocalDir  string
	AutoMerge bool
	DryRun    bool
	// AcceptFindings, when set, is posted on every Wiz finding with no disposition, so
	// handing over past one leaves its reason on the record.
	AcceptFindings string
	Queue          QueueOptions
}

// Ready hands a PR over, the write side of Status. In order: refuse if the local
// checkout has commits the remote lacks; update the branch when it is behind its base;
// wait for the checks on the resulting head to settle; refuse if any check failed;
// mark the PR ready; unless AutoMerge is off (a stacked child), arm squash auto-merge
// with branch deletion on GitHub if the repo allows it; print Status; and, not stacked,
// hand it to strip-owner (Hand), which lands it and follows it to delivered. On Forgejo a PR into
// the default branch is handed to merge-queue instead (forgejoReady). DryRun does the
// reads and prints the writes it would make.
func Ready(ref Ref, opt ReadyOptions, w io.Writer) error {
	if ref.onForgejo() {
		return forgejoReady(ref, opt, w)
	}
	write := func(args ...string) error {
		if opt.DryRun {
			fmt.Fprintf(w, "would run: gh %s\n", strings.Join(args, " "))
			return nil
		}
		_, err := run(args...)
		return err
	}
	var pr struct {
		State       string
		IsDraft     bool   `json:"isDraft"`
		HeadRefName string `json:"headRefName"`
		BaseRefName string `json:"baseRefName"`
		HeadRefOid  string `json:"headRefOid"`
		// ReviewDecision is empty where the base requires no review.
		ReviewDecision string `json:"reviewDecision"`
	}
	if err := ghJSON(&pr, "pr", "view", ref.n(), "--repo", ref.Repo, "--json", "state,isDraft,headRefName,baseRefName,headRefOid,reviewDecision"); err != nil {
		return err
	}
	if pr.State != "OPEN" {
		return fmt.Errorf("%s is %s", ref, pr.State)
	}
	if opt.LocalDir != "" {
		if out, err := exec.Command("git", "-C", opt.LocalDir, "fetch", "-q", "origin", pr.HeadRefName).CombinedOutput(); err != nil {
			return fmt.Errorf("git fetch in %s: %s", opt.LocalDir, strings.TrimSpace(string(out)))
		}
		out, err := exec.Command("git", "-C", opt.LocalDir, "rev-list", "--count", "origin/"+pr.HeadRefName+"..HEAD").Output()
		if err != nil {
			return fmt.Errorf("git rev-list in %s: %v", opt.LocalDir, err)
		}
		if ahead := strings.TrimSpace(string(out)); ahead != "0" {
			return fmt.Errorf("%s has %s commit(s) not on origin/%s; push first", opt.LocalDir, ahead, pr.HeadRefName)
		}
	}

	var compare struct {
		BehindBy int `json:"behind_by"`
	}
	if err := ghJSON(&compare, "api", fmt.Sprintf("repos/%s/compare/%s...%s", ref.Repo, pr.BaseRefName, pr.HeadRefOid)); err != nil {
		return err
	}
	if compare.BehindBy != 0 {
		if err := write("pr", "update-branch", ref.n(), "--repo", ref.Repo); err != nil {
			return err
		}
		if !opt.DryRun {
			waitForHeadToMove(ref, pr.HeadRefOid)
		}
	}

	if !opt.DryRun {
		if err := Watch(ref, "", 30*time.Minute, io.Discard); err != nil && !errors.Is(err, ErrNotGreen) {
			return err
		}
	}

	var shown bytes.Buffer
	ci, err := read(ref, opt.LocalDir, true, &shown)
	if err != nil {
		w.Write(shown.Bytes())
		return err
	}
	if ci.Failing > 0 || ci.Pending > 0 || ci.Checks == 0 {
		w.Write(shown.Bytes())
		return fmt.Errorf("current head is not verified: checks=%d pending=%d failing=%d; not marking ready or merging", ci.Checks, ci.Pending, ci.Failing)
	}
	if len(ci.OpenFindings) > 0 {
		if opt.AcceptFindings == "" {
			w.Write(shown.Bytes())
			return fmt.Errorf("%d Wiz finding(s) have no disposition; work them, or --accept-findings \"<reason>\"", len(ci.OpenFindings))
		}
		out, err := run("api", "user", "--jq", ".login")
		if err != nil {
			return err
		}
		who := strings.TrimSpace(string(out))
		for _, id := range ci.OpenFindings {
			if err := write("api", "-X", "POST", fmt.Sprintf("repos/%s/pulls/%d/comments", ref.Repo, ref.Number),
				"-f", "body=Accepted without a disposition ("+who+"): "+opt.AcceptFindings, "-F", "in_reply_to="+strconv.FormatInt(id, 10)); err != nil {
				return err
			}
		}
	}
	sha, err := HeadSHA(ref)
	if err != nil {
		return err
	}

	if pr.IsDraft {
		if err := write("pr", "ready", ref.n(), "--repo", ref.Repo); err != nil {
			return err
		}
	}
	armed := false
	if opt.AutoMerge {
		var repo struct {
			AllowAutoMerge bool `json:"allow_auto_merge"`
		}
		if err := ghJSON(&repo, "api", "repos/"+ref.Repo); err != nil {
			return err
		}
		if repo.AllowAutoMerge {
			if err := write("pr", "merge", ref.n(), "--repo", ref.Repo, "--auto", "--squash", "--delete-branch", "--match-head-commit", sha); err != nil {
				return err
			}
			armed = true
		} else {
			fmt.Fprintf(os.Stderr, "auto-merge is off in %s: not armed\n", ref.Repo)
		}
	}
	if err := queueForReview(ref, opt.Queue, opt.DryRun, w); err != nil {
		fmt.Fprintf(os.Stderr, "not queued for review: %v\n", err)
	}
	if err := Status(ref, opt.LocalDir, w); err != nil {
		return err
	}
	// A stacked child stays the session's (AutoMerge off), as on Forgejo.
	if opt.AutoMerge && !opt.DryRun {
		if err := handOver(ref); err != nil {
			fmt.Fprintf(w, "\nnot handed to strip-owner: %v\n", err)
			return nil
		}
		fmt.Fprintf(w, "\nhanded to strip-owner: %s, and it follows it to delivered: its merge's apply passed, and any Forgejo repo that takes it up released and installed it. Nothing to wait for here.\n", mergesWhen(pr.ReviewDecision, armed))
		sayHandedOff(w)
	}
	return nil
}

// mergesWhen says what merges a handed-over GitHub PR, as GitHubLand decides it: GitHub
// itself where auto-merge is armed, otherwise strip-owner, once green, and once approved
// only where the base requires a review (AHT-173: a repo requiring none merges on green).
func mergesWhen(reviewDecision string, armed bool) string {
	who := "it merges"
	if armed {
		who = "GitHub's auto-merge merges it"
	}
	switch reviewDecision {
	case "REVIEW_REQUIRED", "CHANGES_REQUESTED":
		return who + " once approved and green"
	case "APPROVED":
		return who + " once green; it is approved"
	}
	return who + " once green; its base requires no approval, so none is waited for"
}
