package pr

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// followEvery is how often a follow asks for more. Forgejo tells nothing when a job's
// log grows, so this is a poll, of two API calls per run, only while someone follows.
// Its web page polls too. A variable so tests needn't wait.
var followEvery = 2 * time.Second

const (
	shortStep    = 40 // A failed step this short prints whole.
	afterMatch   = 2  // What says why often follows the line that says it failed.
	failureTail  = 15
	failureLimit = 60
)

var (
	logStamp  = regexp.MustCompile(`^\d{4}-\d\d-\d\dT[0-9:.]+Z `)
	ansi      = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	errorLine = regexp.MustCompile(`(?i)\b(errors?|fail(ed|ure)?|fatal|panic|exception|traceback|denied|refused|timed? ?out|not found|cannot|can't|unable)\b`)
	jobURL    = regexp.MustCompile(`/actions/runs/(\d+)/jobs/(\d+)`)
	runURL    = regexp.MustCompile(`^https://` + regexp.QuoteMeta(forgejo.Host) + `/([^/]+/[^/]+)/actions/runs/(\d+)(?:/jobs/(\d+))?`)
)

// logLines splits a log into lines with Forgejo's stamp and color codes removed.
func logLines(raw []byte) []string {
	text := strings.TrimRight(string(raw), "\r\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(ansi.ReplaceAllString(logStamp.ReplaceAllString(l, ""), ""), "\r ")
	}
	return lines
}

// errorLines picks what says why a step failed: all of a short one; of a long one, the
// lines that sound like errors, the lines right after them and its end, which is where
// a command that fails quietly says so. Skipped stretches show as one line.
func errorLines(lines []string) []string {
	if len(lines) <= shortStep {
		return lines
	}
	keep := make([]bool, len(lines))
	for i, l := range lines {
		if errorLine.MatchString(l) {
			for j := i; j <= i+afterMatch && j < len(lines); j++ {
				keep[j] = true
			}
		}
	}
	for i := len(lines) - failureTail; i < len(lines); i++ {
		keep[i] = true
	}
	var picked []int
	for i := range lines {
		if keep[i] {
			picked = append(picked, i)
		}
	}
	if len(picked) > failureLimit {
		// The end of the log is nearest the failure.
		picked = picked[len(picked)-failureLimit:]
	}
	var out []string
	next := 0
	for _, i := range picked {
		if i > next {
			out = append(out, fmt.Sprintf("... %d lines not shown", i-next))
		}
		out = append(out, lines[i])
		next = i + 1
	}
	return out
}

// jobAt finds the job a status or URL names by its place in its run. A job's URL says
// its place; the list's order is not promised.
func jobAt(jobs []forgejo.Job, index int) *forgejo.Job {
	for i := range jobs {
		if m := jobURL.FindStringSubmatch(jobs[i].HTMLURL); m != nil {
			if n, _ := strconv.Atoi(m[2]); n == index {
				return &jobs[i]
			}
		}
	}
	return nil
}

// Forgejo runs a job that calls a shared workflow (`uses:` in place of steps) as that
// workflow's own jobs, in the same run, and leaves the calling job a stand-in that runs
// nothing, so it never has a log. It names them in its needs as
// __namespace.<hash>.<job>; theirs name the caller's needs as __namespace..<job>.
const namespaced = "__namespace."

// calledJobs is the names of the jobs a calling job's shared workflow runs, none for
// any other job.
func calledJobs(j forgejo.Job) []string {
	var names []string
	for _, n := range j.Needs {
		rest, ok := strings.CutPrefix(n, namespaced)
		if hash, name, found := strings.Cut(rest, "."); ok && found && hash != "" {
			names = append(names, name)
		}
	}
	return names
}

