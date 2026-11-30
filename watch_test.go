package pr

import (
	"bytes"
	"encoding/base64"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
	"forgejo.romaine.life/romaine-life/strip-store"
)

// fakeCI answers settle's questions and counts how often it was asked.
type fakeCI struct {
	expected bool
	err      error
	asked    int
}

func (f *fakeCI) poll() (headChecks, error)           { return headChecks{}, nil }
func (f *fakeCI) expectsCI(string) (bool, error)      { f.asked++; return f.expected, f.err }
func (f *fakeCI) whyNoCI(string) string               { return "a path filter may be why" }
func (f *fakeCI) mark() (uint64, error)               { return 0, nil }
func (f *fakeCI) pause(uint64, bool, time.Time) error { return nil }

// run feeds settle one poll per pollEvery and returns when it stopped.
func runSettle(t *testing.T, src ciSource, timeout time.Duration, polls func(i int) headChecks) (int, error) {
	t.Helper()
	start := time.Unix(1000, 0)
	s := settle{timeout: timeout, deadline: start.Add(timeout)}
	for i := range 1000 {
		if done, err := s.step(start.Add(time.Duration(i)*pollEvery), polls(i), src); done {
			return i, err
		}
	}
	t.Fatal("settle never stopped")
	return 0, nil
}

func steady(p headChecks) func(int) headChecks { return func(int) headChecks { return p } }

func TestARepoWithNoCISettlesCleanlyOnTheSecondPoll(t *testing.T) {
	i, err := runSettle(t, &fakeCI{expected: false}, 30*time.Minute, steady(headChecks{sha: "a"}))
	if err != nil || i != 1 {
		t.Fatalf("stopped at poll %d: %v", i, err)
	}
}

func TestNoChecksOnARepoThatRunsCIFailsAfterTheGrace(t *testing.T) {
	src := &fakeCI{expected: true}
	i, err := runSettle(t, src, 30*time.Minute, steady(headChecks{sha: "abcdefghij"}))
	if !errors.Is(err, ErrNoCI) {
		t.Fatalf("got %v", err)
	}
	if waited := time.Duration(i) * pollEvery; waited != noCIGrace {
		t.Fatalf("gave up after %s", waited)
	}
	if !strings.Contains(err.Error(), "path filter") || !strings.Contains(err.Error(), "abcdefg") {
		t.Fatalf("message says too little: %v", err)
	}
	if src.asked != 1 {
		t.Fatalf("asked %d times for one head", src.asked)
	}
}

func TestAShortTimeoutStillSaysItTimedOut(t *testing.T) {
	_, err := runSettle(t, &fakeCI{expected: true}, time.Minute, steady(headChecks{sha: "a"}))
	if err == nil || errors.Is(err, ErrNoCI) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("got %v", err)
	}
}

func TestChecksRunningAtTheDeadlineIsATimeout(t *testing.T) {
	_, err := runSettle(t, &fakeCI{}, 5*time.Minute, steady(headChecks{sha: "a", total: 2, busy: true}))
	if err == nil || !strings.Contains(err.Error(), "timed out after 5m") {
		t.Fatalf("got %v", err)
	}
}

func TestChecksHoldingAcrossTwoPollsSettleWithoutAskingAboutWorkflows(t *testing.T) {
	src := &fakeCI{err: errors.New("must not be read")}
	i, err := runSettle(t, src, 30*time.Minute, steady(headChecks{sha: "a", total: 3}))
	if err != nil || i != 1 || src.asked != 0 {
		t.Fatalf("poll %d, %v, asked %d", i, err, src.asked)
	}
}

func TestALateCheckEndsTheNoCIWait(t *testing.T) {
	i, err := runSettle(t, &fakeCI{expected: true}, 30*time.Minute, func(i int) headChecks {
		if i < 4 {
			return headChecks{sha: "a"}
		}
		return headChecks{sha: "a", total: 1}
	})
	if err != nil || i != 5 {
		t.Fatalf("stopped at poll %d: %v", i, err)
	}
}

