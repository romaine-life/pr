package pr

import (
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// githubHand is Hand on GitHub. A head is read on strip-owner's timer, since GitHub can't
// reach the machine, so no event listener is needed. Landing is merging once the PR is
// approved, as its base requires, and green; delivered is the merge's apply passing.
func githubHand(ref Ref) error {
	var p struct {
		State       string `json:"state"`
		Title       string `json:"title"`
		URL         string `json:"url"`
		IsDraft     bool   `json:"isDraft"`
		BaseRefName string `json:"baseRefName"`
	}
	if err := ghJSON(&p, "pr", "view", ref.n(), "--repo", ref.Repo, "--json", "state,title,url,isDraft,baseRefName"); err != nil {
		return err
	}
	if p.IsDraft {
		return errors.New("a draft isn't landed")
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := ghJSON(&repo, "api", "repos/"+ref.Repo); err != nil {
		return err
	}
	if p.BaseRefName != repo.DefaultBranch {
		return fmt.Errorf("stacked on %s, so it isn't landed", p.BaseRefName)
	}
	merged := p.State == "MERGED"
	if merged {
		if err := Refresh(ref, false); err != nil {
			return err
		}
	} else if err := record(ref, "CI running", "handed over", p.Title, p.URL, fullRead{}); err != nil {
		return err
	}
	if err := records.Call("land", Note{Repo: ref.Repo, Number: ref.Number, Session: CurrentSession()}, nil); err != nil {
		return err
	}
	doing := "landing"
	if merged {
		doing = "delivering"
	}
	showHold(fmt.Sprintf("%s %s #%d", doing, path.Base(ref.Repo), ref.Number))
	return nil
}

// GitHubLand is one look at a GitHub PR handed over; strip-owner lands these itself, as
// merge-queue does Forgejo's. A conflict, a failed check, a Wiz finding with no
// disposition or requested changes is the session's to fix, found on the head returned.
// Waiting for CI or an approval is nobody's problem. The front PR is brought up to date
// with its base, and merged once green and approved, unless GitHub's auto-merge is armed
// to do it. Never with an admin override.
func GitHubLand(ref Ref, front bool) (problem, head string, err error) {
	var p struct {
		State            string    `json:"state"`
		Title            string    `json:"title"`
		URL              string    `json:"url"`
		Mergeable        string    `json:"mergeable"`
		MergeStateStatus string    `json:"mergeStateStatus"`
		ReviewDecision   string    `json:"reviewDecision"`
		HeadRefOid       string    `json:"headRefOid"`
		BaseRefName      string    `json:"baseRefName"`
		AutoMergeRequest *struct{} `json:"autoMergeRequest"`
		Reviews          []struct {
			Author struct{ Login string } `json:"author"`
			State  string                 `json:"state"`
		} `json:"reviews"`
	}
	if err := ghJSON(&p, "pr", "view", ref.n(), "--repo", ref.Repo, "--json",
		"state,title,url,mergeable,mergeStateStatus,reviewDecision,headRefOid,baseRefName,autoMergeRequest,reviews"); err != nil {
		return "", "", err
	}
	if p.State != "OPEN" {
		return "", "", Refresh(ref, false)
	}
	if head, err = checkSHA(p.HeadRefOid); err != nil {
		return "", "", err
	}
	ci, err := read(ref, "", false, io.Discard)
	if err != nil {
		return "", "", err
	}
	notice := func(what string) *records.Notice {
		return records.NewNotice(what, p.Title, p.URL).Text("commit", short(head))
	}
	switch {
	case p.Mergeable == "CONFLICTING":
		return notice("Merge conflict").
			Text("base", p.BaseRefName).
			Row("waiting for", "a rebase onto "+records.Code(p.BaseRefName)+", then approval and green CI").
			String(), head, nil
	case ci.Pending > 0 || p.Mergeable == "UNKNOWN":
		return "", "", nil
	case ci.Failing > 0:
		return notice("CI failed").
			Text("failed", strings.Join(ci.Failed, ", ")).
			Row("waiting for", "a newer push, approved and green").
			String(), head, nil
	case len(ci.OpenFindings) > 0:
		return notice("Wiz findings open").
			Row("findings", fmt.Sprintf("%d with no disposition", len(ci.OpenFindings))).
			Row("waiting for", "a disposition on each").
			Claude("findings", records.Code("pull-request status")).
			String(), head, nil
	case p.ReviewDecision == "CHANGES_REQUESTED":
		latest := map[string]string{}
		for _, r := range p.Reviews {
			latest[r.Author.Login] = r.State
		}
		var who []string
		for login, state := range latest {
			if state == "CHANGES_REQUESTED" && validName.MatchString(login) {
				who = append(who, login)
			}
		}
		// Sorted, as a notice that changes is told again.
		slices.Sort(who)
		return notice("Changes requested").
			Text("by", orElse(strings.Join(who, ", "), "a reviewer")).
			Row("waiting for", "a newer push the reviewers approve").
			String(), head, nil
	case !front:
		return "", "", nil
	case p.MergeStateStatus == "BEHIND":
		_, err := run("pr", "update-branch", ref.n(), "--repo", ref.Repo)
		return "", "", err
	case p.ReviewDecision == "REVIEW_REQUIRED", p.AutoMergeRequest != nil:
		return "", "", nil
	case p.MergeStateStatus == "CLEAN", p.MergeStateStatus == "HAS_HOOKS":
		if _, err := run("pr", "merge", ref.n(), "--repo", ref.Repo, "--squash", "--delete-branch", "--match-head-commit", head); err != nil {
			return "", "", err
		}
		return "", "", Refresh(ref, false)
	}
	return "", "", nil
}

// GitHubRepos is Upstream on GitHub, through gh.
type GitHubRepos struct{}

// File is a file at ref, forgejo.ErrNotFound where the repo has none.
func (GitHubRepos) File(repo, ref, file string) ([]byte, error) {
	out, err := run("api", fmt.Sprintf("repos/%s/contents/%s?ref=%s", repo, file, ref), "-H", "Accept: application/vnd.github.raw")
	if err != nil && strings.Contains(err.Error(), "(HTTP 404)") {
		return nil, forgejo.ErrNotFound
	}
	return out, err
}

// Body is a PR's description.
func (GitHubRepos) Body(repo string, number int) (string, error) {
	out, err := run("api", fmt.Sprintf("repos/%s/pulls/%d", repo, number), "--jq", ".body")
	return strings.TrimSpace(string(out)), err
}

// Contains says whether ref's history holds sha.
func (GitHubRepos) Contains(repo, ref, sha string) (bool, error) {
	out, err := run("api", fmt.Sprintf("repos/%s/compare/%s...%s", repo, sha, ref), "--jq", ".status")
	if err != nil {
		return false, err
	}
	status := strings.TrimSpace(string(out))
	return status == "identical" || status == "ahead", nil
}

// GitHubDelivery is a look at a merged GitHub PR handed over: delivered once the merge's
// Terraform apply passes, or at once where the repo applies nothing on a push. A failed
// apply is told, and never rerun.
func GitHubDelivery(n Note) (records.Delivery, string) {
	if n.Merge == "" {
		return records.Delivery{}, ""
	}
	st := githubStages(n.Repo, n.Merge, n.Merged)
	switch st.release {
	case "":
		return records.Delivery{Done: true}, ""
	case records.CheckPassed:
		return records.Delivery{Done: true, Applied: true}, ""
	case records.CheckFailed:
		// A failed main apply is never rerun: the change stays merged and unapplied until
		// the repo's next merge carries it.
		return records.Delivery{Done: true}, records.NewNotice("Apply failed", n.Title, n.URL).
			Text("commit", short(n.Merge)).
			Row("state", "merged, not applied").
			Row("waiting for", "the repo's next merge, which carries the change; a failed apply is never rerun").
			Claude("log", records.Code("pull-request apply-watch "+n.URL)).
			String()
	}
	return records.Delivery{}, ""
}
