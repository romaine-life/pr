package pr

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// After the merge: ApplyWatch follows a merged PR's Terraform run on main, and
// ApplyManual dispatches the gated manual plan-and-apply for the one case the merge
// apply can't cover. In a tofu repo the apply is what releases a merge, so the strip
// has it as the merged PR's release stage, as a home repo's release run is: running,
// passed or failed, with its times. A read of a merged PR finds the same stage
// (githubStages), so strip-owner follows the apply while it runs.

const (
	applyWorkflow  = "Terraform" // a prefix: "Terraform" (apps tiers), "Terraform Environments" (tf-shared-services)
	manualWorkflow = "terraform-manual.yaml"
)

// applyEvery is the wait between polls; a variable so tests needn't wait.
var applyEvery = 30 * time.Second

// The watchers' errors, which the commands turn into exit codes.
var (
	ErrApplyFailed = errors.New("apply failed")
	ErrTimedOut    = errors.New("timed out")
	ErrClosed      = errors.New("closed without merge")
)

var (
	applyErrRE     = regexp.MustCompile(`(Error: |AuthorizationFailed|Saved plan is stale|##\[error\])`)
	applyNoiseRE   = regexp.MustCompile(`(echo "::error|\{ echo|awk )`)
	applyLineRE    = regexp.MustCompile(`^(Plan: .*|Apply complete!.*|No changes\..*)$`)
	logStampRE     = regexp.MustCompile(`^.*?\d{4}-\d\d-\d\dT[\d:.]+Z `)
	onPushInlineRE = regexp.MustCompile(`^on:\s*(push\s*$|\[[^\]]*\bpush\b)`)
)

func stamp() string { return time.Now().Format("15:04:05") }

type workflowRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	WorkflowID int64  `json:"workflow_id"`
	CreatedAt  string `json:"created_at"`
	RunStarted string `json:"run_started_at"`
	Updated    string `json:"updated_at"`
}

// stageOf is a run as the release stage it is.
func stageOf(sha string, r *workflowRun) stages {
	st := stages{merge: sha, release: records.CheckWaiting}
	if r == nil {
		return st
	}
	st.releaseStarted, st.releaseRun = unix(r.RunStarted), r.HTMLURL
	switch {
	case r.Status != "completed" && st.releaseStarted > 0:
		st.release = records.CheckRunning
	case r.Status != "completed":
	case r.Conclusion == "success":
		st.release, st.released = records.CheckPassed, unix(r.Updated)
	default:
		st.release, st.released = records.CheckFailed, unix(r.Updated)
	}
	return st
}

// applyRun is the newest run on sha of one of flows.
func applyRun(runs []workflowRun, flows map[int64]bool) *workflowRun {
	var run *workflowRun
	for i := range runs {
		if flows[runs[i].WorkflowID] && (run == nil || runs[i].ID > run.ID) {
			run = &runs[i]
		}
	}
	return run
}

// githubStages reads a merged GitHub PR's release stage: the Terraform apply its merge
// commit's push starts, or where that failed or never ran, the newest manual apply
// started since the merge, which applies main and so the merge with it. A repo with no
// such workflow has none, and neither has a merge whose apply never started within
// releaseWait. A failed read leaves it waiting.
func githubStages(repo, sha string, merged int64) stages {
	if !shaRE.MatchString(sha) {
		return stages{}
	}
	flows, err := applyWorkflows(repo, sha)
	if err != nil {
		return stages{merge: sha, release: records.CheckWaiting}
	}
	st := stages{merge: sha}
	if len(flows) == 0 {
		return st
	}
	runs, err := pushRuns(repo, sha)
	if err != nil {
		return stages{merge: sha, release: records.CheckWaiting}
	}
	run := applyRun(runs, flows)
	if run == nil || run.Status == "completed" && run.Conclusion != "success" {
		if manual, err := manualRuns(repo); err == nil {
			for i := range manual {
				if m := &manual[i]; unix(m.CreatedAt) >= merged && (run == nil || m.ID > run.ID) {
					run = m
					break
				}
			}
		}
	}
	if run == nil && time.Since(time.Unix(merged, 0)) >= releaseWait {
		return st
	}
	return stageOf(sha, run)
}

