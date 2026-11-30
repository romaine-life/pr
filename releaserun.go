package pr

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// Which run is a commit's release run (AGT-81, AGT-84). A commit's statuses name only the
// runs a push or a pull request started: a run a workflow_dispatch started (the release
// protocol's, strip-owner's) writes none, so the run that released phone v0.1.8 (53) was
// missing from its commit while the run it replaced (52) was there. And a run Forgejo
// cancelled before it started, because a newer run joined its concurrency group (our
// Forgejo's patch 0008, queue replaces waiting runs), shows a failed status for each of its
// jobs, though it is no failure of the change: the newer run, on the same commit or a later
// one holding it, carries it (at-home-tools run 3990, replaced by 3999 on a later commit;
// 4032 by 4041; phone 52 by 53 on the same commit). So the runs on a commit are read from
// Forgejo's runs list as well as its statuses, and a cancelled run is never the one that
// failed, published or delivered.

// commitRuns is every run on sha, newest first: Forgejo's runs on the commit, a dispatched
// one included, and any run the statuses name that the list lacks. Each has its number.
func (l Look) commitRuns(repo, sha string, statuses []forgejo.Status) ([]forgejo.Run, error) {
	runs, err := l.Forge.CommitRuns(repo, sha)
	if err != nil {
		return nil, err
	}
	for i := range runs {
		if runs[i].Index == 0 {
			runs[i].Index = pageNumber(runs[i].HTMLURL)
		}
	}
	for _, s := range statuses {
		number := runNumber(s)
		if number == 0 || slices.ContainsFunc(runs, func(r forgejo.Run) bool { return r.Index == number }) {
			continue
		}
		r, err := l.Forge.Run(repo, number)
		if err != nil {
			return nil, err
		}
		if r.ID == 0 {
			continue
		}
		r.Index = number
		runs = append(runs, r)
	}
	slices.SortStableFunc(runs, func(a, b forgejo.Run) int { return b.Index - a.Index })
	return runs, nil
}

// pageNumber is the run number a run's page names, 0 for none.
func pageNumber(page string) int {
	m := statusRun.FindStringSubmatch(page)
	if m == nil {
		return 0
	}
	number, _ := strconv.Atoi(m[1])
	return number
}

// runState is run number on repo: from runs where it is listed, else as
// Forgejo answers for it.
func (l Look) runState(repo string, number int, runs []forgejo.Run) (forgejo.Run, error) {
	if i := slices.IndexFunc(runs, func(r forgejo.Run) bool { return r.Index == number }); i >= 0 {
		return runs[i], nil
	}
	return l.Forge.Run(repo, number)
}

// cancelledOnly names the workflows of the runs that failed on a commit, when each of those
// runs was cancelled: none of them failed on its own, and a newer run of its workflow
// stands in for it. A run a killed runner left with jobs blocked for good (markAbandoned)
// or a job that failed is a failure, and so is a commit with no failed run.
func (l Look) cancelledOnly(repo string, statuses []forgejo.Status) ([]string, bool, error) {
	failed := failedRuns(repo, statuses)
	if len(failed) == 0 {
		return nil, false, nil
	}
	var workflows []string
	for _, f := range failed {
		if f.Dead {
			return nil, false, nil
		}
		r, err := l.Forge.Run(repo, f.Number)
		if err != nil {
			return nil, false, err
		}
		if r.Status != "cancelled" {
			return nil, false, nil
		}
		if !slices.Contains(workflows, r.Workflow) {
			workflows = append(workflows, r.Workflow)
		}
	}
	return workflows, true, nil
}

// successors reads the runs that stand in for cancelled runs of workflows on sha: for each
// workflow, its newest run not cancelled on sha itself, or else on the first commit after
// sha on branch that holds it and has one. going says one is still going; failed are those
// that failed; held names them all, the earliest commit first, once each workflow has one
// and every one passed, and is "" while any workflow has none.
func (l Look) successors(repo, branch, sha string, workflows []string) (going bool, failed []failedRun, held string, err error) {
	after, err := l.Forge.After(repo, branch, sha)
	if err != nil {
		return false, nil, "", err
	}
	left := slices.Clone(workflows)
	var passed []string
	for _, c := range append([]string{sha}, holders(after, sha)...) {
		if len(left) == 0 {
			break
		}
		runs, err := l.commitRuns(repo, c, nil)
		if err != nil {
			return false, nil, "", err
		}
		left = slices.DeleteFunc(left, func(workflow string) bool {
			i := slices.IndexFunc(runs, func(r forgejo.Run) bool { return r.Workflow == workflow && r.Status != "cancelled" })
			if i < 0 {
				return false
			}
			r := runs[i]
			switch {
			case !r.Over():
				going = true
			case r.Status == "failure":
				failed = append(failed, failedRun{Number: r.Index, URL: runPage(repo, r.Index)})
			default:
				passed = append(passed, fmt.Sprintf("%s's run %s on %s", workflow, runPage(repo, r.Index), short(c)))
			}
			return true
		})
	}
	if len(left) == 0 && !going && len(failed) == 0 {
		held = strings.Join(passed, " and ")
	}
	return going, failed, held, nil
}
