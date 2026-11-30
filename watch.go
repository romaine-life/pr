package pr

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// pollEvery is the wait between polls on GitHub, and on Forgejo the longest pause while
// no check is running; a variable so tests needn't wait.
var pollEvery = 30 * time.Second

// noCIGrace is how long a head may show no check, on a repo that runs CI, before the
// wait says none is coming.
const noCIGrace = 3 * time.Minute

// lateWorkflowGrace is how long the wait holds for a workflow run the repo's files say a
// push starts (expectedWorkflows). GitHub created nudge#34's pull_request runs four and a
// half minutes after the push, well after its scanners had reported.
const lateWorkflowGrace = 10 * time.Minute

var unsettled = []string{"queued", "in_progress", "waiting", "pending", "requested"}

// Watch's errors. A clean exit means CI ran on the head and passed, or the repo has
// no CI to run.
var (
	// ErrNotGreen is a head whose checks settled with some not passing. Ready refuses
	// on its own read of the checks, so it passes over this one.
	ErrNotGreen = errors.New("CI did not pass")
	// ErrNoCI is a head on a repo that runs CI where no check ever reported.
	ErrNoCI = errors.New("no CI reported")
)

// headChecks is one poll of the PR's head.
type headChecks struct {
	sha, title, url string
	total           int
	busy            bool
	counts          string   // for the progress line
	missing         []string // workflows expected on the head with no run yet
}

// ciSource is what the wait reads from a host.
type ciSource interface {
	poll() (headChecks, error)
	// expectsCI is whether a check should ever report on this head.
	expectsCI(sha string) (bool, error)
	// whyNoCI is the likeliest reason none did.
	whyNoCI(sha string) string
	// mark is called before a read; pause returns once something may have changed since.
	// busy says checks are running, so only news is worth waking for.
	mark() (uint64, error)
	pause(mark uint64, busy bool, deadline time.Time) error
}

// settle decides, poll by poll, when the wait is over. Settled is no check running, no
// expected workflow still to start (until lateWorkflowGrace), and the count held across
// two polls (late-registering checks; on Forgejo a pending
// status markAbandoned has written off is not running); no checks at all
// counts only on a repo that doesn't expect any, or stops as ErrNoCI after noCIGrace.
// A head that moves restarts the wait for it.
type settle struct {
	timeout  time.Duration
	deadline time.Time
	sha      string
	since    time.Time
	last     int
	expected *bool
}

func (s *settle) step(now time.Time, p headChecks, src ciSource) (done bool, err error) {
	if p.sha != s.sha {
		s.sha, s.since, s.last, s.expected = p.sha, now, -1, nil
	}
	switch {
	case p.busy, len(p.missing) > 0 && now.Sub(s.since) < lateWorkflowGrace:
		s.last = -1
	case p.total != s.last:
		s.last = p.total
	case p.total > 0:
		return true, nil
	default:
		if s.expected == nil {
			expected, err := src.expectsCI(p.sha)
			if err != nil {
				return true, err
			}
			s.expected = &expected
		}
		if !*s.expected {
			return true, nil
		}
		if waited := now.Sub(s.since); waited >= noCIGrace {
			return true, fmt.Errorf("%w on %s after %s, though this repo runs CI: %s", ErrNoCI, short(p.sha), waited.Round(time.Second), src.whyNoCI(p.sha))
		}
	}
	if !now.Before(s.deadline) {
		return true, fmt.Errorf("timed out after %dm: %d check(s) reported on %s, not settled", int(s.timeout.Minutes()), p.total, short(p.sha))
	}
	return false, nil
}

// verdict is the exit: why the wait stopped, else whether the final read is green.
func verdict(stopped error, ci ciResult) error {
	if stopped != nil {
		return stopped
	}
	if ci.Failing > 0 || ci.Pending > 0 {
		return fmt.Errorf("%w: %d failing, %d pending", ErrNotGreen, ci.Failing, ci.Pending)
	}
	return nil
}

// Watch waits for the PR's head to settle (settle), prints Status (the only watcher
// run on a PR, ending with the full read, not a count) and returns the verdict.
// Progress is one line per poll.
func Watch(ref Ref, localDir string, timeout time.Duration, w io.Writer) error {
	var src ciSource = &githubCI{ref: ref}
	if ref.onForgejo() {
		c, err := forgejo.New()
		if err != nil {
			return err
		}
		src = &forgejoCI{c: c, ref: ref}
	}
	s := settle{timeout: timeout, deadline: time.Now().Add(timeout)}
	var stopped error
	for {
		mark, err := src.mark()
		if err != nil {
			stopped = err
			break
		}
		p, err := src.poll()
		if err != nil {
			stopped = err
			break
		}
		if p.sha != s.sha {
			note(ref, "CI running", "head "+short(p.sha), p.title, p.url)
		}
		fmt.Fprintf(w, "%s %s head=%s checks=%d %s\n", time.Now().Format("15:04:05"), ref, short(p.sha), p.total, p.counts)
		done, err := s.step(time.Now(), p, src)
		if done {
			stopped = err
			break
		}
		if err := src.pause(mark, p.busy, s.deadline); err != nil {
			stopped = err
			break
		}
	}
	ci, err := read(ref, localDir, true, w)
	if err != nil {
		return err
	}
	if errors.Is(stopped, ErrNoCI) && ci.Open {
		note(ref, "CI failed", "no CI reported on "+short(s.sha), "", "")
	}
	return verdict(stopped, ci)
}

