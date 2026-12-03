package pr

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// Where a run's time went (AHT-247): each job's wait for a runner, its own run and its
// steps, from the start and stop Forgejo records on every step. A job has no times of its
// own in Forgejo's API; its steps do, the first ("Set up job") starting when a runner
// takes it and the last ("Complete job") stopping when it ends.

// timedRun is a run to time and which commit of the pull request it ran on.
type timedRun struct {
	number int
	on     string
}

// timesRuns is the runs t covers: a run named by its URL, or a pull request's head runs
// and, once it merged, the release runs on its merge commit, which pull-request logs
// does not reach by the pull request.
func timesRuns(c *forgejo.Client, t LogTarget) ([]timedRun, error) {
	if t.Run != 0 {
		return []timedRun{{number: t.Run}}, nil
	}
	p, err := c.PR(t.Repo, t.PR.Number)
	if err != nil {
		return nil, err
	}
	var out []timedRun
	add := func(sha, on string) error {
		statuses, err := c.Statuses(t.Repo, sha)
		if err != nil {
			return err
		}
		var numbers []int
		for _, s := range statuses {
			if n := runNumber(s); n != 0 && !slices.Contains(numbers, n) {
				numbers = append(numbers, n)
			}
		}
		slices.Sort(numbers)
		for _, n := range numbers {
			out = append(out, timedRun{number: n, on: fmt.Sprintf("%s %s", on, short(sha))})
		}
		return nil
	}
	if err := add(p.Head.SHA, "the head"); err != nil {
		return nil, err
	}
	if p.Merged && p.MergeCommitSHA != "" {
		if err := add(p.MergeCommitSHA, "the merge commit"); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no run has reported on %s, the head of %s", short(p.Head.SHA), t.PR)
	}
	return out, nil
}

// Times prints where the target's runs spent their time, jobs in the order they started.
// job, when not empty, narrows each run to the jobs of that name.
func Times(t LogTarget, job string, w io.Writer) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	return times(c, t, job, time.Local, time.Now(), w)
}

func times(c *forgejo.Client, t LogTarget, job string, zone *time.Location, now time.Time, w io.Writer) error {
	runs, err := timesRuns(c, t)
	if err != nil {
		return err
	}
	for i, r := range runs {
		if i > 0 {
			fmt.Fprintln(w)
		}
		if err := timeRun(c, t.Repo, r, t.Job, job, zone, now, w); err != nil {
			return err
		}
	}
	return nil
}

// forgejoTime reads one of Forgejo's times; a step not yet started or stopped has none, which
// Forgejo sends as null, nothing or the zero time.
func forgejoTime(s string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339, s)
	return at, err == nil && at.Year() > 2000
}

// timedJob is a job with its steps and when it was ready to run, started and stopped.
type timedJob struct {
	forgejo.Job
	ready, started, stopped time.Time
}

// jobSpan is when j's first step started and its last stopped.
func jobSpan(j forgejo.Job) (started, stopped time.Time) {
	for _, s := range j.Steps {
		if at, ok := forgejoTime(s.Started); ok && (started.IsZero() || at.Before(started)) {
			started = at
		}
		if at, ok := forgejoTime(s.Stopped); ok && at.After(stopped) {
			stopped = at
		}
	}
	return started, stopped
}

// neededBy is whether a job named name is what a need names: the job itself, or one of a
// matrix job's, which Forgejo names "build (rust, …)".
func neededBy(name, need string) bool {
	return name == need || strings.HasPrefix(name, need+" (")
}

// readyAt is when jobs[i] could run: its run's creation, or the last of its needs to
// stop. A skipped need stopped nothing, so it counts as ready when its own needs were.
// A need that can't be matched by name, or hasn't stopped, leaves it unknown (zero).
func readyAt(jobs []timedJob, i int, created time.Time, depth int) time.Time {
	if depth > len(jobs) {
		return time.Time{} // a cycle, which Forgejo would refuse to run
	}
	ready := created
	for _, need := range plainNeeds(jobs[i].Job) {
		found := false
		for k, o := range jobs {
			if !neededBy(o.Name, need) {
				continue
			}
			found = true
			done := o.stopped
			if o.Status == "skipped" {
				done = readyAt(jobs, k, created, depth+1)
			}
			if done.IsZero() {
				return time.Time{}
			}
			if done.After(ready) {
				ready = done
			}
		}
		if !found {
			return time.Time{}
		}
	}
	return ready
}

// shownName is a job's name cut to fit the table: a matrix job's lists its every value.
func shownName(name string) string {
	const most = 48
	if r := []rune(name); len(r) > most {
		return string(r[:most-1]) + "…"
	}
	return name
}

