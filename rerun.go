package pr

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// Rerun reruns jobs of the target's runs: the job a URL or --job names, or else each
// failed job that no other failed job comes before, since Forgejo reruns a job with
// every job that depends on it (AGT-53). The run numbers and job places the web page
// shows are looked up here, so no caller builds an API path from them.
func Rerun(t LogTarget, job string, w io.Writer) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	return rerun(c, t, job, w)
}

func rerun(c *forgejo.Client, t LogTarget, job string, w io.Writer) error {
	runs, err := targetRuns(c, t)
	if err != nil {
		return err
	}
	jobs, err := listJobs(c, t.Repo, runs)
	if err != nil {
		return err
	}
	var picked []forgejo.Job
	if t.Job >= 0 || job != "" {
		picked, err = chosen(jobs, t, LogOptions{Job: job})
		if err != nil {
			return err
		}
	} else if picked = firstFailures(jobs); len(picked) == 0 {
		return errors.New("nothing failed there; name a job with --job, or give its URL, to rerun one that didn't")
	}
	for _, j := range picked {
		if err := c.RerunJob(t.Repo, j.ID); err != nil {
			return fmt.Errorf("rerunning %s (%s): %w", j.Name, j.Status, err)
		}
		line := "reran " + j.Name
		if after := dependents(jobs, j); len(after) > 0 {
			line += ", with " + strings.Join(after, ", ") + " after it"
		}
		fmt.Fprintf(w, "%s: %s\n", line, runLink(j))
	}
	fmt.Fprintln(w, "follow it with pull-request logs <that URL> --follow")
	return nil
}

// firstFailures is the failed jobs no other failed job is needed by: rerunning them
// reruns the rest.
func firstFailures(jobs []forgejo.Job) []forgejo.Job {
	var out []forgejo.Job
	for _, j := range jobs {
		if j.Status != "failure" {
			continue
		}
		first := true
		for _, need := range j.Needs {
			for _, k := range jobs {
				if k.Status == "failure" && isNeed(need, k.Name) {
					first = false
				}
			}
		}
		if first {
			out = append(out, j)
		}
	}
	return out
}

// dependents names the jobs that need j, directly or through another, which Forgejo
// reruns with it.
func dependents(jobs []forgejo.Job, j forgejo.Job) []string {
	seen := map[string]bool{j.Name: true}
	var out []string
	for grew := true; grew; {
		grew = false
		for _, k := range jobs {
			if seen[k.Name] {
				continue
			}
			for _, need := range k.Needs {
				if needsOneOf(need, seen) {
					seen[k.Name], grew = true, true
					out = append(out, k.Name)
					break
				}
			}
		}
	}
	return out
}

func needsOneOf(need string, set map[string]bool) bool {
	for name := range set {
		if isNeed(need, name) {
			return true
		}
	}
	return false
}

// isNeed says whether a job's need is the job called name. A job from a reusable
// workflow is needed under its namespace: "__namespace.<hash>.pcs".
func isNeed(need, name string) bool {
	return need == name || strings.HasSuffix(need, "."+name)
}

// runLink is the web page of j's run, without the attempt a rerun makes stale.
func runLink(j forgejo.Job) string {
	if i := strings.Index(j.HTMLURL, "/jobs/"); i >= 0 {
		return j.HTMLURL[:i]
	}
	return j.HTMLURL
}