// noteStage records where a merged PR's apply stands: a read of the whole PR, which
// finds its release stage as strip-owner's own reads do.
func noteStage(ref Ref) {
	if _, err := read(ref, "", false, io.Discard); err != nil {
		fmt.Fprintf(os.Stderr, "the strip didn't get %s: %v\n", ref, err)
	}
}

// ApplyWatch waits for the PR to merge, then for the push-triggered Terraform run on
// the merge commit to complete, and prints how it ended; on failure, the error lines
// from the failed job, so the cause is in the transcript. A repo with no Terraform
// workflow that runs on push (a repo of workflow_call templates, say) has nothing to
// apply: the merge is printed with the repo's own push runs on the merge commit, and
// that is the end. A failed main apply is never rerun or dispatched: the change is
// merged and unapplied, and the next merge to the repo carries it.
func ApplyWatch(ref Ref, timeout time.Duration, w io.Writer) error {
	deadline := time.Now().Add(timeout)
	var sha string
	var flows map[int64]bool
	for sha == "" {
		var v struct {
			State       string `json:"state"`
			MergedAt    string `json:"mergedAt"`
			MergeCommit *struct {
				OID string `json:"oid"`
			} `json:"mergeCommit"`
		}
		if err := ghJSON(&v, "pr", "view", ref.n(), "--repo", ref.Repo, "--json", "state,mergedAt,mergeCommit"); err != nil {
			return err
		}
		switch v.State {
		case "MERGED":
			if v.MergeCommit == nil {
				return errors.New("merged, but GitHub names no merge commit")
			}
			var err error
			if sha, err = checkSHA(v.MergeCommit.OID); err != nil {
				return err
			}
			fmt.Fprintf(w, "%s %s merged %s as %s\n", stamp(), ref, clock(v.MergedAt), short(sha))
			if flows, err = applyWorkflows(ref.Repo, sha); err != nil {
				return err
			}
			if len(flows) == 0 {
				fmt.Fprintf(w, "%s no %s workflow runs on push in %s: nothing to apply\n", stamp(), applyWorkflow, ref.Repo)
				runs, err := pushRuns(ref.Repo, sha)
				if err != nil {
					return err
				}
				for _, r := range runs {
					fmt.Fprintf(w, "  push run: %s %s %s %s\n", r.Name, r.Status, r.Conclusion, r.HTMLURL)
				}
				noteStage(ref)
				return nil
			}
			noteStage(ref)
		case "CLOSED":
			fmt.Fprintf(w, "%s %s closed without merge\n", stamp(), ref)
			note(ref, "closed", "closed without merge", "", "")
			return ErrClosed
		default:
			fmt.Fprintf(w, "%s %s %s, waiting for merge\n", stamp(), ref, v.State)
			if !time.Now().Before(deadline) {
				return fmt.Errorf("%w waiting for the merge", ErrTimedOut)
			}
			time.Sleep(applyEvery)
		}
	}

	var run *workflowRun
	seen := false
	for {
		runs, err := pushRuns(ref.Repo, sha)
		if err != nil {
			return err
		}
		run = applyRun(runs, flows)
		if run == nil {
			fmt.Fprintf(w, "%s no %s run on %s yet\n", stamp(), applyWorkflow, short(sha))
		} else {
			fmt.Fprintf(w, "%s %s run %d %s %s\n", stamp(), applyWorkflow, run.ID, run.Status, run.Conclusion)
			if run.Status == "completed" {
				break
			}
			if !seen {
				seen = true
				noteStage(ref)
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w waiting for the apply", ErrTimedOut)
		}
		time.Sleep(applyEvery)
	}
	fmt.Fprintf(w, "APPLY %s %s\n", run.Conclusion, run.HTMLURL)
	noteStage(ref)
	if run.Conclusion == "success" {
		return nil
	}
	if err := printFailedJobs(ref.Repo, run.ID, w, nil); err != nil {
		return err
	}
	fmt.Fprintln(w, "  Not rerun: the change is merged and unapplied; the next merge to this repo carries it.")
	return ErrApplyFailed
}

func pushRuns(repo, sha string) ([]workflowRun, error) {
	var out struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	if err := ghJSON(&out, "api", "repos/"+repo+"/actions/runs?event=push&head_sha="+sha+"&per_page=20"); err != nil {
		return nil, err
	}
	return out.Runs, nil
}

// applyWorkflows is the repo's active workflows named after applyWorkflow that run on
// push, as of the merge commit. A workflow GitHub still lists can be gone from the tree;
// a file that isn't there runs on nothing.
func applyWorkflows(repo, sha string) (map[int64]bool, error) {
	var out struct {
		Workflows []struct {
			ID    int64  `json:"id"`
			Name  string `json:"name"`
			Path  string `json:"path"`
			State string `json:"state"`
		} `json:"workflows"`
	}
	if err := ghJSON(&out, "api", "repos/"+repo+"/actions/workflows?per_page=100"); err != nil {
		return nil, err
	}
	flows := map[int64]bool{}
	for _, f := range out.Workflows {
		if !strings.HasPrefix(f.Name, applyWorkflow) || f.State != "active" || !strings.HasPrefix(f.Path, ".github/workflows/") || strings.Contains(f.Path, "..") {
			continue
		}
		raw, ok := ghOptional("api", "repos/"+repo+"/contents/"+f.Path+"?ref="+sha, "--jq", ".content")
		if !ok {
			continue
		}
		text, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
		if err != nil {
			continue
		}
		if runsOnPush(string(text)) {
			flows[f.ID] = true
		}
	}
	return flows, nil
}

// runsOnPush reads a workflow file's trigger: `on: push`, `on: [push, …]`, or a `push:`
// key that is a direct child of the `on:` block (at the block's own child indent, before
// the next top-level key), so an input named push under workflow_call doesn't count.
func runsOnPush(workflow string) bool {
	lines := strings.Split(workflow, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "on:") && onPushInlineRE.MatchString(line) {
			return true
		}
		if strings.TrimSpace(line) != "on:" || strings.HasPrefix(line, " ") {
			continue
		}
		childIndent := -1
		for _, l := range lines[i+1:] {
			if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
				continue
			}
			indent := len(l) - len(strings.TrimLeft(l, " \t"))
			if childIndent < 0 {
				if indent == 0 {
					break
				}
				childIndent = indent
			}
			if indent < childIndent {
				break
			}
			if indent == childIndent && strings.HasPrefix(strings.TrimSpace(l), "push:") {
				return true
			}
		}
	}
	return false
}