// githubCI is ciSource on GitHub. expected is expectedWorkflows for the head expectedFor.
type githubCI struct {
	ref         Ref
	expectedFor string
	expected    []string
}

func (g *githubCI) mark() (uint64, error) { return 0, nil }

// GitHub can't reach a home PC, so a wait on it has to keep asking.
func (g *githubCI) pause(uint64, bool, time.Time) error {
	time.Sleep(pollEvery)
	return nil
}

func (g *githubCI) poll() (headChecks, error) {
	var pr struct {
		HeadRefOid  string `json:"headRefOid"`
		BaseRefName string `json:"baseRefName"`
	}
	if err := ghJSON(&pr, "pr", "view", g.ref.n(), "--repo", g.ref.Repo, "--json", "headRefOid,baseRefName"); err != nil {
		return headChecks{}, err
	}
	sha, err := checkSHA(pr.HeadRefOid)
	if err != nil {
		return headChecks{}, err
	}
	if err := checkBranch(pr.BaseRefName); err != nil {
		return headChecks{}, err
	}
	if g.expectedFor != sha {
		if g.expected, err = expectedWorkflows(g.ref.Repo, sha, pr.BaseRefName); err != nil {
			return headChecks{}, err
		}
		g.expectedFor = sha
	}
	var page struct {
		TotalCount int        `json:"total_count"`
		CheckRuns  []checkRun `json:"check_runs"`
	}
	if err := ghJSON(&page, "api", fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=100", g.ref.Repo, sha)); err != nil {
		return headChecks{}, err
	}
	counts := map[string]int{}
	for _, r := range page.CheckRuns {
		counts[r.Status]++
	}
	var names, parts []string
	for s := range counts {
		names = append(names, s)
	}
	slices.Sort(names)
	busy := false
	for _, s := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", s, counts[s]))
		busy = busy || slices.Contains(unsettled, s)
	}
	// A run is created before its jobs' checks, so a queued run is busy too.
	var runs struct {
		WorkflowRuns []struct {
			Path   string `json:"path"`
			Status string `json:"status"`
		} `json:"workflow_runs"`
	}
	if err := ghJSON(&runs, "api", fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&per_page=100", g.ref.Repo, sha)); err != nil {
		return headChecks{}, err
	}
	started := map[string]bool{}
	for _, r := range runs.WorkflowRuns {
		path, _, _ := strings.Cut(r.Path, "@")
		started[path] = true
		busy = busy || slices.Contains(unsettled, r.Status)
	}
	var missing []string
	for _, w := range g.expected {
		if !started[w] {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		parts = append(parts, "awaiting "+strings.Join(missing, ", "))
	}
	return headChecks{sha: sha, total: page.TotalCount, busy: busy, counts: strings.Join(parts, " "), missing: missing}, nil
}

// expectsCI lists the repo's active workflows; GitHub's own dynamic ones (Dependabot)
// never run on a PR, and live outside .github/.
func (g *githubCI) expectsCI(string) (bool, error) {
	var list struct {
		Workflows []struct {
			Path  string `json:"path"`
			State string `json:"state"`
		} `json:"workflows"`
	}
	if err := ghJSON(&list, "api", "repos/"+g.ref.Repo+"/actions/workflows?per_page=100"); err != nil {
		return false, err
	}
	for _, w := range list.Workflows {
		if strings.HasPrefix(w.Path, ".github/") && w.State == "active" {
			return true, nil
		}
	}
	return false, nil
}

func (g *githubCI) whyNoCI(string) string {
	var pr struct {
		Mergeable   string `json:"mergeable"`
		BaseRefName string `json:"baseRefName"`
	}
	if ghJSON(&pr, "pr", "view", g.ref.n(), "--repo", g.ref.Repo, "--json", "mergeable,baseRefName") == nil && pr.Mergeable == "CONFLICTING" {
		return "the PR conflicts with " + pr.BaseRefName + ", and GitHub runs no pull_request workflow on a conflict"
	}
	return "a path filter may be why"
}
