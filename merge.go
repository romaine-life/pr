package pr

import (
	"errors"
	"fmt"
	"io"
	"time"
)

// mergeEvery is the wait between merge-watch's polls; a variable so tests needn't wait.
var mergeEvery = time.Minute

type mergeView struct {
	State            string `json:"state"`
	IsDraft          bool   `json:"isDraft"`
	ReviewDecision   string `json:"reviewDecision"`
	MergeStateStatus string `json:"mergeStateStatus"`
	AutoMergeRequest any    `json:"autoMergeRequest"`
	HeadRefOid       string `json:"headRefOid"`
	BaseRefName      string `json:"baseRefName"`
}

// MergeWatch merges a handed-over PR once it is approved and green, where the repo has
// no auto-merge, so the reviewer's approval is the merge. Each poll: merged returns
// true; closed unmerged is ErrClosed. Otherwise it merges (squash, delete the branch,
// never admin) when the review decision is APPROVED, the PR isn't a draft, and the merge
// state is CLEAN (every required check passed, the branch is current, no conflict); a
// branch BEHIND its base is updated and the wait goes on with the new head. Where
// auto-merge is armed it only waits for GitHub, except that GitHub fires within a minute
// of approved and CLEAN, so after three polls saying it hasn't, the merge is ours, the
// same squash it would do. dryRun prints one poll and what it would do.
func MergeWatch(ref Ref, timeout time.Duration, dryRun bool, w io.Writer) (bool, error) {
	deadline := time.Now().Add(timeout)
	armedClean := 0
	for {
		var v mergeView
		if err := ghJSON(&v, "pr", "view", ref.n(), "--repo", ref.Repo, "--json",
			"state,isDraft,reviewDecision,mergeStateStatus,autoMergeRequest,headRefOid,baseRefName"); err != nil {
			return false, err
		}
		armed := v.AutoMergeRequest != nil
		line := fmt.Sprintf("%s %s head=%s state=%s draft=%t review=%s merge=%s auto-merge=%t",
			stamp(), ref, short(v.HeadRefOid), v.State, v.IsDraft, orElse(v.ReviewDecision, "NONE"), v.MergeStateStatus, armed)
		switch v.State {
		case "MERGED":
			fmt.Fprintln(w, line+": merged")
			return true, nil
		case "CLOSED":
			fmt.Fprintln(w, line+": closed unmerged")
			return false, ErrClosed
		}
		approvedClean := v.ReviewDecision == "APPROVED" && !v.IsDraft && v.MergeStateStatus == "CLEAN"
		switch {
		case armed && (!approvedClean || armedClean < 3):
			if approvedClean {
				armedClean++
			} else {
				armedClean = 0
			}
			fmt.Fprintln(w, line+": auto-merge armed, waiting for GitHub")
		case v.IsDraft || v.ReviewDecision != "APPROVED":
			fmt.Fprintln(w, line+": waiting for approval")
		case v.MergeStateStatus == "CLEAN":
			fmt.Fprintln(w, line+": approved and green, merging")
			if dryRun {
				return false, nil
			}
			sha, err := checkSHA(v.HeadRefOid)
			if err != nil {
				return false, err
			}
			if _, err := run("pr", "merge", ref.n(), "--repo", ref.Repo, "--squash", "--delete-branch", "--match-head-commit", sha); err != nil {
				return false, err
			}
			return true, nil
		case v.MergeStateStatus == "BEHIND":
			fmt.Fprintf(w, "%s: behind %s, updating\n", line, v.BaseRefName)
			if dryRun {
				return false, nil
			}
			if _, err := run("pr", "update-branch", ref.n(), "--repo", ref.Repo); err != nil {
				fmt.Fprintf(w, "update failed: %v\n", err)
			}
		default:
			fmt.Fprintf(w, "%s: approved, waiting for checks (%s)\n", line, v.MergeStateStatus)
		}
		if dryRun {
			return false, nil
		}
		if !time.Now().Before(deadline) {
			return false, errors.New("gave up without a merge")
		}
		time.Sleep(mergeEvery)
	}
}
