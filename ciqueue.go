package pr

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// Whose jobs are waiting on the home Forgejo (AGT-86): every waiting job in the token's
// organizations, grouped by repo and run, each run with its workflow, what started it and
// its title, each job with how long it has waited and the runner labels it needs, then the
// totals. Forgejo's list of an organization's jobs carries no times or titles, so each run
// with a waiting job is read once, and its jobs once when a waiting job needs others.

// queuedRun is one run with jobs waiting in it.
type queuedRun struct {
	repo    string
	number  int
	run     forgejo.Run
	waiting []forgejo.RunnerJob
	// ready is when each waiting job could run, by its ID: its run's creation, or the end
	// of the last job it needs; zero when that can't be told.
	ready map[int64]time.Time
}

// CIQueue prints the jobs waiting for a runner on the home Forgejo, whose they are and how
// long each has waited.
func CIQueue(w io.Writer) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	return ciQueue(c, time.Local, time.Now(), w)
}

func ciQueue(c *forgejo.Client, zone *time.Location, now time.Time, w io.Writer) error {
	orgs, err := c.Orgs()
	if err != nil {
		return err
	}
	var runs []*queuedRun
	running := 0
	for _, org := range orgs {
		jobs, err := c.RunnerJobs(org)
		if err != nil {
			return fmt.Errorf("%s's jobs: %w", org, err)
		}
		for _, j := range jobs {
			if j.Status == "running" {
				running++
			}
			if j.Status != "waiting" {
				continue
			}
			m := runURL.FindStringSubmatch(j.HTMLURL)
			if m == nil {
				return fmt.Errorf("job %d's page %q names no run", j.ID, j.HTMLURL)
			}
			n, _ := strconv.Atoi(m[2])
			i := slices.IndexFunc(runs, func(r *queuedRun) bool { return r.repo == m[1] && r.number == n })
			if i < 0 {
				runs = append(runs, &queuedRun{repo: m[1], number: n})
				i = len(runs) - 1
			}
			runs[i].waiting = append(runs[i].waiting, j)
		}
	}
	if len(runs) == 0 {
		fmt.Fprintf(w, "no job is waiting for a runner; %d running\n", running)
		return nil
	}
	// One run's reads wait on Forgejo, so several runs are read at once.
	errs := make([]error, len(runs))
	slots := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, r := range runs {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			errs[i] = r.read(c)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	writeQueue(runs, running, zone, now, w)
	return nil
}

// read fills in r's run and when each of its waiting jobs became ready to run.
func (r *queuedRun) read(c *forgejo.Client) error {
	run, err := c.Run(r.repo, r.number)
	if err != nil {
		return fmt.Errorf("%s run %d: %w", r.repo, r.number, err)
	}
	r.run = run
	created, _ := forgejoTime(run.Created)
	r.ready = map[int64]time.Time{}
	needy := false
	for _, j := range r.waiting {
		r.ready[j.ID] = created
		needy = needy || len(j.Needs) > 0
	}
	if !needy || run.ID == 0 {
		return nil
	}
	// A job that needs others became ready when the last of them stopped, which only
	// the needed jobs' steps record.
	listed, err := c.Jobs(r.repo, run.ID)
	if err != nil {
		return fmt.Errorf("%s run %d's jobs: %w", r.repo, r.number, err)
	}
	needed := map[string]bool{}
	for _, j := range r.waiting {
		for _, n := range plainNeeds(forgejo.Job{Needs: j.Needs}) {
			needed[n] = true
		}
	}
	jobs := make([]timedJob, len(listed))
	for i, l := range listed {
		jobs[i].Job = l
		wanted := false
		for n := range needed {
			wanted = wanted || neededBy(l.Name, n)
		}
		if wanted && l.TaskID != 0 {
			full, err := c.Job(r.repo, l.ID)
			if err != nil {
				return err
			}
			jobs[i].Job = *full
		}
		jobs[i].started, jobs[i].stopped = jobSpan(jobs[i].Job)
		if unfinished(jobs[i].Status) {
			jobs[i].stopped = time.Time{}
		}
	}
	for i, l := range listed {
		if k := slices.IndexFunc(r.waiting, func(j forgejo.RunnerJob) bool { return j.ID == l.ID }); k >= 0 {
			r.ready[l.ID] = readyAt(jobs, i, created, 0)
		}
	}
	return nil
}

// oldest is when r's longest-waiting job became ready, zero when none can be told.
func (r *queuedRun) oldest() time.Time {
	var at time.Time
	for _, t := range r.ready {
		if !t.IsZero() && (at.IsZero() || t.Before(at)) {
			at = t
		}
	}
	return at
}

// writeQueue prints the totals, then each repo with the most waiting jobs first, its runs
// longest-waiting first, and each run's waiting jobs.
func writeQueue(runs []*queuedRun, running int, zone *time.Location, now time.Time, w io.Writer) {
	type repoJobs struct {
		name string
		runs []*queuedRun
		jobs int
	}
	var repos []*repoJobs
	labels := map[string]int{}
	total := 0
	for _, r := range runs {
		i := slices.IndexFunc(repos, func(p *repoJobs) bool { return p.name == r.repo })
		if i < 0 {
			repos = append(repos, &repoJobs{name: r.repo})
			i = len(repos) - 1
		}
		repos[i].runs = append(repos[i].runs, r)
		repos[i].jobs += len(r.waiting)
		total += len(r.waiting)
		for _, j := range r.waiting {
			labels[runsOnText(j.RunsOn)]++
		}
	}
	slices.SortStableFunc(repos, func(a, b *repoJobs) int {
		if a.jobs != b.jobs {
			return b.jobs - a.jobs
		}
		return strings.Compare(a.name, b.name)
	})
	fmt.Fprintf(w, "%d jobs waiting for a runner, in %d runs of %d repos; %d running\n", total, len(runs), len(repos), running)
	needs := slices.Collect(maps.Keys(labels))
	slices.SortFunc(needs, func(a, b string) int {
		if labels[a] != labels[b] {
			return labels[b] - labels[a]
		}
		return strings.Compare(a, b)
	})
	for _, l := range needs {
		fmt.Fprintf(w, "  %d need %s\n", labels[l], l)
	}
	for _, p := range repos {
		fmt.Fprintf(w, "\n%s: %d waiting\n", p.name, p.jobs)
		slices.SortStableFunc(p.runs, func(a, b *queuedRun) int {
			x, y := a.oldest(), b.oldest()
			switch {
			case x.IsZero() && y.IsZero():
				return a.number - b.number
			case x.IsZero():
				return 1
			case y.IsZero():
				return -1
			}
			return x.Compare(y)
		})
		for _, r := range p.runs {
			fmt.Fprintf(w, "  %s\n", runHeading(r, zone))
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			for _, j := range r.waiting {
				waited := "-"
				if at := r.ready[j.ID]; !at.IsZero() {
					waited = "waited " + took(now.Sub(at))
				}
				fmt.Fprintf(tw, "    %s\t%s\tneeds %s\t\n", shownName(j.Name), waited, runsOnText(j.RunsOn))
			}
			tw.Flush()
		}
	}
}

// runHeading is a run's line: its number, workflow, what started it on which ref, its
// title, when it was created and its page.
func runHeading(r *queuedRun, zone *time.Location) string {
	s := fmt.Sprintf("run %d", r.number)
	if r.run.Workflow != "" {
		s += " " + r.run.Workflow
	}
	var by []string
	if r.run.Trigger != "" {
		by = append(by, r.run.Trigger)
	}
	if r.run.Ref != "" {
		by = append(by, "on "+r.run.Ref)
	}
	if len(by) > 0 {
		s += " (" + strings.Join(by, " ") + ")"
	}
	if r.run.Title != "" {
		s += ": " + strconv.Quote(r.run.Title)
	}
	if created, ok := forgejoTime(r.run.Created); ok {
		s += ", created " + wallClock(created, zone)
	}
	return s + ", " + "https://" + forgejo.Host + "/" + r.repo + "/actions/runs/" + strconv.Itoa(r.number)
}

// runsOnText is the labels a job's runs-on names, or says it names none.
func runsOnText(runsOn []string) string {
	if len(runsOn) == 0 {
		return "no runner labels (no runner will take it)"
	}
	return strings.Join(runsOn, ", ")
}