func timeRun(c *forgejo.Client, repo string, r timedRun, index int, name string, zone *time.Location, now time.Time, w io.Writer) error {
	run, err := c.Run(repo, r.number)
	if err != nil {
		return err
	}
	if run.ID == 0 {
		return fmt.Errorf("%s has no run %d", repo, r.number)
	}
	listed, err := c.Jobs(repo, run.ID)
	if err != nil {
		return err
	}
	var jobs []timedJob
	for _, l := range listed {
		j := timedJob{Job: l}
		if l.TaskID != 0 {
			full, err := c.Job(repo, l.ID)
			if err != nil {
				return err
			}
			j.Job = *full
		}
		j.started, j.stopped = jobSpan(j.Job)
		if unfinished(j.Status) {
			// Its finished steps' stops are not its own: it hasn't stopped.
			j.stopped = time.Time{}
		}
		jobs = append(jobs, j)
	}
	created, _ := forgejoTime(run.Created)
	for i := range jobs {
		jobs[i].ready = readyAt(jobs, i, created, 0)
	}
	slices.SortStableFunc(jobs, func(a, b timedJob) int {
		switch {
		case a.started.IsZero() && b.started.IsZero():
			return 0
		case a.started.IsZero():
			return 1
		case b.started.IsZero():
			return -1
		}
		return a.started.Compare(b.started)
	})

	head := fmt.Sprintf("run %d", r.number)
	if run.Workflow != "" {
		head += " " + run.Workflow
	}
	if r.on != "" {
		head += " on " + r.on
	}
	head += " (" + run.Status + ")"
	if !created.IsZero() {
		head += ": created " + wallClock(created, zone)
		if end, ok := forgejoTime(run.Stopped); ok && !unfinished(run.Status) {
			head += ", over " + wallClock(end, zone) + ", " + took(end.Sub(created))
		} else if unfinished(run.Status) {
			head += ", " + soFar(now.Sub(created))
		}
	}
	fmt.Fprintf(w, "%s, %s/%s/actions/runs/%d\n", head, "https://"+forgejo.Host, repo, r.number)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  job\tstatus\twaited\tran\tfrom\tto\t")
	var skipped, outputs []string
	for _, j := range jobs {
		if index >= 0 {
			if m := jobURL.FindStringSubmatch(j.HTMLURL); m == nil || m[2] != strconv.Itoa(index) {
				continue
			}
		}
		if name != "" && j.Name != name {
			continue
		}
		if j.Status == "skipped" {
			skipped = append(skipped, shownName(j.Name))
			continue
		}
		waited, ran, from, to := "-", "-", "-", "-"
		if !j.started.IsZero() {
			from = wallClock(j.started, zone)
			if !j.ready.IsZero() {
				waited = took(j.started.Sub(j.ready))
			}
		}
		if !j.stopped.IsZero() {
			to = wallClock(j.stopped, zone)
			if !j.started.IsZero() {
				ran = took(j.stopped.Sub(j.started))
			}
		}
		if unfinished(j.Status) {
			switch {
			case !j.started.IsZero():
				ran = soFar(now.Sub(j.started))
			case !j.ready.IsZero():
				waited = soFar(now.Sub(j.ready))
			}
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t\n", shownName(j.Name), j.Status, waited, ran, from, to)
		outputs = append(outputs, jobOutputs(j.Name, j.Outputs)...)
		for _, s := range j.Steps {
			if s.Status == "skipped" {
				continue
			}
			spent := "-"
			start, ok1 := forgejoTime(s.Started)
			stop, ok2 := forgejoTime(s.Stopped)
			switch {
			case ok1 && ok2:
				spent = took(stop.Sub(start))
			case ok1 && unfinished(s.Status):
				spent = soFar(now.Sub(start))
			}
			fmt.Fprintf(tw, "    %s\t%s\t\t%s\t\t\t\n", shownName(fmt.Sprintf("%d %s", s.Number, s.Name)), s.Status, spent)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, o := range outputs {
		fmt.Fprintln(w, o)
	}
	if len(skipped) > 0 {
		fmt.Fprintf(w, "  skipped: %s\n", strings.Join(skipped, ", "))
	}
	return nil
}

// jobOutputs is a job's outputs, as its task set them (FORGEJO-75), a line each by name, as
// "deliver output delivered: published v1.2.3". They follow the table rather than sit in it,
// so a long value widens none of its columns; a line break in a value is written as \n, so
// each output stays on its line.
func jobOutputs(job string, outputs map[string]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(outputs)) {
		out = append(out, fmt.Sprintf("  %s output %s: %s", shownName(job), k, strings.ReplaceAll(outputs[k], "\n", `\n`)))
	}
	return out
}

// wallClock is a moment as a wall clock in zone.
func wallClock(at time.Time, zone *time.Location) string { return at.In(zone).Format("3:04:05 PM") }

// unfinished is whether a run, job or step of this status is still to end: waiting for a
// runner or its needs, or running.
func unfinished(status string) bool {
	return status == "running" || status == "waiting" || status == "blocked"
}

// soFar is how long something still going has taken until now, as "2m54s so far".
func soFar(d time.Duration) string { return took(d) + " so far" }

// took is a span to the second, as "2m54s".
func took(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}
