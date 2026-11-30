package pr

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/strip-protocol"
)

func TestRunsOnPushReadsTheTrigger(t *testing.T) {
	for _, yes := range []string{
		"name: Terraform\non: push\n",
		"name: x\non: [pull_request, push]\n",
		"name: x\non:\n  pull_request:\n  push:\n    branches: [main]\njobs:\n",
		"on:\n  push:\n",
	} {
		if !runsOnPush(yes) {
			t.Errorf("runsOnPush = false for:\n%s", yes)
		}
	}
	for _, no := range []string{
		"name: x\non: workflow_call\n",
		"name: x\non:\n  workflow_call:\n    inputs:\n      push: false\njobs:\n  a:\n    steps: []\n",
		"name: x\non:\n  pull_request:\njobs:\n  push:\n    runs-on: x\n",
	} {
		if runsOnPush(no) {
			t.Errorf("runsOnPush = true for:\n%s", no)
		}
	}
}

// content is a file as `gh api --jq .content` prints it.
func content(y string) string { return base64.StdEncoding.EncodeToString([]byte(y)) + "\n" }

func TestApplyWatchFollowsTheMergeCommitsRun(t *testing.T) {
	server := isolate(t)
	const sha = "7d2a233aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ref := Ref{Repo: "o/r", Number: 5}
	record(ref, "APPROVED", "auto-merge armed", "t", "https://github.com/o/r/pull/5", fullRead{})
	merged := map[string]any{"state": "MERGED", "mergedAt": "2026-10-31T04:26:04Z", "mergeCommit": map[string]string{"oid": sha},
		"title": "t", "url": "https://github.com/o/r/pull/5", "headRefOid": "65b038856d0dbb26ace7885ea664731efef6544e", "headRefName": "b", "baseRefName": "main"}
	// What a read of the whole merged PR asks besides.
	whole := map[string]string{"compare/": `{"behind_by":0}`, "check-runs": `{"check_runs":[]}`, "/status": `{"statuses":[]}`, "/comments": `[]`, "rules/branches": `[]`}
	flows := map[string]any{"workflows": []map[string]any{
		{"id": 11, "name": "Terraform", "path": ".github/workflows/terraform.yaml", "state": "active"},
		{"id": 12, "name": "Terraform (reusable)", "path": ".github/workflows/lz-terraform.yaml", "state": "active"},
	}}
	runs := map[string]any{"workflow_runs": []map[string]any{
		{"id": 500, "name": "ci", "status": "completed", "conclusion": "success", "html_url": "u/500", "workflow_id": 99},
		{"id": 501, "name": "Terraform", "status": "completed", "conclusion": "failure", "html_url": "u/501", "workflow_id": 11},
	}}
	jobs := map[string]any{"jobs": []map[string]any{
		{"id": 9001, "name": "apply", "conclusion": "failure"},
		{"id": 9002, "name": "plan", "conclusion": "success"},
	}}
	log := "2026-10-31T04:30:00.000Z ##[group]apply\n2026-10-31T04:30:01.000Z Error: AuthorizationFailed: no\n2026-10-31T04:30:01.100Z Error: AuthorizationFailed: no\n2026-10-31T04:30:02.000Z   echo \"::error title=x\"\n"
	fakeGH(t, map[string]string{
		"pr view":            js(merged),
		"actions/workflows?": js(flows),
		"contents/.github/workflows/terraform.yaml":    content("on:\n  push:\n    branches: [main]\n"),
		"contents/.github/workflows/lz-terraform.yaml": content("on:\n  workflow_call:\n"),
		"actions/runs?event=push":                      js(runs),
		"runs/501/jobs":                                js(jobs),
		"jobs/9001/logs":                               log,
		"workflows/terraform-manual.yaml/runs":         `{"workflow_runs":[]}`,
	}, whole)
	var b bytes.Buffer
	if err := ApplyWatch(ref, time.Minute, &b); !errors.Is(err, ErrApplyFailed) {
		t.Fatalf("err = %v\n%s", err, b.String())
	}
	out := b.String()
	for _, want := range []string{
		"as 7d2a233",
		"Terraform run 501 completed failure",
		"APPLY failure u/501",
		"failed job: apply",
		"    Error: AuthorizationFailed: no",
		"Not rerun: the change is merged and unapplied",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "AuthorizationFailed") != 1 || strings.Contains(out, "::error") {
		t.Errorf("error lines not deduplicated or noise kept:\n%s", out)
	}
	if n := held(t, server, "o/r", 5); n.State != "merged" || n.Release != records.CheckFailed || n.Merge != sha {
		t.Errorf("strip = %s / %s, release %q on %q", n.State, n.Detail, n.Release, n.Merge)
	}

	// A repo whose Terraform workflow is a workflow_call template has nothing to apply.
	fakeGH(t, map[string]string{
		"pr view":                 js(merged),
		"actions/workflows?":      js(map[string]any{"workflows": []map[string]any{{"id": 12, "name": "Terraform", "path": ".github/workflows/lz-terraform.yaml", "state": "active"}}}),
		"contents/":               content("on:\n  workflow_call:\n"),
		"actions/runs?event=push": js(map[string]any{"workflow_runs": []map[string]any{{"id": 500, "name": "release", "status": "completed", "conclusion": "success", "html_url": "u/500", "workflow_id": 7}}}),
	}, whole)
	other := Ref{Repo: "o/r", Number: 6}
	b.Reset()
	if err := ApplyWatch(other, time.Minute, &b); err != nil {
		t.Fatalf("nothing to apply: %v\n%s", err, b.String())
	}
	if !strings.Contains(b.String(), "nothing to apply") || !strings.Contains(b.String(), "push run: release completed success u/500") {
		t.Errorf("output:\n%s", b.String())
	}
}