// printFailedJobs prints each failed job of a run with the error lines from its log;
// with lines set, every job is also scanned for the lines it matches (plan and apply
// summaries).
func printFailedJobs(repo string, runID int64, w io.Writer, lines *regexp.Regexp) error {
	var out struct {
		Jobs []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if err := ghJSON(&out, "api", fmt.Sprintf("repos/%s/actions/runs/%d/jobs?per_page=50", repo, runID)); err != nil {
		return err
	}
	for _, job := range out.Jobs {
		if job.Conclusion == "" || job.Conclusion == "skipped" {
			continue // a job that never ran has no log
		}
		if lines == nil && job.Conclusion != "failure" {
			continue
		}
		log, err := run("api", fmt.Sprintf("repos/%s/actions/jobs/%d/logs", repo, job.ID))
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		if lines != nil {
			for _, line := range strings.Split(string(log), "\n") {
				text := strings.TrimSpace(logStampRE.ReplaceAllString(line, ""))
				if lines.MatchString(text) && !seen[text] {
					seen[text] = true
					fmt.Fprintf(w, "  %s: %s\n", job.Name, text)
				}
			}
		}
		if job.Conclusion != "failure" {
			continue
		}
		fmt.Fprintf(w, "  failed job: %s\n", job.Name)
		for _, line := range strings.Split(string(log), "\n") {
			if !applyErrRE.MatchString(line) || applyNoiseRE.MatchString(line) {
				continue
			}
			if text := strings.TrimSpace(logStampRE.ReplaceAllString(line, "")); text != "" && !seen[text] {
				seen[text] = true
				fmt.Fprintf(w, "    %s\n", text)
			}
		}
	}
	return nil
}

// ApplyManual dispatches a tofu repo's manual plan-and-apply on main and follows it to
// its end, for the one case the merge apply can't cover: a merged change whose PR plan
// couldn't run for the plan identity, so no plan artifact exists and the no-op PR route
// dead-ends the same way. The workflow plans fresh and applies under the apply identity,
// behind an environment gate that a lead other than the dispatcher approves; the gate and
// who can approve it are printed while it waits. runID attaches to a run already
// dispatched; mode is plan or apply.
func ApplyManual(ref Ref, runID, mode string, timeout time.Duration, w io.Writer) error {
	if mode != "plan" && mode != "apply" {
		return fmt.Errorf("--mode must be plan or apply, not %q", mode)
	}
	if runID != "" && !digits.MatchString(runID) {
		return fmt.Errorf("--run must be a run id, not %q", runID)
	}
	deadline := time.Now().Add(timeout)
	base := "repos/" + ref.Repo + "/actions/"
	if runID == "" {
		before := map[int64]bool{}
		runs, err := manualRuns(ref.Repo)
		if err != nil {
			return err
		}
		for _, r := range runs {
			before[r.ID] = true
		}
		if _, err := run("workflow", "run", manualWorkflow, "--repo", ref.Repo, "--ref", "main", "-f", "mode="+mode); err != nil {
			return err
		}
		for runID == "" {
			if !time.Now().Before(deadline) {
				return errors.New("the dispatched run never appeared")
			}
			time.Sleep(manualAppears)
			runs, err := manualRuns(ref.Repo)
			if err != nil {
				return err
			}
			for _, r := range runs {
				if !before[r.ID] {
					runID = strconv.FormatInt(r.ID, 10)
					break
				}
			}
		}
	}
	var wr workflowRun
	if err := ghJSON(&wr, "api", base+"runs/"+runID); err != nil {
		return err
	}
	fmt.Fprintf(w, "%s %s manual %s run %s %s\n", stamp(), ref.Repo, mode, runID, wr.HTMLURL)
	noteStage(ref)

	gateSaid := false
	for {
		if err := ghJSON(&wr, "api", base+"runs/"+runID); err != nil {
			return err
		}
		var pending []struct {
			Environment struct {
				Name string `json:"name"`
			} `json:"environment"`
			Reviewers []struct {
				Reviewer struct {
					Login string `json:"login"`
					Slug  string `json:"slug"`
				} `json:"reviewer"`
			} `json:"reviewers"`
		}
		if err := ghJSON(&pending, "api", base+"runs/"+runID+"/pending_deployments"); err != nil {
			return err
		}
		switch {
		case len(pending) > 0 && !gateSaid:
			for _, p := range pending {
				var who []string
				for _, r := range p.Reviewers {
					who = append(who, firstOf(r.Reviewer.Login, r.Reviewer.Slug))
				}
				fmt.Fprintf(w, "%s GATE %s: waiting for approval from %s (not the dispatcher)\n", stamp(), p.Environment.Name, strings.Join(who, ", "))
				fmt.Fprintf(w, "  %s\n", wr.HTMLURL)
			}
			gateSaid = true
		case len(pending) == 0 && gateSaid:
			fmt.Fprintf(w, "%s gate approved\n", stamp())
			noteStage(ref)
			gateSaid = false
		}
		fmt.Fprintf(w, "%s run %s %s %s\n", stamp(), runID, wr.Status, wr.Conclusion)
		if wr.Status == "completed" {
			break
		}
		if !time.Now().Before(deadline) {
			return ErrTimedOut
		}
		time.Sleep(applyEvery)
	}
	if err := printFailedJobs(ref.Repo, wr.ID, w, applyLineRE); err != nil {
		return err
	}
	fmt.Fprintf(w, "MANUAL %s %s %s\n", strings.ToUpper(mode), wr.Conclusion, wr.HTMLURL)
	noteStage(ref)
	if wr.Conclusion == "success" {
		return nil
	}
	return ErrApplyFailed
}

// manualAppears is the wait between looks for a run just dispatched.
var manualAppears = 5 * time.Second

func manualRuns(repo string) ([]workflowRun, error) {
	var out struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	if err := ghJSON(&out, "api", "repos/"+repo+"/actions/workflows/"+manualWorkflow+"/runs?per_page=10"); err != nil {
		return nil, err
	}
	return out.Runs, nil
}