func TestANewHeadRestartsTheGrace(t *testing.T) {
	src := &fakeCI{expected: true}
	i, err := runSettle(t, src, 30*time.Minute, func(i int) headChecks {
		if i < 5 {
			return headChecks{sha: "old"}
		}
		return headChecks{sha: "new"}
	})
	if !errors.Is(err, ErrNoCI) {
		t.Fatalf("got %v", err)
	}
	if waited := time.Duration(i-5) * pollEvery; waited != noCIGrace {
		t.Fatalf("the new head waited %s", waited)
	}
	if src.asked != 2 {
		t.Fatalf("asked %d times for two heads", src.asked)
	}
}

// A poll sees an abandoned job as not busy, so it needs the same two polls as any other
// settling. That is the gap for a job Forgejo was only slow to unblock.
func TestAJobUnblockedBetweenPollsKeepsTheWaitGoing(t *testing.T) {
	i, err := runSettle(t, &fakeCI{}, 30*time.Minute, func(i int) headChecks {
		return headChecks{sha: "a", total: 3, busy: i >= 1 && i < 4}
	})
	if err != nil || i != 5 {
		t.Fatalf("stopped at poll %d: %v", i, err)
	}
}

func TestAFailedWorkflowReadStopsTheWait(t *testing.T) {
	boom := errors.New("gh is down")
	if _, err := runSettle(t, &fakeCI{err: boom}, 30*time.Minute, steady(headChecks{sha: "a"})); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestVerdict(t *testing.T) {
	stopped := errors.New("timed out")
	for _, tc := range []struct {
		stopped error
		ci      ciResult
		want    error
	}{
		{nil, ciResult{}, nil},
		{nil, ciResult{Failing: 1}, ErrNotGreen},
		{nil, ciResult{Pending: 1}, ErrNotGreen},
		{stopped, ciResult{}, stopped},
		{stopped, ciResult{Failing: 1}, stopped},
		{ErrNoCI, ciResult{}, ErrNoCI},
	} {
		if err := verdict(tc.stopped, tc.ci); !errors.Is(err, tc.want) {
			t.Errorf("%v %+v: got %v", tc.stopped, tc.ci, err)
		}
	}
}

func TestGitHubCountsOnlyActiveWorkflowsItsOwnRepoHolds(t *testing.T) {
	defer func(old func(...string) ([]byte, error)) { run = old }(run)
	for body, want := range map[string]bool{
		`{"workflows":[]}`: false,
		`{"workflows":[{"path":"dynamic/dependabot/dependabot-updates","state":"active"}]}`: false,
		`{"workflows":[{"path":".github/workflows/ci.yml","state":"disabled_manually"}]}`:   false,
		`{"workflows":[{"path":".github/workflows/ci.yml","state":"active"}]}`:              true,
	} {
		run = func(...string) ([]byte, error) { return []byte(body), nil }
		if got, err := (&githubCI{ref: Ref{Repo: "o/r", Number: 1}}).expectsCI("sha"); err != nil || got != want {
			t.Errorf("%s: got %t %v", body, got, err)
		}
	}
}

func TestGitHubNamesAConflictAsTheReasonNoCIRan(t *testing.T) {
	defer func(old func(...string) ([]byte, error)) { run = old }(run)
	g := &githubCI{ref: Ref{Repo: "o/r", Number: 1}}
	run = func(...string) ([]byte, error) {
		return []byte(`{"mergeable":"CONFLICTING","baseRefName":"main"}`), nil
	}
	if why := g.whyNoCI("sha"); !strings.Contains(why, "conflicts with main") {
		t.Errorf("got %q", why)
	}
	run = func(...string) ([]byte, error) { return []byte(`{"mergeable":"UNKNOWN","baseRefName":"main"}`), nil }
	if why := g.whyNoCI("sha"); !strings.Contains(why, "path filter") {
		t.Errorf("got %q", why)
	}
}

func TestAWIPPRIsNotReadAsAConflict(t *testing.T) {
	wip := &forgejo.PR{Title: "WIP: x", Draft: true} // Forgejo: mergeable=false for every WIP PR
	if conflicted(wip) {
		t.Error("a WIP PR read as a conflict")
	}
	if !strings.HasPrefix(mergeable(wip), "unknown") {
		t.Errorf("got %q", mergeable(wip))
	}
	if !conflicted(&forgejo.PR{Title: "x"}) {
		t.Error("a real conflict was missed")
	}
	if conflicted(&forgejo.PR{Title: "x", Mergeable: true}) || mergeable(&forgejo.PR{Title: "x", Mergeable: true}) != "true" {
		t.Error("a mergeable PR read as a conflict")
	}
}

func TestReadyBlockDoesNotCallNoChecksAPass(t *testing.T) {
	var none, green, red bytes.Buffer
	readyBlock(&none, "main", "0", "b", "", 0, 0, 0, 0, 0, 0, readyLines{})
	readyBlock(&green, "main", "0", "b", "", 2, 0, 0, 0, 0, 0, readyLines{})
	readyBlock(&red, "main", "0", "b", "", 2, 1, 0, 0, 0, 0, readyLines{})
	if !strings.Contains(none.String(), "all CI passes: n/a") {
		t.Error(none.String())
	}
	if !strings.Contains(green.String(), "all CI passes: true") {
		t.Error(green.String())
	}
	if !strings.Contains(red.String(), "all CI passes: false") {
		t.Error(red.String())
	}
}

func useOwner(t *testing.T) *stripstore.Server {
	t.Helper()
	store, err := stripstore.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	server := stripstore.NewServer(store)
	records.UseLocal(server)
	t.Cleanup(func() {
		records.UseLocal(nil)
		store.Close()
	})
	return server
}

func TestAForgejoWaitWakesOnTheEventNotOnAClock(t *testing.T) {
	server := useOwner(t)
	server.Listening = func() bool { return true }
	f := &forgejoCI{ref: Ref{Repo: "o/r", Number: 1, Host: forgejo.Host}}
	mark, err := f.mark()
	if err != nil {
		t.Fatal(err)
	}
	woke := make(chan error, 1)
	go func() { woke <- f.pause(mark, true, time.Now().Add(time.Hour)) }()
	select {
	case <-woke:
		t.Fatal("a running check's wait ended with nothing having happened")
	case <-time.After(50 * time.Millisecond):
	}
	server.Bump("o/r")
	select {
	case err := <-woke:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the event didn't end the wait")
	}
}

func TestAnEventBetweenTheReadAndTheWaitIsNotMissed(t *testing.T) {
	server := useOwner(t)
	server.Listening = func() bool { return true }
	f := &forgejoCI{ref: Ref{Repo: "o/r", Number: 1, Host: forgejo.Host}}
	mark, _ := f.mark()
	server.Bump("o/r")
	woke := make(chan error, 1)
	go func() { woke <- f.pause(mark, true, time.Now().Add(time.Hour)) }()
	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("waited for an event that had already come")
	}
}