// plainNeeds is a job's needs by the names its workflow gives them.
func plainNeeds(j forgejo.Job) []string {
	var names []string
	for _, n := range j.Needs {
		if rest, ok := strings.CutPrefix(n, namespaced); ok {
			_, n, _ = strings.Cut(rest, ".")
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}

// noLogReason says why j has no log, err being what Forgejo answered.
func noLogReason(j forgejo.Job, err error) string {
	if called := calledJobs(j); len(called) > 0 {
		return fmt.Sprintf("no log of its own: it calls a shared workflow, whose jobs %s ran its steps and hold its log", strings.Join(called, ", "))
	}
	// A skipped job's reason is its condition, which Forgejo's own answer is about.
	if len(j.Needs) > 0 && j.Status != "success" && j.Status != "skipped" {
		return fmt.Sprintf("never ran, so it has no log: it needs %s", strings.Join(plainNeeds(j), ", "))
	}
	return err.Error()
}

// withCalled is picked with each calling job followed by the jobs its shared workflow
// ran, which hold what it did, each job once.
func withCalled(picked, all []forgejo.Job) []forgejo.Job {
	var out []forgejo.Job
	add := func(j forgejo.Job) {
		if !slices.ContainsFunc(out, func(o forgejo.Job) bool { return o.ID == j.ID }) {
			out = append(out, j)
		}
	}
	for _, p := range picked {
		add(p)
		for _, name := range calledJobs(p) {
			for _, j := range all {
				if j.Name == name && j.ID != p.ID {
					add(j)
				}
			}
		}
	}
	return out
}

// runJobs is the jobs of the run numbered index.
func runJobs(c *forgejo.Client, repo string, index int) ([]forgejo.Job, error) {
	run, err := c.Run(repo, index)
	if err != nil {
		return nil, err
	}
	if run.ID == 0 {
		return nil, fmt.Errorf("%s has no run %d", repo, index)
	}
	return c.Jobs(repo, run.ID)
}

// writeFailures prints why each failing check failed, under its name. Reading a log is
// part of the report, so a failure to read one is said there and doesn't end it.
func writeFailures(c *forgejo.Client, repo string, statuses []forgejo.Status, w io.Writer) {
	wrote := false
	for _, s := range statuses {
		if s.Status == "pending" || s.Status == "success" || s.Status == "skipped" || s.Status == "warning" {
			continue
		}
		if !wrote {
			fmt.Fprintln(w, "\nFAILED CHECKS:")
			wrote = true
		}
		fmt.Fprintf(w, "  %s\n", s.Context)
		lines, err := failureLines(c, repo, s)
		if err != nil {
			fmt.Fprintf(w, "    reading its log failed: %v\n", err)
			continue
		}
		for _, l := range lines {
			fmt.Fprintf(w, "    %s\n", l)
		}
	}
}

// failureLines is what writeFailures prints for one status.
func failureLines(c *forgejo.Client, repo string, s forgejo.Status) ([]string, error) {
	m := jobURL.FindStringSubmatch(s.TargetURL)
	if m == nil {
		// Not an Actions job: all there is to read is what it reported.
		return []string{strings.TrimSpace(s.Description + " " + s.TargetURL)}, nil
	}
	run, _ := strconv.Atoi(m[1])
	index, _ := strconv.Atoi(m[2])
	jobs, err := runJobs(c, repo, run)
	if err != nil {
		return nil, err
	}
	listed := jobAt(jobs, index)
	if listed == nil {
		return nil, fmt.Errorf("run %d has no job %d", run, index)
	}
	job, err := c.Job(repo, listed.ID)
	if err != nil {
		return nil, err
	}
	var failed *forgejo.Step
	for i := range job.Steps {
		if job.Steps[i].Status == "failure" {
			failed = &job.Steps[i]
			break
		}
	}
	var raw []byte
	heading := "no step failed; the end of its log:"
	if failed != nil {
		heading = fmt.Sprintf("step %d, %s:", failed.Number, failed.Name)
		raw, err = c.StepLog(repo, job.ID, failed.Number)
	} else {
		raw, err = c.JobLog(repo, job.ID, 0)
	}
	if errors.Is(err, forgejo.ErrNoLog) {
		return []string{noLogReason(*job, err)}, nil
	}
	if err != nil {
		return nil, err
	}
	lines := logLines(raw)
	if len(lines) == 0 {
		return []string{heading, "(the step wrote nothing)"}, nil
	}
	return append([]string{heading}, errorLines(lines)...), nil
}

// LogTarget is what pull-request logs reads: a pull request's head, or a run, or one job of a run
// when Job is not negative.
type LogTarget struct {
	PR   Ref
	Repo string
	Run  int
	Job  int
}

// ParseLogTarget reads a run or job URL or a pull request from the front of args and
// returns it and how many arguments it used. The pull request is named as ParseRef names
// one, except that a bare owner/repo is on the home Forgejo, the only host whose runs these
// commands read; one named on GitHub is refused.
func ParseLogTarget(args []string) (LogTarget, int, error) {
	if len(args) > 0 {
		if m := runURL.FindStringSubmatch(args[0]); m != nil {
			t := LogTarget{Repo: m[1], Job: -1}
			t.Run, _ = strconv.Atoi(m[2])
			if m[3] != "" {
				t.Job, _ = strconv.Atoi(m[3])
			}
			return t, 1, nil
		}
	}
	ref, used, err := ParseRef(args)
	if err != nil {
		return LogTarget{}, 0, err
	}
	if !ref.onForgejo() && used == 2 && strings.Count(args[0], "/") == 1 {
		ref.Host = forgejo.Host
	}
	if !ref.onForgejo() {
		return LogTarget{}, 0, errors.New("pull-request reads runs on the home Forgejo; on GitHub, `gh run view <run> --log-failed`")
	}
	return LogTarget{PR: ref, Repo: ref.Repo, Job: -1}, used, nil
}

// LogOptions narrow what Logs reads. Step is one job's, negative for all of it.
type LogOptions struct {
	Job  string
	Step int
	// Attempt picks one run of each job, 1 being its first; 0 is its latest. A failed
	// attempt's log stays readable after a rerun passes.
	Attempt int
	Follow  bool
	Timeout time.Duration
}

// targetRuns is the run numbers t covers: a pull request's are those its head's checks
// name.
func targetRuns(c *forgejo.Client, t LogTarget) ([]int, error) {
	if t.Run != 0 {
		return []int{t.Run}, nil
	}
	pr, err := c.PR(t.Repo, t.PR.Number)
	if err != nil {
		return nil, err
	}
	statuses, err := c.Statuses(t.Repo, pr.Head.SHA)
	if err != nil {
		return nil, err
	}
	var runs []int
	for _, s := range statuses {
		if m := jobURL.FindStringSubmatch(s.TargetURL); m != nil {
			n, _ := strconv.Atoi(m[1])
			if !slices.Contains(runs, n) {
				runs = append(runs, n)
			}
		}
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("no run has reported on %s, the head of %s", short(pr.Head.SHA), t.PR)
	}
	slices.Sort(runs)
	return runs, nil
}

func listJobs(c *forgejo.Client, repo string, runs []int) ([]forgejo.Job, error) {
	var all []forgejo.Job
	for _, run := range runs {
		jobs, err := runJobs(c, repo, run)
		if err != nil {
			return nil, err
		}
		all = append(all, jobs...)
	}
	return all, nil
}

// chosen narrows jobs to what the caller named. With nothing named, a follow takes them
// all, and a read takes what's running or failed, or all of them when nothing is. A job
// that calls a shared workflow brings that workflow's jobs, unless one step is asked for.
func chosen(jobs []forgejo.Job, t LogTarget, opt LogOptions) ([]forgejo.Job, error) {
	picked, err := named(jobs, t, opt)
	if err != nil || opt.Step >= 0 {
		return picked, err
	}
	return withCalled(picked, jobs), nil
}

func named(jobs []forgejo.Job, t LogTarget, opt LogOptions) ([]forgejo.Job, error) {
	var out []forgejo.Job
	if t.Job >= 0 {
		if j := jobAt(jobs, t.Job); j != nil {
			return []forgejo.Job{*j}, nil
		}
		return nil, fmt.Errorf("run %d has no job %d", t.Run, t.Job)
	}
	if opt.Job != "" {
		var names []string
		for _, j := range jobs {
			names = append(names, j.Name)
			if j.Name == opt.Job {
				out = append(out, j)
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("no job named %q; there are: %s", opt.Job, strings.Join(names, ", "))
		}
		return out, nil
	}
	if opt.Follow {
		return jobs, nil
	}
	for _, j := range jobs {
		if j.Status == "running" || j.Status == "failure" {
			out = append(out, j)
		}
	}
	if len(out) == 0 {
		return jobs, nil
	}
	return out, nil
}

// Logs prints the target's job logs. With Follow it prints them as they grow and
// returns once they stop, with ErrNotGreen if a job didn't pass.
func Logs(t LogTarget, opt LogOptions, w io.Writer) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	return logs(c, t, opt, w)
}

func logs(c *forgejo.Client, t LogTarget, opt LogOptions, w io.Writer) error {
	runs, err := targetRuns(c, t)
	if err != nil {
		return err
	}
	if opt.Follow {
		return follow(c, t, runs, opt, w)
	}
	jobs, err := listJobs(c, t.Repo, runs)
	if err != nil {
		return err
	}
	picked, err := chosen(jobs, t, opt)
	if err != nil {
		return err
	}
	if opt.Step >= 0 && len(picked) != 1 {
		return fmt.Errorf("--step is one job's: name one of the %d", len(picked))
	}
	skips := newSkipReader(c)
	for _, j := range picked {
		fmt.Fprintf(w, "== %s (%s)\n", j.Name, j.Status)
		if j.Status == "skipped" {
			// Forgejo never started it, so there is no log to ask for.
			fmt.Fprintln(w, skips.reason(t.Repo, j, jobs))
			continue
		}
		var raw []byte
		switch {
		case opt.Attempt > 0:
			raw, err = c.AttemptLog(t.Repo, j.ID, opt.Attempt, opt.Step)
		case opt.Step >= 0:
			raw, err = c.StepLog(t.Repo, j.ID, opt.Step)
		default:
			raw, err = c.JobLog(t.Repo, j.ID, 0)
		}
		if errors.Is(err, forgejo.ErrNoLog) {
			fmt.Fprintln(w, noLogReason(j, err))
			continue
		}
		if err != nil {
			return err
		}
		for _, l := range logLines(raw) {
			fmt.Fprintln(w, l)
		}
	}
	return nil
}

// settled is whether every job in picked has stopped. A blocked job counts once
// something in its run failed: Forgejo leaves it blocked (markAbandoned).
func settled(picked, all []forgejo.Job) bool {
	stopped := false
	for _, j := range all {
		stopped = stopped || j.Status == "failure" || j.Status == "cancelled"
	}
	for _, j := range picked {
		switch j.Status {
		case "running", "waiting":
			return false
		case "blocked":
			if !stopped {
				return false
			}
		}
	}
	return true
}

// cursor is how far a job's log has been printed.
type cursor struct {
	task   int64
	offset int64
}

// nextLines is what the job's log has gained past at, whole lines only: a line still
// being written is read next time. A re-run is a new task with a new log.
func nextLines(c *forgejo.Client, repo string, j forgejo.Job, at *cursor) ([]string, error) {
	if j.TaskID != at.task {
		*at = cursor{task: j.TaskID}
	}
	raw, err := c.JobLog(repo, j.ID, at.offset)
	if errors.Is(err, forgejo.ErrNoLog) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	end := bytes.LastIndexByte(raw, '\n') + 1
	at.offset += int64(end)
	return logLines(raw[:end]), nil
}

func follow(c *forgejo.Client, t LogTarget, runs []int, opt LogOptions, w io.Writer) error {
	deadline := time.Now().Add(opt.Timeout)
	cursors := map[int64]*cursor{}
	for {
		all, err := listJobs(c, t.Repo, runs)
		if err != nil {
			return err
		}
		picked, err := chosen(all, t, opt)
		if err != nil {
			return err
		}
		// The list comes before the reads, so a job it calls finished has shown its last line.
		for _, j := range picked {
			if cursors[j.ID] == nil {
				cursors[j.ID] = &cursor{}
			}
			lines, err := nextLines(c, t.Repo, j, cursors[j.ID])
			if err != nil {
				return err
			}
			for _, l := range lines {
				if len(picked) > 1 {
					fmt.Fprintf(w, "[%s] ", j.Name)
				}
				fmt.Fprintln(w, l)
			}
		}
		if settled(picked, all) {
			return followVerdict(picked)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out after %dm with a job still running", int(opt.Timeout.Minutes()))
		}
		time.Sleep(followEvery)
	}
}

func followVerdict(picked []forgejo.Job) error {
	var bad []string
	for _, j := range picked {
		if j.Status != "success" && j.Status != "skipped" {
			bad = append(bad, j.Name+" "+j.Status)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: %s", ErrNotGreen, strings.Join(bad, ", "))
	}
	return nil
}