func TestApplyManualPrintsTheGateThenTheLines(t *testing.T) {
	server := isolate(t)
	ref := Ref{Repo: "o/r", Number: 40}
	record(ref, "merged", "merged 04:00", "t", "https://github.com/o/r/pull/40", fullRead{})
	wr := map[string]any{"id": 777, "status": "completed", "conclusion": "success", "html_url": "u/777"}
	jobs := map[string]any{"jobs": []map[string]any{{"id": 1, "name": "plan", "conclusion": "success"}, {"id": 2, "name": "apply", "conclusion": "success"}, {"id": 3, "name": "never", "conclusion": nil}}}
	wr["created_at"], wr["run_started_at"], wr["updated_at"] = "2026-10-31T05:00:00Z", "2026-10-31T05:00:05Z", "2026-10-31T05:09:00Z"
	fakeGH(t, map[string]string{
		"pr view": js(map[string]any{"title": "t", "url": "https://github.com/o/r/pull/40", "state": "MERGED", "mergedAt": "2026-10-31T04:26:04Z",
			"mergeCommit": map[string]string{"oid": "7d2a233aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			"headRefOid":  "65b038856d0dbb26ace7885ea664731efef6544e", "headRefName": "b", "baseRefName": "main"}),
		// The push apply failed; the manual apply since the merge is what applied it.
		"actions/workflows?":                   js(map[string]any{"workflows": []map[string]any{{"id": 11, "name": "Terraform", "path": ".github/workflows/terraform.yaml", "state": "active"}}}),
		"contents/.github/workflows/":          content("on:\n  push:\n"),
		"actions/runs?event=push":              js(map[string]any{"workflow_runs": []map[string]any{{"id": 501, "status": "completed", "conclusion": "failure", "workflow_id": 11}}}),
		"workflows/terraform-manual.yaml/runs": js(map[string]any{"workflow_runs": []any{wr}}),
		"runs/777/pending_deployments":         js([]map[string]any{{"environment": map[string]string{"name": "tofu-apply"}, "reviewers": []map[string]any{{"reviewer": map[string]string{"slug": "platform-leads"}}}}}),
		"=api repos/o/r/actions/runs/777":      js(wr),
		"runs/777/jobs":                        js(jobs),
		"jobs/1/logs":                          "2026-10-31T04:30:00.000Z Plan: 3 to add, 0 to change, 0 to destroy.\n",
		"jobs/2/logs":                          "2026-10-31T04:31:00.000Z Apply complete! Resources: 3 added, 0 changed, 0 destroyed.\n",
	}, map[string]string{"compare/": `{"behind_by":0}`, "check-runs": `{"check_runs":[]}`, "/status": `{"statuses":[]}`, "/comments": `[]`, "rules/branches": `[]`})
	var b bytes.Buffer
	if err := ApplyManual(ref, "777", "apply", time.Minute, &b); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	out := b.String()
	for _, want := range []string{
		"o/r manual apply run 777 u/777",
		"GATE tofu-apply: waiting for approval from platform-leads (not the dispatcher)",
		"  plan: Plan: 3 to add, 0 to change, 0 to destroy.",
		"  apply: Apply complete! Resources: 3 added, 0 changed, 0 destroyed.",
		"MANUAL APPLY success u/777",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "never:") {
		t.Errorf("a job that never ran was read:\n%s", out)
	}
	if n := held(t, server, ref.Repo, ref.Number); n.State != "merged" || n.Release != records.CheckPassed || n.Released == 0 {
		t.Errorf("strip = %s / %s, release %q", n.State, n.Detail, n.Release)
	}
	if err := ApplyManual(ref, "1; rm", "apply", time.Minute, &b); err == nil {
		t.Error("a run id that isn't one was taken")
	}
	if err := ApplyManual(ref, "", "destroy", time.Minute, &b); err == nil {
		t.Error("a mode that isn't plan or apply was taken")
	}
}

func TestMergeWatchMergesOnApprovalWhereNothingElseWill(t *testing.T) {
	isolate(t)
	old := mergeEvery
	mergeEvery = 0
	t.Cleanup(func() { mergeEvery = old })
	ref := Ref{Repo: "o/r", Number: 2}
	open := map[string]any{"state": "OPEN", "reviewDecision": "APPROVED", "mergeStateStatus": "CLEAN", "headRefOid": "abc1234", "baseRefName": "main"}
	with := func(changes map[string]any) map[string]any {
		v := map[string]any{}
		for k, x := range open {
			v[k] = x
		}
		for k, x := range changes {
			v[k] = x
		}
		return v
	}
	// polls answers each `pr view` with the next view, and every write with nothing.
	polls := func(views ...map[string]any) *[]string {
		var calls []string
		i := 0
		oldRun := run
		run = func(args ...string) ([]byte, error) {
			line := strings.Join(args, " ")
			calls = append(calls, line)
			if strings.HasPrefix(line, "pr view") {
				v := views[min(i, len(views)-1)]
				i++
				return []byte(js(v)), nil
			}
			return nil, nil
		}
		t.Cleanup(func() { run = oldRun })
		return &calls
	}
	count := func(calls []string, prefix string) int {
		n := 0
		for _, c := range calls {
			if strings.HasPrefix(c, prefix) {
				n++
			}
		}
		return n
	}

	// No auto-merge: approved and CLEAN merges at once, on the head it read.
	calls := polls(open)
	var b bytes.Buffer
	if ok, err := MergeWatch(ref, time.Hour, false, &b); !ok || err != nil || count(*calls, "pr merge 2 --repo o/r --squash --delete-branch --match-head-commit abc1234") != 1 {
		t.Fatalf("plain merge: %v %v %q\n%s", ok, err, *calls, b.String())
	}

	// Not approved yet, then behind (updated), then merged by GitHub itself.
	b.Reset()
	calls = polls(with(map[string]any{"reviewDecision": "REVIEW_REQUIRED"}), with(map[string]any{"mergeStateStatus": "BEHIND"}), with(map[string]any{"state": "MERGED"}))
	if ok, err := MergeWatch(ref, time.Hour, false, &b); !ok || err != nil || count(*calls, "pr update-branch") != 1 || count(*calls, "pr merge") != 0 {
		t.Fatalf("wait, update, merged: %v %v %q\n%s", ok, err, *calls, b.String())
	}
	for _, want := range []string{"waiting for approval", "behind main, updating", ": merged"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}

	// Armed: GitHub's job, until three polls say approved and CLEAN and still unmerged.
	b.Reset()
	armed := with(map[string]any{"autoMergeRequest": map[string]any{"enabledAt": "x"}})
	calls = polls(armed, armed, armed, armed)
	if ok, err := MergeWatch(ref, time.Hour, false, &b); !ok || err != nil || count(*calls, "pr merge") != 1 || count(*calls, "pr view") != 4 {
		t.Fatalf("armed: %v %v %q\n%s", ok, err, *calls, b.String())
	}

	// Closed unmerged is ErrClosed; a dry run of a draft reads once and writes nothing.
	polls(with(map[string]any{"state": "CLOSED"}))
	if _, err := MergeWatch(ref, time.Hour, false, &b); !errors.Is(err, ErrClosed) {
		t.Errorf("closed: %v", err)
	}
	calls = polls(with(map[string]any{"isDraft": true}))
	if ok, err := MergeWatch(ref, time.Hour, true, &b); ok || err != nil || len(*calls) != 1 {
		t.Errorf("draft, dry: %v %v %q", ok, err, *calls)
	}
}

func TestReadyRefusesAndAcceptsInOrder(t *testing.T) {
	isolate(t)
	linearBase = "http://127.0.0.1:1"
	t.Cleanup(func() { linearBase = "https://mcp.linear.app" })
	t.Setenv("PATH", t.TempDir()) // no nudge to queue in
	const rule = "WS-I011-GO-00026"
	pr := map[string]any{
		"title": "feat: x", "state": "OPEN", "isDraft": true, "reviewDecision": "",
		"headRefOid": "65b038856d0dbb26ace7885ea664731efef6544e", "headRefName": "feat/x", "baseRefName": "main",
		"url": "https://github.com/o/r/pull/3", "reviews": []any{}, "files": []any{},
	}
	threads := js(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": false},
		"nodes":    []map[string]any{{"isResolved": false, "isOutdated": false, "comments": map[string]any{"nodes": []map[string]any{{"databaseId": 700}}}}},
	}}}}})
	fixtures := map[string]string{
		"pr view":           js(pr),
		"compare/":          `{"behind_by":0}`,
		"check-runs":        js(map[string]any{"check_runs": []map[string]any{{"id": 1, "name": "Wiz SAST Scanner", "status": "completed", "conclusion": "neutral"}}}),
		"/status":           js(map[string]any{"statuses": []any{}}),
		"pulls/3/comments?": js([]map[string]any{wizComment(700, "a.go", 1, rule)}),
		"issues/3/comments": js([]map[string]any{{"user": map[string]string{"login": "c[bot]", "type": "Bot"}, "body": "<!-- claude-code-security-review-summary -->\n**Gate:** PASS"}}),
		"graphql":           threads,
		"rules/branches":    `[]`,
		"api user":          "nelson\n",
		"=api repos/o/r":    js(map[string]any{"allow_auto_merge": true}),
	}
	calls := fakeGH(t, fixtures)
	ref := Ref{Repo: "o/r", Number: 3}
	wrote := func() bool {
		for _, c := range *calls {
			if strings.HasPrefix(c, "pr ready") || strings.Contains(c, "--auto") || strings.Contains(c, "in_reply_to") {
				return true
			}
		}
		return false
	}

	// An open finding with no reason refuses before any write.
	var b bytes.Buffer
	err := Ready(ref, ReadyOptions{AutoMerge: true, DryRun: true}, &b)
	if err == nil || !strings.Contains(err.Error(), "1 Wiz finding(s) have no disposition") || wrote() {
		t.Fatalf("refusal: %v %q", err, *calls)
	}

	// With a reason, the dry run prints the writes in order: the reply, pr ready, the arm.
	b.Reset()
	if err := Ready(ref, ReadyOptions{AutoMerge: true, DryRun: true, AcceptFindings: "argv to a fixed program"}, &b); err != nil {
		t.Fatalf("accept, dry: %v\n%s", err, b.String())
	}
	out := b.String()
	reply := strings.Index(out, "would run: gh api -X POST repos/o/r/pulls/3/comments -f body=Accepted without a disposition (nelson): argv to a fixed program -F in_reply_to=700")
	ready := strings.Index(out, "would run: gh pr ready 3 --repo o/r")
	arm := strings.Index(out, "would run: gh pr merge 3 --repo o/r --auto --squash --delete-branch")
	if reply < 0 || ready < 0 || arm < 0 || reply >= ready || ready >= arm || wrote() {
		t.Fatalf("dry-run order:\n%s", out)
	}

	// A closed PR is refused outright.
	pr["state"] = "MERGED"
	fixtures["pr view"] = js(pr)
	if err := Ready(ref, ReadyOptions{DryRun: true}, &b); err == nil || !strings.Contains(err.Error(), "is MERGED") {
		t.Errorf("merged PR: %v", err)
	}
}