func TestAForgejoWaitSaysWhenNothingIsListening(t *testing.T) {
	useOwner(t)
	f := &forgejoCI{ref: Ref{Repo: "o/r", Number: 1, Host: forgejo.Host}}
	if _, err := f.mark(); err == nil || !strings.Contains(err.Error(), "ntfy") {
		t.Fatal(err)
	}
}

// nudge#34: the scanners reported and held, and the repo's own pull_request runs were
// created minutes later.
func TestAnExpectedWorkflowWithNoRunYetKeepsTheWaitGoing(t *testing.T) {
	i, err := runSettle(t, &fakeCI{}, 30*time.Minute, func(i int) headChecks {
		switch {
		case i < 9:
			return headChecks{sha: "a", total: 8, missing: []string{".github/workflows/ci.yaml"}}
		case i < 12:
			return headChecks{sha: "a", total: 20, busy: true}
		}
		return headChecks{sha: "a", total: 20}
	})
	if err != nil || i != 13 {
		t.Fatalf("stopped at poll %d: %v", i, err)
	}
}

func TestAnExpectedWorkflowThatNeverStartsStopsHoldingAfterTheGrace(t *testing.T) {
	i, err := runSettle(t, &fakeCI{}, 30*time.Minute, steady(headChecks{sha: "a", total: 8, missing: []string{".github/workflows/ci.yaml"}}))
	if err != nil || time.Duration(i-1)*pollEvery != lateWorkflowGrace {
		t.Fatalf("stopped at poll %d: %v", i, err)
	}
}

