package pr

import (
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// Why a home Forgejo job waits (AGT-71). Forgejo hands a waiting job to a runner that has
// every label its runs-on names, so a job waits while each such runner is offline or busy,
// or forever when no runner has them all. The runners and their labels are the API's; which
// runner a running job is on is not, so it is read from the first line of the job's log,
// where the runner names itself by its UUID.

// busy is a job a runner is running.
type busy struct {
	job    forgejo.RunnerJob
	runner string // the runner's UUID, "" when its log didn't say
}

// ciState is the runners and the jobs waiting and running across the token's
// organizations.
type ciState struct {
	runners []forgejo.Runner
	waiting []forgejo.RunnerJob
	running []busy
}

// runnerLine is how a log's first line names the runner that took the job:
// "Runner <uuid> (version:v13.2.0.0) received task 65222 of job scope, ...".
var runnerLine = regexp.MustCompile(`Runner ([0-9a-f-]{36}) `)

// readCI reads the runners each organization can use and its waiting and running jobs.
func readCI(c *forgejo.Client) (ciState, error) {
	var s ciState
	orgs, err := c.Orgs()
	if err != nil {
		return s, err
	}
	for _, org := range orgs {
		runners, err := c.OrgRunners(org)
		if err != nil {
			return s, fmt.Errorf("%s's runners: %w", org, err)
		}
		for _, r := range runners {
			if !slices.ContainsFunc(s.runners, func(h forgejo.Runner) bool { return h.ID == r.ID }) {
				s.runners = append(s.runners, r)
			}
		}
		jobs, err := c.RunnerJobs(org)
		if err != nil {
			return s, fmt.Errorf("%s's jobs: %w", org, err)
		}
		for _, j := range jobs {
			switch j.Status {
			case "waiting":
				s.waiting = append(s.waiting, j)
			case "running":
				s.running = append(s.running, busy{job: j, runner: runnerOf(c, j)})
			}
		}
	}
	return s, nil
}

// runnerOf is the UUID of the runner running j, from its log, or "" when the log can't say.
func runnerOf(c *forgejo.Client, j forgejo.RunnerJob) string {
	m := jobPage.FindStringSubmatch(j.HTMLURL)
	if m == nil {
		return ""
	}
	head, err := c.LogHead(m[1], j.ID, 1024)
	if err != nil {
		return ""
	}
	if r := runnerLine.FindSubmatch(head); r != nil {
		return string(r[1])
	}
	return ""
}

// jobPage is a job's web page, as html_url gives it: the repo is its first group.
var jobPage = regexp.MustCompile(`^https://[^/]+/([^/]+/[^/]+)/actions/runs/`)

// canTake is whether runner r has every label runs-on names (records.Takes).
func canTake(r forgejo.Runner, runsOn []string) bool { return records.Takes(r.Labels, runsOn) }

// Runners prints why the target's waiting jobs wait, or, with no target, every runner
// and what it is doing.
func Runners(t *LogTarget, job string, w io.Writer) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	return runners(c, t, job, w)
}

func runners(c *forgejo.Client, t *LogTarget, job string, w io.Writer) error {
	s, err := readCI(c)
	if err != nil {
		return err
	}
	if t == nil {
		writeAllRunners(s, w)
		return nil
	}
	runs, err := targetRuns(c, *t)
	if err != nil {
		return err
	}
	jobs, err := listJobs(c, t.Repo, runs)
	if err != nil {
		return err
	}
	if t.Job >= 0 || job != "" {
		if jobs, err = named(jobs, *t, LogOptions{Job: job}); err != nil {
			return err
		}
	}
	// The target repo's own runners are the ones that can take its jobs, a repo's or a
	// user's runner included, which the organizations' lists don't carry.
	visible, err := c.Runners(t.Repo)
	if err != nil {
		return fmt.Errorf("%s's runners: %w", t.Repo, err)
	}
	s.runners = visible
	// A blocked job waits on the jobs it needs, not on a runner: one named is told whole,
	// the rest of a run are one line.
	wrote := false
	var blocked []string
	for _, j := range jobs {
		switch {
		case j.Status == "waiting":
			writeWaiting(s, j, w)
			wrote = true
		case j.Status == "blocked" && len(jobs) == 1:
			fmt.Fprintf(w, "== %s (blocked)\n%s\nwaits for the jobs it needs to finish, not a runner: %s\n", j.Name, j.HTMLURL, strings.Join(j.Needs, ", "))
			wrote = true
		case j.Status == "blocked":
			blocked = append(blocked, j.Name)
		}
	}
	if len(blocked) > 0 {
		fmt.Fprintf(w, "%d more wait for the jobs they need, not a runner: %s\n", len(blocked), strings.Join(blocked, "; "))
		wrote = true
	}
	if !wrote {
		var states []string
		for _, j := range jobs {
			states = append(states, j.Name+" "+j.Status)
		}
		fmt.Fprintf(w, "nothing there is waiting: %s\n", strings.Join(states, ", "))
	}
	return nil
}

