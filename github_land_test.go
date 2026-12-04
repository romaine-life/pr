package pr

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// githubPRAt stands up one GitHub PR for GitHubLand: the land read's own fields, and the
// whole read it makes of the checks.
func githubPRAt(t *testing.T, land map[string]any, checks []map[string]any) *[]string {
	t.Helper()
	base := map[string]any{
		"state": "OPEN", "url": "https://github.com/o/r/pull/5", "mergeable": "MERGEABLE",
		"mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED", "baseRefName": "main",
		"headRefOid": "65b038856d0dbb26ace7885ea664731efef6544e", "autoMergeRequest": nil, "reviews": []any{},
	}
	for k, v := range land {
		base[k] = v
	}
	whole := map[string]any{
		"title": "t", "state": base["state"], "url": base["url"], "reviewDecision": base["reviewDecision"],
		"headRefOid": base["headRefOid"], "headRefName": "b", "baseRefName": "main", "reviews": []any{}, "files": []any{},
	}
	return fakeGH(t, map[string]string{
		"mergeable,mergeStateStatus": js(base),
		"title,url,state,isDraft":    js(whole),
		"compare/":                   `{"behind_by":0}`,
		"check-runs":                 js(map[string]any{"check_runs": checks}),
		"/status":                    js(map[string]any{"statuses": []any{}}),
		"/comments":                  `[]`,
		"rules/branches":             `[]`,
		"pr update-branch":           "",
		"pr merge":                   "",
	})
}

var green = []map[string]any{{"id": 1, "name": "ci", "status": "completed", "conclusion": "success"}}

func wrote(calls *[]string, what string) bool {
	for _, c := range *calls {
		if strings.HasPrefix(c, what) {
			return true
		}
	}
	return false
}

func TestGitHubLandTellsTheSessionOnlyWhatIsItsToFix(t *testing.T) {
	ref := Ref{Repo: "o/r", Number: 5}
	for _, tc := range []struct {
		name    string
		land    map[string]any
		checks  []map[string]any
		front   bool
		problem string // "" is nothing to tell
		write   string // the write it makes, "" for none
	}{
		{"conflict", map[string]any{"mergeable": "CONFLICTING"}, green, true, "**Merge conflict**\n\n| | |\n|---|---|\n| PR | https://github.com/o/r/pull/5 |\n| base | main |\n| waiting for | a rebase onto main, then approval and green CI |\n\n<!-- for-claude -->\n\n| | |\n|---|---|\n| commit | 65b0388 |", ""},
		{"CI running", nil, []map[string]any{{"id": 1, "name": "ci", "status": "in_progress"}}, true, "", ""},
		{"failed", nil, []map[string]any{{"id": 1, "name": "go test", "status": "completed", "conclusion": "failure"}}, true, "**CI failed**\n\n| | |\n|---|---|\n| PR | https://github.com/o/r/pull/5 |\n| failed | go test |\n| waiting for | a newer push, approved and green |\n\n<!-- for-claude -->\n\n| | |\n|---|---|\n| commit | 65b0388 |", ""},
		{"changes requested", map[string]any{"reviewDecision": "CHANGES_REQUESTED", "reviews": []map[string]any{
			{"author": map[string]string{"login": "brenden"}, "state": "CHANGES_REQUESTED"}}}, green, true, "**Changes requested**\n\n| | |\n|---|---|\n| PR | https://github.com/o/r/pull/5 |\n| by | brenden |\n| waiting for | a newer push the reviewers approve |\n\n<!-- for-claude -->\n\n| | |\n|---|---|\n| commit | 65b0388 |", ""},
		{"waiting its turn", nil, green, false, "", ""},
		{"behind", map[string]any{"mergeStateStatus": "BEHIND"}, green, true, "", "pr update-branch 5 --repo o/r"},
		{"awaiting approval", map[string]any{"reviewDecision": "REVIEW_REQUIRED", "mergeStateStatus": "BLOCKED"}, green, true, "", ""},
		{"auto-merge armed", map[string]any{"autoMergeRequest": map[string]any{}}, green, true, "", ""},
		{"approved and green", nil, green, true, "", "pr merge 5 --repo o/r --squash --delete-branch --match-head-commit 65b038856d0dbb26ace7885ea664731efef6544e"},
		{"no review required", map[string]any{"reviewDecision": ""}, green, true, "", "pr merge 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			calls := githubPRAt(t, tc.land, tc.checks)
			problem, head, err := GitHubLand(ref, tc.front)
			if err != nil {
				t.Fatal(err)
			}
			noLeaks(t, problem)
			if tc.problem == "" && problem != "" || !strings.Contains(problem, tc.problem) {
				t.Errorf("problem %q, want %q", problem, tc.problem)
			}
			if problem != "" && head != "65b038856d0dbb26ace7885ea664731efef6544e" {
				t.Errorf("a problem found on head %q", head)
			}
			for _, w := range []string{"pr update-branch", "pr merge"} {
				if want := tc.write != "" && strings.HasPrefix(tc.write, w); wrote(calls, w) != want {
					t.Errorf("%s: wrote=%t, want %t: %q", w, !want, want, *calls)
				}
			}
			if tc.write != "" && !wrote(calls, tc.write) {
				t.Errorf("want %q in %q", tc.write, *calls)
			}
			if wrote(calls, "pr merge") && strings.Contains(strings.Join(*calls, "\n"), "--admin") {
				t.Error("merged with an admin override")
			}
		})
	}
}