func TestGitHubPollNamesTheWorkflowsStillToStart(t *testing.T) {
	isolate(t)
	ci := base64.StdEncoding.EncodeToString([]byte("on:\n  pull_request:\n  push:\n    branches: [main]\n"))
	release := base64.StdEncoding.EncodeToString([]byte("on:\n  push:\n    branches: [main]\n"))
	runs := map[string]any{"workflow_runs": []map[string]any{
		{"path": "dynamic/github-code-scanning/codeql", "status": "completed"},
	}}
	calls := fakeGH(t, map[string]string{
		"pr view":                         `{"headRefOid":"4664676b9028389ea0670c1ad73f32eb25e0db72","baseRefName":"main"}`,
		"check-runs":                      js(map[string]any{"total_count": 8, "check_runs": []map[string]any{{"status": "completed"}}}),
		"actions/workflows":               `{"workflows":[{"path":".github/workflows/ci.yaml","state":"active"},{"path":".github/workflows/release.yaml","state":"active"}]}`,
		"contents/.github/workflows/ci":   ci,
		"contents/.github/workflows/rele": release,
		"actions/runs?head_sha=":          js(runs),
	})
	g := &githubCI{ref: Ref{Repo: "o/r", Number: 34}}
	p, err := g.poll()
	if err != nil {
		t.Fatal(err)
	}
	if p.busy || !slices.Equal(p.missing, []string{".github/workflows/ci.yaml"}) || !strings.Contains(p.counts, "awaiting .github/workflows/ci.yaml") {
		t.Fatalf("%+v", p)
	}
	runs["workflow_runs"] = append(runs["workflow_runs"].([]map[string]any), map[string]any{"path": ".github/workflows/ci.yaml", "status": "queued"})
	fakeGH(t, map[string]string{
		"pr view":                `{"headRefOid":"4664676b9028389ea0670c1ad73f32eb25e0db72","baseRefName":"main"}`,
		"check-runs":             js(map[string]any{"total_count": 8, "check_runs": []map[string]any{{"status": "completed"}}}),
		"actions/runs?head_sha=": js(runs),
	})
	if p, err = g.poll(); err != nil || !p.busy || len(p.missing) != 0 {
		t.Fatalf("a queued run with no checks yet: %+v %v", p, err)
	}
	if n := strings.Count(strings.Join(*calls, "\n"), "actions/workflows"); n != 1 {
		t.Fatalf("read the workflows %d times for one head", n)
	}
}

func TestRunsOnPR(t *testing.T) {
	for _, tc := range []struct {
		name, on string
		want     bool
	}{
		{"bare", "on:\n  pull_request:\n  push:\n    branches: [main]\n", true},
		{"scalar", "on: pull_request\n", true},
		{"flow list", "on: [push, pull_request]\n", true},
		{"quoted key", "\"on\":\n  - push\n  - pull_request_target\n", true},
		{"push only", "on:\n  push:\n    branches: [main]\n  workflow_dispatch:\n", false},
		{"commented out", "on:\n  push:\n  # pull_request:\n", false},
		{"comment beside", "on:\n  # Unfiltered on purpose\n  pull_request: # all PRs\n  workflow_dispatch:\n    inputs:\n      x:\n        description: >\n          free text\n", true},
		{"branch matches", "on:\n  pull_request:\n    branches:\n      - main\n", true},
		{"branch glob", "on:\n  pull_request:\n    branches: ['release/**', 'ma*']\n", true},
		{"other branch", "on:\n  pull_request:\n    branches: [develop]\n", false},
		{"branch ignored", "on:\n  pull_request:\n    branches-ignore: [main]\n", false},
		{"negated glob", "on:\n  pull_request:\n    branches: ['!dev', main]\n", false},
		{"types include synchronize", "on:\n  pull_request:\n    types: [opened, synchronize]\n", true},
		{"types only closed", "on:\n  pull_request:\n    types: [closed]\n", false},
		{"path filter", "on:\n  pull_request:\n    paths: ['**.go']\n", false},
		{"flow mapping", "on:\n  pull_request: {branches: [main]}\n", false},
		{"no on", "name: x\njobs:\n  a:\n", false},
	} {
		if got := runsOnPR(tc.on, "main"); got != tc.want {
			t.Errorf("%s: got %t", tc.name, got)
		}
	}
}