// writeWaiting says what job j needs, which runners have it and what each is doing.
func writeWaiting(s ciState, j forgejo.Job, w io.Writer) {
	runsOn := j.RunsOn
	fmt.Fprintf(w, "== %s (waiting)\n%s\n", j.Name, j.HTMLURL)
	if len(runsOn) == 0 {
		fmt.Fprint(w, "its runs-on names no runner labels, and Forgejo gives such a job to no runner\n\n")
		return
	}
	fmt.Fprintf(w, "needs a runner with: %s\n", strings.Join(runsOn, ", "))
	var able []forgejo.Runner
	for _, r := range s.runners {
		if canTake(r, runsOn) {
			able = append(able, r)
		}
	}
	if len(able) == 0 {
		fmt.Fprintln(w, "no runner has all of those labels, so it waits until one does:")
		for _, r := range s.runners {
			fmt.Fprintf(w, "  %s (%s) has %s; lacks %s\n", r.Name, r.Status, strings.Join(r.Labels, ", "), strings.Join(lacking(r, runsOn), ", "))
		}
		fmt.Fprintln(w)
		return
	}
	online, idle := 0, ""
	for _, r := range able {
		writeRunner(s, r, w)
		if r.Status != "offline" {
			online++
		}
		if r.Status == "idle" && idle == "" {
			idle = r.Name
		}
	}
	switch {
	case online == 0:
		fmt.Fprintln(w, "every runner that can take it is offline")
	case idle != "":
		fmt.Fprintf(w, "%s is idle and has those labels, so no runner is what it waits on\n", idle)
	}
	ahead := 0
	for _, o := range s.waiting {
		if o.ID != j.ID && slices.ContainsFunc(able, func(r forgejo.Runner) bool { return canTake(r, o.RunsOn) }) {
			ahead++
		}
	}
	if ahead > 0 {
		fmt.Fprintf(w, "%d other waiting jobs need the same runners; Forgejo hands out higher-priority runs first, then the longest waiting\n", ahead)
	}
	fmt.Fprintln(w)
}

// writeAllRunners lists every runner, what it runs and how many waiting jobs it could take,
// then the waiting jobs no runner can take.
func writeAllRunners(s ciState, w io.Writer) {
	for _, r := range s.runners {
		writeRunner(s, r, w)
		n := 0
		for _, j := range s.waiting {
			if canTake(r, j.RunsOn) {
				n++
			}
		}
		if n > 0 {
			fmt.Fprintf(w, "    could take %d waiting jobs\n", n)
		}
	}
	unknown := 0
	for _, b := range s.running {
		if b.runner == "" {
			unknown++
		}
	}
	if unknown > 0 {
		fmt.Fprintf(w, "%d running jobs didn't say which runner has them\n", unknown)
	}
	for _, j := range s.waiting {
		if !slices.ContainsFunc(s.runners, func(r forgejo.Runner) bool { return canTake(r, j.RunsOn) }) {
			needs := "names no runner labels"
			if len(j.RunsOn) > 0 {
				needs = "needs " + strings.Join(j.RunsOn, ", ")
			}
			fmt.Fprintf(w, "no runner can take %s, which %s: %s\n", j.Name, needs, j.HTMLURL)
		}
	}
	if len(s.waiting) > 0 {
		fmt.Fprintf(w, "%d jobs are waiting; pull-request queue says whose, by repo and run, and how long each has waited\n", len(s.waiting))
	}
}

// writeRunner prints one runner, its labels and the jobs it is running.
func writeRunner(s ciState, r forgejo.Runner, w io.Writer) {
	fmt.Fprintf(w, "  %s: %s, labels %s\n", r.Name, r.Status, strings.Join(r.Labels, ", "))
	for _, b := range s.running {
		if b.runner == r.UUID {
			fmt.Fprintf(w, "    running %s: %s\n", b.job.Name, b.job.HTMLURL)
		}
	}
}

// lacking is the labels of runsOn runner r doesn't have.
func lacking(r forgejo.Runner, runsOn []string) []string {
	var out []string
	for _, l := range runsOn {
		if !slices.Contains(r.Labels, l) {
			out = append(out, l)
		}
	}
	return out
}