func TestGitHubHandRefusesADraftAndAStackedPR(t *testing.T) {
	isolate(t)
	for body, want := range map[string]string{
		`{"state":"OPEN","isDraft":true,"baseRefName":"main"}`:  "a draft",
		`{"state":"OPEN","isDraft":false,"baseRefName":"feat"}`: "stacked on feat",
	} {
		fakeGH(t, map[string]string{"pr view": body, "api repos/o/r": `{"default_branch":"main"}`})
		if err := Hand(Ref{Repo: "o/r", Number: 5}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", body, err)
		}
	}
}

func TestAGitHubMergeIsDeliveredWhenItsApplyPasses(t *testing.T) {
	merged := Note{Repo: "o/r", Number: 5, URL: "https://github.com/o/r/pull/5", Merge: "aaaaaaaa11111111", Merged: 1}
	if d, problem := GitHubDelivery(Note{Repo: "o/r", Number: 5}); d.Done || problem != "" {
		t.Errorf("before the merge commit is read: %+v %q", d, problem)
	}
	flows := `{"workflows":[{"id":9,"name":"` + applyWorkflow + `","path":".github/workflows/terraform.yml","state":"active"}]}`
	terraform := "on:\n  push:\n    branches: [main]\njobs:\n  apply:\n    uses: o/t/.github/workflows/terraform-apply.yml@v1\n"
	for _, tc := range []struct {
		name, runs string
		done, ok   bool
		problem    string
	}{
		{"applying", `{"workflow_runs":[{"id":1,"workflow_id":9,"status":"in_progress","run_started_at":"2026-11-10T10:00:00Z"}]}`, false, false, ""},
		{"applied", `{"workflow_runs":[{"id":1,"workflow_id":9,"status":"completed","conclusion":"success","run_started_at":"2026-11-10T10:00:00Z","updated_at":"2026-11-10T10:05:00Z"}]}`, true, true, ""},
		{"failed", `{"workflow_runs":[{"id":1,"workflow_id":9,"status":"completed","conclusion":"failure","run_started_at":"2026-11-10T10:00:00Z","updated_at":"2026-11-10T10:05:00Z"}]}`, true, false, "**Apply failed**\n\n| | |\n|---|---|\n| PR | https://github.com/o/r/pull/5 |\n| state | merged, not applied |\n" +
			"| waiting for | the repo's next merge, which carries the change; a failed apply is never rerun |\n\n<!-- for-claude -->\n\n| | |\n|---|---|\n| commit | aaaaaaa |\n| log | `pull-request apply-watch https://github.com/o/r/pull/5` |"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeGH(t, map[string]string{
				"actions/workflows":  flows,
				"contents/":          base64.StdEncoding.EncodeToString([]byte(terraform)),
				"actions/runs?event": tc.runs,
				"/runs?per_page":     `{"workflow_runs":[]}`,
			})
			d, problem := GitHubDelivery(merged)
			noLeaks(t, problem)
			if d.Done != tc.done || d.Applied != tc.ok || !strings.Contains(problem, tc.problem) || tc.problem == "" && problem != "" {
				t.Errorf("got %+v %q", d, problem)
			}
		})
	}
	if msg := (records.Delivery{Done: true, Applied: true}).Post(merged, func(string, string) int64 { return 0 }, time.Now()); !strings.Contains(msg, "| apply | passed |") {
		t.Error(msg)
	}
}

// AHT-173: a repo whose base requires no review merges on green, and pull-request ready says so.
func TestMergesWhenSaysWhatLandGoesBy(t *testing.T) {
	for _, c := range []struct {
		decision string
		armed    bool
		want     string
	}{
		{"", false, "it merges once green; its base requires no approval, so none is waited for"},
		{"REVIEW_REQUIRED", false, "it merges once approved and green"},
		{"CHANGES_REQUESTED", true, "GitHub's auto-merge merges it once approved and green"},
		{"APPROVED", false, "it merges once green; it is approved"},
	} {
		if got := mergesWhen(c.decision, c.armed); got != c.want {
			t.Errorf("mergesWhen(%q, %v) = %q, want %q", c.decision, c.armed, got, c.want)
		}
	}
}
