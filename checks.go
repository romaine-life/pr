package pr

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// startedJob is how Forgejo describes a running job, hard-coded there like blockedJob.
const startedJob = "Has started running"

// backfillPRs is how many merged PRs a repo's timings start from.
const backfillPRs = 20

var (
	eventSuffix = regexp.MustCompile(` \([a-z_]+\)$`)
	statusTook  = regexp.MustCompile(` in (?:(\d+)h)?(?:(\d+)m)?(\d+)s$`)
)

func unix(stamp string) int64 {
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// checkName is a status's context without the event it ran for, so a check is one thing
// whichever event started it.
func checkName(context string) string { return eventSuffix.ReplaceAllString(context, "") }

// tookSeconds reads how long a job took from its status ("Successful in 1m11s"), the
// time Forgejo's own page shows.
func tookSeconds(description string) int64 {
	m := statusTook.FindStringSubmatch(description)
	if m == nil {
		return 0
	}
	var total int64
	for i, unit := range []int64{3600, 60, 1} {
		n, _ := strconv.ParseInt(m[i+1], 10, 64)
		total += n * unit
	}
	return total
}

func forgejoChecks(statuses []forgejo.Status) []records.Check {
	checks := make([]records.Check, 0, len(statuses))
	for _, s := range statuses {
		c := records.Check{Name: checkName(s.Context), URL: s.TargetURL}
		if strings.HasPrefix(c.URL, "/") {
			c.URL = "https://" + forgejo.Host + c.URL
		}
		switch s.Status {
		case "success":
			c.State, c.Took = records.CheckPassed, tookSeconds(s.Description)
		case "warning":
			c.State, c.Took = records.CheckWarning, tookSeconds(s.Description)
		case "skipped":
			c.State = records.CheckSkipped
		case abandoned:
			c.State = records.CheckNeverRan
		case "pending":
			c.State = records.CheckWaiting
			if s.Description == startedJob {
				c.State, c.Started = records.CheckRunning, unix(s.Created)
			}
		default:
			c.State, c.Took = records.CheckFailed, tookSeconds(s.Description)
		}
		checks = append(checks, c)
	}
	return checks
}

func githubChecks(runs []checkRun) []records.Check {
	checks := make([]records.Check, 0, len(runs))
	for _, r := range runs {
		c := records.Check{Name: r.Name, URL: r.URL}
		switch {
		case r.Status == "in_progress":
			c.State, c.Started = records.CheckRunning, unix(r.Started)
		case r.Status != "completed":
			c.State = records.CheckWaiting
		case r.Conclusion == "skipped":
			c.State = records.CheckSkipped
		default:
			c.State = records.CheckFailed
			if r.Conclusion == "success" {
				c.State = records.CheckPassed
			} else if r.Conclusion == "neutral" {
				c.State = records.CheckWarning
			}
			if took := unix(r.Completed) - unix(r.Started); r.Started != "" && r.Completed != "" && took >= 0 {
				c.Took = took
			}
		}
		checks = append(checks, c)
	}
	return checks
}

// releaseWait is how long after a merge its commit may show no run before the base is
// taken to run nothing on a push.
const releaseWait = 5 * time.Minute

// runSpan is when the runs the statuses name started, the first of them, and, once
// every one is over, when the last stopped. A commit can have several workflows' runs.
func runSpan(c *forgejo.Client, repo string, statuses []forgejo.Status) (started, stopped int64, err error) {
	seen := map[int]bool{}
	over := true
	for _, s := range statuses {
		m := statusRun.FindStringSubmatch(s.TargetURL)
		if m == nil {
			continue
		}
		index, _ := strconv.Atoi(m[1])
		if seen[index] {
			continue
		}
		seen[index] = true
		run, err := lookupRun(c, repo, index)
		if err != nil {
			return 0, 0, err
		}
		if t := unix(run.Started); t > 0 && (started == 0 || t < started) {
			started = t
		}
		switch run.Status {
		case "success", "failure", "cancelled", "skipped":
			stopped = max(stopped, unix(run.Stopped))
		default:
			over = false
		}
	}
	if !over {
		stopped = 0
	}
	return started, stopped, nil
}

// readStages reads the head's run and, for a merged PR, the release run on its merge
// commit. A failure leaves the stages unread rather than failing the PR's read.
func readStages(c *forgejo.Client, repo string, p *forgejo.PR, statuses []forgejo.Status) stages {
	var st stages
	st.ciStarted, st.ciFinished, _ = runSpan(c, repo, statuses)
	if !p.Merged || p.MergeCommitSHA == "" {
		return st
	}
	return mergeStages(c, repo, p.MergeCommitSHA, unix(p.MergedAt), st)
}

// mergeStages reads the release run on a merge commit, merged at a moment, into st: a
// merged PR's, or a commit handed over with no PR (AGT-55).
func mergeStages(c *forgejo.Client, repo, merge string, merged int64, st stages) stages {
	st.merge = merge
	released, _, err := headStatuses(c, repo, merge)
	if err != nil {
		st.release = records.CheckWaiting
		return st
	}
	pending, failing, _ := tally(released)
	switch {
	case len(released) == 0 && time.Since(time.Unix(merged, 0)) < releaseWait:
		st.release = records.CheckWaiting
	case len(released) == 0:
		return st
	case pending > 0:
		st.release = records.CheckRunning
	case failing > 0:
		st.release = records.CheckFailed
	default:
		st.release = records.CheckPassed
	}
	st.releaseStarted, st.released, _ = runSpan(c, repo, released)
	st.releaseRun = releaseRun(repo, released)
	if st.release == records.CheckRunning && st.releaseStarted == 0 {
		st.release = records.CheckWaiting
	}
	return st
}

// releaseRun is the page of the run on a merge commit that its release waits on: a
// failed one first, then one still going, else the first named.
func releaseRun(repo string, statuses []forgejo.Status) string {
	run, rank := 0, 3
	for _, s := range statuses {
		n := runNumber(s)
		if n == 0 {
			continue
		}
		pending, failing, _ := tally([]forgejo.Status{s})
		r := 2
		switch {
		case failing > 0:
			r = 0
		case pending > 0:
			r = 1
		}
		if r < rank {
			run, rank = n, r
		}
	}
	if run == 0 {
		return ""
	}
	return "https://" + forgejo.Host + "/" + repo + "/actions/runs/" + strconv.Itoa(run)
}

// RecentTimings measures a Forgejo repo's recently merged PRs, so "usual" reads real
// runs from the first PR a machine sees there rather than filling up as PRs land.
func RecentTimings(repo string) ([]records.Timing, error) {
	c, err := forgejo.New()
	if err != nil {
		return nil, err
	}
	closed, err := c.ClosedPRs(repo, backfillPRs)
	if err != nil {
		return nil, err
	}
	var times []records.Timing
	for _, p := range closed {
		if !p.Merged || p.Head.SHA == "" {
			continue
		}
		all, err := c.Statuses(repo, p.Head.SHA)
		if err != nil {
			return nil, err
		}
		statuses, _ := splitQueue(all)
		st := readStages(c, repo, &p, statuses)
		times = append(times, records.Finished(records.Note{Repo: repo, Number: p.Number, State: "merged", Head: p.Head.SHA,
			Checks: forgejoChecks(statuses), Opened: unix(p.Created), Merged: unix(p.MergedAt), Updated: unix(p.MergedAt),
			CIStarted: st.ciStarted, CIFinished: st.ciFinished, Release: st.release,
			ReleaseStarted: st.releaseStarted, Released: st.released})...)
	}
	return times, nil
}
