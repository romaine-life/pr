package pr

import (
	"fmt"
	"slices"
	"strings"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// What a run delivered (SO-4). A suite's job that does the work reports it in its job
// output `delivered` (pipeline-templates' suites/README.md): "applied" for a tofu apply
// that ran, "published <tag>" for a release, image or site it published, "drafted <tag>"
// for a release draft another run publishes, and "none" from the job that decided a push
// had nothing for it to deliver. Every push run of a suite that can deliver reports one of
// them; a run that reports nothing is a workflow that only checks. strip-owner reads these
// with the run's jobs, and never infers a delivery from what the cluster runs or from a
// skipped job: Argo CD running infra-bootstrap's merge commit stood in for run 485's failed
// apply, and a later run whose apply was skipped would have counted the same way (SO-4).

const deliveredOutput = "delivered"

// runFacts is a run with its jobs, as Forgejo's jobs list gives them.
type runFacts struct {
	repo string
	run  forgejo.Run
	jobs []forgejo.Job
}

// runFacts reads run's jobs.
func (l Look) runFacts(repo string, run forgejo.Run) (runFacts, error) {
	jobs, err := l.Forge.Jobs(repo, run.ID)
	return runFacts{repo: repo, run: run, jobs: jobs}, err
}

// over says the run and each of its jobs have finished.
func (r runFacts) over() bool {
	if !r.run.Over() {
		return false
	}
	for _, j := range r.jobs {
		if !jobOver(j.Status) {
			return false
		}
	}
	return true
}

func jobOver(status string) bool {
	switch status {
	case "success", "failure", "cancelled", "skipped":
		return true
	}
	return false
}

// broke says a job of the run failed or was cancelled, or the run itself did.
func (r runFacts) broke() bool {
	if r.run.Status == "failure" || r.run.Status == "cancelled" {
		return true
	}
	return len(r.unfinished()) > 0
}

// unfinished names the run's jobs that failed or were cancelled: the work a run standing
// in for it has to have done.
func (r runFacts) unfinished() []string {
	var names []string
	for _, j := range r.jobs {
		if j.Status == "failure" || j.Status == "cancelled" {
			names = append(names, j.Name)
		}
	}
	return names
}

// succeeded says the run has a job of that name that succeeded, not skipped.
func (r runFacts) succeeded(name string) bool {
	return slices.ContainsFunc(r.jobs, func(j forgejo.Job) bool { return j.Name == name && j.Status == "success" })
}

// reports are the delivered values its succeeded jobs reported, in job order.
func (r runFacts) reports() []string {
	var out []string
	for _, j := range r.jobs {
		if v := strings.TrimSpace(j.Outputs[deliveredOutput]); v != "" && j.Status == "success" {
			out = append(out, v)
		}
	}
	return out
}

// delivery is what the run delivered: its first report other than "none", "" where it
// reported nothing or only none.
func (r runFacts) delivery() string {
	for _, v := range r.reports() {
		if v != "none" {
			return v
		}
	}
	return ""
}

// carries says whether r, a run of the same workflow as merge's failed or cancelled run m,
// carries what m didn't deliver. r has to have finished with no job failed or cancelled,
// and then: on the merge commit itself, r is the commit's own run of the workflow, which a
// newer run replaced m with, so its verdict is the merge's, none included; on a later
// commit holding the merge, r has to have delivered (applied, published or drafted), as a
// delivering run builds from a tree holding the merge, or, where its workflow reports no
// delivery at all (one that only checks), have run and passed every job that failed or
// was cancelled in m. A later run that reported only none decided its own push had
// nothing to deliver, which says nothing of the merge's.
func carries(m, r runFacts, sameCommit bool) bool {
	if !r.over() || r.broke() {
		return false
	}
	if sameCommit || r.delivery() != "" {
		return true
	}
	if len(r.reports()) > 0 {
		return false
	}
	need := m.unfinished()
	if len(need) == 0 {
		// A run that failed or was cancelled with no job to show for it (cancelled before
		// any job was made): no job of r can be matched to it.
		return false
	}
	for _, name := range need {
		if !r.succeeded(name) {
			return false
		}
	}
	return true
}

// describe is r as the delivered post names what stood in for a failed run.
func (r runFacts) describe(workflow string) string {
	did := "passed"
	if v := r.delivery(); v != "" {
		did = v
	}
	return fmt.Sprintf("%s's run %s on %s, which %s", workflow, runPage(r.repo, r.run.Index), short(r.run.CommitSHA), did)
}

// carried finds, for each workflow with a run on the merge commit sha that failed or was
// cancelled, the run that carries it (carries): the workflow's newest run on sha, where a
// newer run there replaced the broken one, or else the first run of it on a later commit
// on branch that holds sha, the earliest commit first. held names them all, once every
// such workflow has one. going says a run that could carry one is still going. failed is
// the merge commit's failed runs, where a workflow has nothing to carry it and its run on
// sha failed rather than was cancelled: the session's to hear (releaseFailed). A cancelled
// run with nothing yet to carry it is waited for, as the run that replaced it may yet come
// (AGT-81).
func (l Look) carried(repo, branch, sha string, statuses []forgejo.Status) (held string, going bool, failed []failedRun, err error) {
	runs, err := l.commitRuns(repo, sha, statuses) // newest first
	if err != nil {
		return "", false, nil, err
	}
	failedOnSHA := failedRuns(repo, statuses)
	dead := func(number int) bool {
		return slices.ContainsFunc(failedOnSHA, func(f failedRun) bool { return f.Number == number && f.Dead })
	}
	var workflows []string
	for _, run := range runs {
		if (run.Status == "failure" || run.Status == "cancelled" || dead(run.Index)) && !slices.Contains(workflows, run.Workflow) {
			workflows = append(workflows, run.Workflow)
		}
	}
	if len(workflows) == 0 {
		// The statuses say a run failed, and no run on sha shows it: nothing to carry.
		return "", false, failedOnSHA, nil
	}
	var later []string
	var names []string
	var replacedFailed []failedRun // later runs that failed where the merge's was cancelled
	waiting := true                // every workflow without a carrier had its run cancelled
	for _, workflow := range workflows {
		newest := runs[slices.IndexFunc(runs, func(r forgejo.Run) bool { return r.Workflow == workflow })]
		m, err := l.runFacts(repo, newest)
		if err != nil {
			return "", false, nil, err
		}
		if !dead(newest.Index) {
			if !m.over() {
				going = true
				continue
			}
			if carries(runFacts{}, m, true) {
				names = append(names, m.describe(workflow))
				continue
			}
		}
		if later == nil {
			commits, err := l.Forge.After(repo, branch, sha)
			if err != nil {
				return "", false, nil, err
			}
			later = append(holders(commits, sha), "") // never nil once read
		}
		found := false
		for _, c := range later {
			if c == "" {
				break
			}
			on, err := l.commitRuns(repo, c, nil)
			if err != nil {
				return "", false, nil, err
			}
			i := slices.IndexFunc(on, func(r forgejo.Run) bool { return r.Workflow == workflow && r.Status != "cancelled" })
			if i < 0 {
				continue
			}
			r, err := l.runFacts(repo, on[i])
			if err != nil {
				return "", false, nil, err
			}
			if !r.over() {
				going = true
				break
			}
			if carries(m, r, false) {
				names, found = append(names, r.describe(workflow)), true
				break
			}
			if r.broke() {
				replacedFailed = append(replacedFailed, failedRun{Number: r.run.Index, URL: runPage(repo, r.run.Index)})
			}
		}
		if !found && (newest.Status != "cancelled" || dead(newest.Index)) {
			waiting = false
		}
		if !found {
			names = append(names, "")
		}
	}
	if slices.Contains(names, "") || going && len(names) < len(workflows) {
		switch {
		case !waiting:
			return "", going, failedOnSHA, nil
		case len(replacedFailed) > 0 && !going:
			// What replaced a cancelled run failed: that failure is the session's to hear.
			return "", false, replacedFailed, nil
		}
		return "", going, nil, nil
	}
	return strings.Join(names, " and "), false, nil, nil
}

// mainDelivered is what the runs on the merge commit sha said they delivered, where no
// release carries the change: "applied", with the run that applied it; else "none", with
// a run that said it, where every report was none; else "", where they reported nothing.
// Each workflow's newest run on sha counts, a run it replaced not.
func (l Look) mainDelivered(repo, sha string) (string, string, error) {
	runs, err := l.commitRuns(repo, sha, nil)
	if err != nil {
		return "", "", err
	}
	delivered, page := "", ""
	seen := map[string]bool{}
	for _, run := range runs {
		if seen[run.Workflow] {
			continue
		}
		seen[run.Workflow] = true
		f, err := l.runFacts(repo, run)
		if err != nil {
			return "", "", err
		}
		for _, v := range f.reports() {
			switch {
			case v == "applied":
				return "applied", runPage(repo, run.Index), nil
			case v == "none" && delivered == "":
				delivered, page = "none", runPage(repo, run.Index)
			case v != "none":
				// A release or image it published or drafted is the release's to name,
				// which release() reads first; this run said it delivered, so not none.
				delivered, page = "-", ""
			}
		}
	}
	if delivered == "-" {
		return "", "", nil
	}
	return delivered, page, nil
}
