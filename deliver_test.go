package pr

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/cluster"
	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// forge is Forgejo as a delivery sees it, changed by each test as Forgejo would change.
type forge struct {
	releases   map[string][]forgejo.Release
	tags       map[string][]forgejo.Tag // newest first
	history    map[string][]string      // a ref's commits
	files      map[string]string        // repo@ref:path
	repos      []string
	topics     map[string][]string // repo: its topics on Forgejo
	runs       map[string][]forgejo.WorkflowRun
	prs        map[string]*forgejo.PR       // repo head
	numbered   map[string]*forgejo.PR       // repo#number
	comments   map[string][]forgejo.Comment // repo#number, oldest first
	statuses   map[string][]forgejo.Status
	outdated   map[string]bool // repo: main refuses an outdated branch
	behind     map[string]int  // head sha
	updated    []string
	dispatched []string
	onUpdate   func() error    // what Forgejo does on an update: nil, it succeeds
	gone       map[string]bool // repos Forgejo has none of
	actionRuns map[int]forgejo.Run
	suiteRuns  map[int]forgejo.Run // pipeline-templates' own runs: a landing's batch runs
	reran      []int64
	cancelled  []int64
	jobs       map[int64][]forgejo.Job // by run id
	logs       map[int64]string        // by job id
}

func (f *forge) Releases(repo string) ([]forgejo.Release, error) { return f.releases[repo], nil }
func (f *forge) Tags(repo string) ([]forgejo.Tag, error)         { return f.tags[repo], nil }
func (f *forge) Contains(repo, ref, sha string) (bool, error) {
	for _, c := range f.history[repo+"@"+ref] {
		if c == sha {
			return true, nil
		}
	}
	return false, nil
}

// After reads a ref's history as a line, each commit made on the next.
func (f *forge) After(repo, ref, sha string) ([]forgejo.Commit, error) {
	line := f.history[repo+"@"+ref]
	var out []forgejo.Commit
	for i, c := range line {
		if c == sha {
			break
		}
		commit := forgejo.Commit{SHA: c}
		if i+1 < len(line) {
			commit.Parents = []forgejo.Commit{{SHA: line[i+1]}}
		}
		out = append(out, commit)
	}
	return out, nil
}
func (f *forge) File(repo, ref, path string) ([]byte, error) {
	data, ok := f.files[repo+"@"+ref+":"+path]
	if !ok {
		return nil, forgejo.ErrNotFound
	}
	return []byte(data), nil
}

// ReleaseFile reads a release's files from files, at ref "release/<tag>".
func (f *forge) ReleaseFile(repo, tag, name string) ([]byte, error) {
	return f.File(repo, "release/"+tag, name)
}
func (f *forge) Workflows(repo, ref string) ([]string, error) {
	var out []string
	for key := range f.files {
		if name, ok := strings.CutPrefix(key, repo+"@"+ref+":.forgejo/workflows/"); ok {
			out = append(out, name)
		}
	}
	return out, nil
}
func (f *forge) Repos(string) ([]forgejo.Repo, error) {
	var out []forgejo.Repo
	for _, r := range f.repos {
		out = append(out, forgejo.Repo{FullName: r, Topics: f.topics[r]})
	}
	return out, nil
}
func (f *forge) Topics(repo string) ([]string, error) {
	if f.gone[repo] {
		return nil, forgejo.ErrNotFound
	}
	return f.topics[repo], nil
}
func (f *forge) DefaultBranch(repo string) (string, error) {
	if f.gone[repo] {
		return "", forgejo.ErrNotFound
	}
	return "main", nil
}
func (f *forge) Dispatch(repo, workflow, ref string) error {
	f.dispatched = append(f.dispatched, repo+" "+workflow+" "+ref)
	return nil
}
func (f *forge) Runs(repo, workflow string, _ time.Time) ([]forgejo.WorkflowRun, error) {
	return f.runs[repo+" "+workflow], nil
}
func (f *forge) Run(repo string, index int) (forgejo.Run, error) {
	if repo == suitesRepo {
		return f.suiteRuns[index], nil
	}
	return f.actionRuns[index], nil
}

// CommitRuns lists the runs of actionRuns on sha, newest first, as Forgejo's runs list
// does, numbered by their key there.
func (f *forge) CommitRuns(_, sha string) ([]forgejo.Run, error) {
	var out []forgejo.Run
	for number, r := range f.actionRuns {
		if r.CommitSHA == sha {
			r.Index = number
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b forgejo.Run) int { return b.Index - a.Index })
	return out, nil
}
func (f *forge) Rerun(_ string, id int64) error {
	f.reran = append(f.reran, id)
	return nil
}
func (f *forge) Cancel(_ string, id int64) error {
	f.cancelled = append(f.cancelled, id)
	return nil
}
func (f *forge) PRByHead(repo, head string) (*forgejo.PR, error) { return f.prs[repo+" "+head], nil }
func (f *forge) Comments(repo string, n int) ([]forgejo.Comment, error) {
	return f.comments[fmt.Sprintf("%s#%d", repo, n)], nil
}
func (f *forge) PR(repo string, n int) (*forgejo.PR, error) {
	if p, ok := f.numbered[fmt.Sprintf("%s#%d", repo, n)]; ok {
		return p, nil
	}
	return nil, forgejo.ErrNotFound
}
func (f *forge) Statuses(_, sha string) ([]forgejo.Status, error) { return f.statuses[sha], nil }
func (f *forge) BlocksOutdated(repo, _ string) (bool, error)      { return f.outdated[repo], nil }
func (f *forge) Behind(_, _, head string) (int, error)            { return f.behind[head], nil }
func (f *forge) UpdateBranch(repo string, n int) error {
	f.updated = append(f.updated, fmt.Sprintf("%s#%d", repo, n))
	if f.onUpdate != nil {
		return f.onUpdate()
	}
	return nil
}

const merged = 1_800_000_000

func at(seconds int64) string { return time.Unix(merged+seconds, 0).Format(time.RFC3339) }

type delivery struct {
	t         *testing.T
	f         *forge
	n         records.Note
	d         records.Delivery
	now       int64
	installed map[string]Install
	usual     int64
	problem   string
	times     []records.Timing
	cluster   func() ([]cluster.App, error) // nil: no cluster to wait for
	reports   map[string][]ApplyReport      // appliers' reports, by "<source> <repo>"; nil: no applier to wait for
	reportErr error                         // why the appliers' reports can't be read
}

func newDelivery(t *testing.T, repo string) *delivery {
	return &delivery{t: t, f: &forge{releases: map[string][]forgejo.Release{}, tags: map[string][]forgejo.Tag{}, history: map[string][]string{}, files: map[string]string{},
		runs: map[string][]forgejo.WorkflowRun{}, prs: map[string]*forgejo.PR{}, statuses: map[string][]forgejo.Status{},
		outdated: map[string]bool{}, behind: map[string]int{}, actionRuns: map[int]forgejo.Run{}, jobs: map[int64][]forgejo.Job{}}, now: merged + 10, installed: map[string]Install{},
		n: records.Note{Host: forgejo.Host, Repo: repo, Number: 7, URL: "https://pr/7", State: "merged", Merge: "m1", Merged: merged}}
}

func (x *delivery) look() {
	x.t.Helper()
	l := Look{Forge: x.f, Installed: func() (map[string]Install, error) { return x.installed, nil },
		Usual: func(string, string) int64 { return x.usual }, Now: func() time.Time { return time.Unix(x.now, 0) }, Cluster: x.cluster}
	if x.reports != nil {
		l.Reports = func(source, repo string, since int64) ([]ApplyReport, error) {
			if since != x.n.Merged {
				x.t.Fatalf("%s's reports read from %d, not the merge", source, since)
			}
			return x.reports[source+" "+repo], x.reportErr
		}
	}
	var err error
	var times []records.Timing
	x.d, x.problem, times, err = l.Advance(x.n, x.d)
	if err != nil {
		x.t.Fatal(err)
	}
	noLeaks(x.t, x.problem)
	x.times = append(x.times, times...)
}

// post is the delivered post, with no usual times known.
func (x *delivery) post() string {
	post := x.d.Post(x.n, func(string, string) int64 { return 0 }, time.Unix(x.now, 0))
	noLeaks(x.t, post)
	return post
}

func (x *delivery) release(repo, tag, commit string, seconds int64, draft bool) {
	x.f.releases[repo] = append([]forgejo.Release{{Tag: tag, Commit: commit, Draft: draft, Created: at(seconds)}}, x.f.releases[repo]...)
}

func TestAReleaseThatSelfStartsIsWaitedForThenInstalled(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.n.Release = records.CheckRunning
	x.look()
	if x.d.Done || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q", x.d, x.f.dispatched)
	}
	if got := x.d.Doing(func(string, string) int64 { return 120 }); got != "releasing tool · usually 2m" {
		t.Fatal(got)
	}
	x.release("o/tool", "v1.0.4", "m2", 30, false)
	x.f.history["o/tool@m2"] = []string{"m2", "m1"}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.3"}
	x.now += 60
	x.look()
	if x.d.Done || x.d.Targets[0].Tag != "v1.0.4" || x.d.Doing(func(string, string) int64 { return 0 }) != "installing tool v1.0.4" {
		t.Fatalf("%+v", x.d)
	}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.4"}
	x.now += 20
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	if got := x.post(); !strings.Contains(got, "| install tool |") {
		t.Fatal(got)
	}
	if len(x.times) != 2 || x.times[0].Name != records.StageRelease || x.times[0].Seconds != 70 || x.times[1].Name != records.StageInstall || x.times[1].Seconds != 20 {
		t.Fatalf("%+v", x.times)
	}
}

// A delivery keeps each step it finished, its release's page and the work package the
// PR's description links, which the delivered post lists (ATC-155).
func TestADeliveryKeepsItsStepsReleasePageAndWorkPackage(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.f.numbered = map[string]*forgejo.PR{"o/tool#7": {Body: "Fixes it.\n\nhttps://openproject.home.romaine.life/wp/ATC-153\n"}}
	x.n.Release = records.CheckRunning
	x.look()
	x.f.releases["o/tool"] = []forgejo.Release{{Tag: "v1.0.4", Commit: "m2", Created: at(30), HTMLURL: "https://forgejo/o/tool/releases/tag/v1.0.4"}}
	x.f.history["o/tool@m2"] = []string{"m2", "m1"}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.3"}
	x.now += 60
	x.look()
	released := x.now
	if x.d.Ticket != "" {
		t.Fatalf("the work package was read before the delivery was done: %q", x.d.Ticket)
	}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.4"}
	x.now += 20
	x.look()
	target := x.d.Targets[0]
	want := []records.StepDone{{Stage: records.StageRelease, At: released, Took: 70}, {Stage: records.StageInstall, At: x.now, Took: 20}}
	if !x.d.Done || !slices.Equal(target.Steps, want) {
		t.Fatalf("steps %+v, want %+v", target.Steps, want)
	}
	if target.ReleaseURL != "https://forgejo/o/tool/releases/tag/v1.0.4" || x.d.Ticket != "https://openproject.home.romaine.life/wp/ATC-153" {
		t.Fatalf("%+v", x.d)
	}
}

func TestAHandRunReleaseIsStartedOnce(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.f.files["o/lib@main:.forgejo/workflows/release.yml"] = "name: Release\non:\n  workflow_dispatch:\n  push:\n    branches: [main]\n    paths: [go.mod]\n\njobs:\n  x: {}\n"
	x.look()
	x.look()
	if strings.Join(x.f.dispatched, "|") != "o/lib release.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
	x.f.runs["o/lib release.yml"] = []forgejo.WorkflowRun{{Status: "failure", HTMLURL: "https://run/3"}}
	x.look()
	if x.problem != "" || strings.Join(x.f.dispatched, "|") != "o/lib release.yml main|o/lib release.yml main" {
		t.Fatalf("a first failure is started again, unheard: %q %q", x.problem, x.f.dispatched)
	}
	x.look()
	if x.problem != "" || len(x.f.dispatched) != 2 {
		t.Fatalf("the failed run isn't the new one's: %q %q", x.problem, x.f.dispatched)
	}
	x.f.runs["o/lib release.yml"] = []forgejo.WorkflowRun{{Status: "failure", HTMLURL: "https://run/4"}, {Status: "failure", HTMLURL: "https://run/3"}}
	x.look()
	if !(strings.Contains(x.problem, "**Run failed twice**") && strings.Contains(x.problem, "| run | lib release.yml, started by strip-owner |") && strings.Contains(x.problem, "[first run](https://run/3), [second run](https://run/4)")) || len(x.f.dispatched) != 2 {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
}

func TestACancelledRunIsToldNotStartedAgain(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.f.files["o/lib@main:.forgejo/workflows/release.yml"] = "name: Release\non:\n  workflow_dispatch:\n\njobs:\n  x: {}\n"
	x.look()
	x.f.runs["o/lib release.yml"] = []forgejo.WorkflowRun{{Status: "cancelled", HTMLURL: "https://run/5"}}
	x.look()
	if !(strings.Contains(x.problem, "**Run cancelled**") && strings.Contains(x.problem, "| cancelled | [run](https://run/5) |")) || len(x.f.dispatched) != 1 {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
}

// mgba releases only a new upstream build: its release run passes and makes no release
// for a change to the repo, and the delivery ends there (AGT-20).
func TestAReleaseRunThatPassesWithoutReleasingDeliversTheMerge(t *testing.T) {
	x := newDelivery(t, "o/mgba")
	x.f.files["o/mgba@main:.forgejo/workflows/release.yml"] = "name: Release\non:\n  workflow_dispatch:\n\njobs:\n  x: {}\n"
	x.release("o/mgba", "b9179", "old", -5000, false)
	x.installed["o/mgba"] = Install{Tool: "mgba", Repo: "o/mgba", Tag: "b9179"}
	x.look()
	x.f.runs["o/mgba release.yml"] = []forgejo.WorkflowRun{{Status: "running", HTMLURL: "https://run/8"}}
	x.now += 300
	x.look()
	if x.d.Done {
		t.Fatalf("a running release is waited for: %+v", x.d)
	}
	x.f.runs["o/mgba release.yml"] = []forgejo.WorkflowRun{{Status: "success", HTMLURL: "https://run/8"}}
	x.now += 300
	x.look()
	if !x.d.Done || x.problem != "" || len(x.f.dispatched) != 1 || len(x.times) != 0 {
		t.Fatalf("%+v %q %q %+v", x.d, x.problem, x.f.dispatched, x.times)
	}
	if got := x.post(); !strings.Contains(got, "| release | mgba: none ([run](https://run/8)) |") {
		t.Fatal(got)
	}
}

func TestAReleaseWorkflowThatRunsOnEveryPushIsNotStarted(t *testing.T) {
	x := newDelivery(t, "o/app")
	x.f.files["o/app@main:.forgejo/workflows/release.yml"] = "on:\n  push:\n    branches: [main]\n  workflow_dispatch:\njobs: {}\n"
	x.release("o/app", "v0.1.1", "old", -500, false)
	x.n.Release = records.CheckRunning
	x.look()
	if len(x.f.dispatched) != 0 || x.d.Done {
		t.Fatalf("%q %+v", x.f.dispatched, x.d)
	}
}

func TestARepoThatReleasesNothingIsDeliveredAtTheMerge(t *testing.T) {
	x := newDelivery(t, "o/docs")
	x.look()
	if !x.d.Done || x.problem != "" || !strings.Contains(x.post(), ": none |") {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// A release made by hand once (openbao's first on Forgejo) doesn't make a repo one that
// releases: its merge is delivered when the runs on it pass (AHT-71).
func TestARepoWhoseMergeRunsPassWithoutAReleaseIsDeliveredThen(t *testing.T) {
	x := newDelivery(t, "o/vault")
	x.release("o/vault", "v0.1.0", "old", -900, false)
	x.f.files["o/vault@main:.forgejo/workflows/ci.yml"] = "on:\n  push:\n    branches: [main]\n  pull_request:\njobs: {}\n"
	x.n.Release = records.CheckRunning
	x.look()
	if x.d.Done {
		t.Fatalf("delivered while its merge run still runs: %+v", x.d)
	}
	x.n.Release = records.CheckPassed
	x.f.statuses["m1"] = []forgejo.Status{runStatus("ci / test (push)", "success", 40)}
	x.look()
	if !x.d.Done || x.problem != "" || len(x.f.dispatched) != 0 || !strings.Contains(x.post(), ": none |") {
		t.Fatalf("%+v %q %q", x.d, x.problem, x.f.dispatched)
	}
}

// With no run on its merge commit, a repo whose push runs only a workflow that can't be
// started again waits; one where a push runs nothing is delivered.
func TestAMergeWithNoRunIsDeliveredOnlyWhereNothingRunsOnAPush(t *testing.T) {
	x := newDelivery(t, "o/app")
	x.release("o/app", "v0.1.0", "old", -900, false)
	x.f.files["o/app@main:.forgejo/workflows/ci.yml"] = "on:\n  push:\n    branches: [main]\njobs: {}\n"
	x.look()
	if x.d.Done || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q", x.d, x.f.dispatched)
	}
	y := newDelivery(t, "o/notes")
	y.release("o/notes", "v0.1.0", "old", -900, false)
	y.f.files["o/notes@main:.forgejo/workflows/nightly.yml"] = "on:\n  schedule:\n    - cron: '0 11 * * *'\njobs: {}\n"
	y.look()
	if !y.d.Done || y.problem != "" {
		t.Fatalf("%+v %q", y.d, y.problem)
	}
}

func TestADownstreamRepoIsBumpedReleasedAndInstalled(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n\ngo 1.26\n"
	x.f.repos = []string{"o/lib", "o/picker", "o/other", "o/old"}
	x.f.files["o/picker@main:.forgejo/workflows/dispatch.yml"] = "jobs:\n  update:\n    with:\n      go-mod-path: frontend\n      modules: example.com/o/fzt example.com/o/lib\n"
	x.f.files["o/other@main:.forgejo/workflows/dispatch.yml"] = "      modules: example.com/o/lib-extra\n"
	x.f.files["o/picker@main:frontend/go.mod"] = "module example.com/o/picker/frontend\nrequire (\n\texample.com/o/lib v0.1.134\n)\n"
	x.release("o/picker", "v0.1.86", "p1", -100, false)
	x.f.files["o/picker@v0.1.86:frontend/go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.installed["o/picker"] = Install{Tool: "fzt-picker", Repo: "o/picker", Tag: "v0.1.86"}
	x.look()
	if len(x.d.Targets) != 2 || x.d.Targets[1].Repo != "o/picker" || x.d.Targets[1].Needs != "example.com/o/lib v0.1.135" || x.d.Targets[1].ModPath != "frontend" {
		t.Fatalf("%+v", x.d.Targets)
	}
	if strings.Join(x.f.dispatched, "|") != "o/picker dispatch.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
	if got := x.d.Doing(func(string, string) int64 { return 0 }); got != "picker taking lib v0.1.135" {
		t.Fatal(got)
	}
	x.release("o/picker", "v0.1.87", "p2", 200, false)
	x.f.files["o/picker@v0.1.87:frontend/go.mod"] = "require (\n\texample.com/o/lib v0.1.135\n)\n"
	x.now += 300
	x.look()
	if x.d.Done || x.d.Targets[1].Tag != "v0.1.87" {
		t.Fatalf("%+v", x.d)
	}
	x.installed["o/picker"] = Install{Tool: "fzt-picker", Repo: "o/picker", Tag: "v0.1.87"}
	x.look()
	if !x.d.Done || len(x.f.dispatched) != 1 {
		t.Fatalf("%+v %q", x.d, x.f.dispatched)
	}
}

// A bump that found the module already bumped, by someone else, still needs its release.
func TestABumpAlreadyOnMainStartsOnlyTheRelease(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/picker"}
	x.f.files["o/picker@main:.forgejo/workflows/dispatch.yml"] = "      modules: example.com/o/lib\n"
	x.f.files["o/picker@main:.forgejo/workflows/release.yml"] = "on:\n  workflow_dispatch:\njobs: {}\n"
	x.f.files["o/picker@main:go.mod"] = "require example.com/o/lib v0.1.135\n"
	x.look()
	if strings.Join(x.f.dispatched, "|") != "o/picker release.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
}

// A late step is the strip's to show, with the limit it passed, and wakes nobody: last
// week's 293 "Running late" wakes each re-checked a step strip-owner was already
// following (AGT-83). It stays the same while the step stays late, so it is told once
// (AHT-71), and goes once the step finishes.
func TestALateStepIsOnTheStripAndWakesNobody(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.n.Release = records.CheckRunning
	x.usual = 60
	usual := func(string, string) int64 { return 60 }
	x.now = merged + 599
	x.look()
	if x.problem != "" || x.d.Targets[0].Late != 0 {
		t.Fatalf("late before its limit: %+v %q", x.d.Targets[0], x.problem)
	}
	x.now = merged + 601
	x.look()
	if x.problem != "" {
		t.Fatalf("a late step woke the session: %q", x.problem)
	}
	if step, subject, took, late := x.d.Now(usual); step != records.StepReleasing || subject != "tool" || took != 60 || late != 600 {
		t.Fatalf("the strip's step: %q %q %d %d", step, subject, took, late)
	}
	told, _ := json.Marshal(x.d)
	x.now = merged + 690
	x.look()
	if again, _ := json.Marshal(x.d); x.problem != "" || string(again) != string(told) {
		t.Fatalf("a step still late changed on a later look: %s, was %s, %q", again, told, x.problem)
	}
	// The release done, the install it waits for next isn't late yet.
	x.release("o/tool", "v1.0.4", "m1", 700, false)
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.3"}
	x.now = merged + 800
	x.look()
	if x.d.Done || x.problem != "" || x.d.Targets[0].Late != 0 {
		t.Fatalf("the finished step's lateness outlived it: %+v %q", x.d.Targets[0], x.problem)
	}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.4"}
	x.now = merged + 900
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// A late step that then fails wakes the session with the failure, as any failure does.
func TestALateStepThatFailsIsTold(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.n.Release = records.CheckRunning
	x.now = merged + 31*60
	x.look()
	if x.problem != "" || x.d.Targets[0].Late != 30*60 {
		t.Fatalf("%+v %q", x.d.Targets[0], x.problem)
	}
	x.n.Release = records.CheckFailed
	x.f.statuses["m1"] = []forgejo.Status{{Context: "ci / build (push)", Status: "failure", TargetURL: "/o/tool/actions/runs/19/jobs/1"}}
	x.now += 60
	x.look()
	if !strings.Contains(x.problem, "**Release failed**") || strings.Contains(x.problem, "Running late") {
		t.Fatalf("the failure wasn't told alone: %q", x.problem)
	}
}

func TestAFailedReleaseRunIsTold(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.n.Release = records.CheckFailed
	x.f.statuses["m1"] = []forgejo.Status{{Context: "ci / test (push)", Status: "success", TargetURL: "/o/tool/actions/runs/18/jobs/0"},
		{Context: "ci / build (push)", Status: "failure", TargetURL: "/o/tool/actions/runs/19/jobs/1"}}
	x.look()
	// The session's commands follow the post Nelson reads (ATC-178).
	post, forClaude, _ := strings.Cut(x.problem, records.ForClaude)
	if !strings.Contains(forClaude, "| commit | m1 |") {
		t.Fatalf("the commit isn't the session's: %q", x.problem)
	}
	for _, want := range []string{"**Release failed**", "| failed | [run 19](https://forgejo.romaine.life/o/tool/actions/runs/19) |"} {
		if !strings.Contains(post, want) {
			t.Fatalf("%q lacks %q", x.problem, want)
		}
	}
	for _, want := range []string{"| log | `pull-request logs https://forgejo.romaine.life/o/tool/actions/runs/19` |", "| rerun | `strip-owner rerun https://pr/7 --reason",
		"| fix | a new PR, for a fault in the change |"} {
		if !strings.Contains(forClaude, want) {
			t.Fatalf("%q lacks %q after the for-claude comment", x.problem, want)
		}
	}
}

func (x *delivery) rerun(why string) ([]string, error) {
	x.t.Helper()
	l := Look{Forge: x.f, Now: func() time.Time { return time.Unix(x.now, 0) }}
	d, ran, err := l.Rerun(x.n, x.d, why)
	x.d = d
	return ran, err
}

// A release run that failed outside the change, a runner fault, has nothing for a new PR
// to fix, so strip-owner runs it again when the session says why (AHT-139).
func TestAReleaseThatFailedOutsideTheChangeIsRerunOnTheSessionsWord(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.n.Release, x.n.Released = records.CheckFailed, merged+5
	x.f.statuses["m1"] = []forgejo.Status{{Context: "ci / test (push)", Status: "success", TargetURL: "/o/tool/actions/runs/18/jobs/0"},
		{Context: "ci / build (push)", Status: "failure", TargetURL: "/o/tool/actions/runs/19/jobs/1"}}
	x.f.actionRuns[18] = forgejo.Run{ID: 6751, Status: "success"}
	x.f.actionRuns[19] = forgejo.Run{ID: 6752, Status: "failure"}
	x.look()
	if x.problem == "" {
		t.Fatal("the failure wasn't told")
	}
	x.now += 60
	ran, err := x.rerun("the runner lost the buildx builder's cgroup")
	if err != nil || len(ran) != 1 || ran[0] != "https://forgejo.romaine.life/o/tool/actions/runs/19" || len(x.f.reran) != 1 || x.f.reran[0] != 6752 || len(x.f.cancelled) != 0 {
		t.Fatalf("%q %v reran %v cancelled %v", ran, err, x.f.reran, x.f.cancelled)
	}
	if got := x.d.Targets[0]; got.Reran != x.now || got.Since != x.now || got.RerunWhy != "the runner lost the buildx builder's cgroup" {
		t.Fatalf("%+v", got)
	}
	if _, err := x.rerun("again"); err == nil || len(x.f.reran) != 1 {
		t.Fatalf("a rerun in flight was rerun: %v %v", err, x.f.reran)
	}

	x.look()
	if x.problem != "" {
		t.Fatalf("the failure from before the rerun was told: %q", x.problem)
	}
	x.n.Release, x.n.Released = records.CheckRunning, 0
	x.look()
	if x.problem != "" || x.d.Done {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
	x.n.Release, x.n.Released = records.CheckFailed, x.now+300
	x.look()
	if !(strings.Contains(x.problem, "**Release failed again**") && strings.Contains(x.problem, "| reran for | the runner lost the buildx builder's cgroup |")) {
		t.Fatal(x.problem)
	}

	x.now += 400
	if _, err := x.rerun("the runner died again"); err != nil || len(x.f.reran) != 2 {
		t.Fatalf("a finished rerun can be rerun: %v %v", err, x.f.reran)
	}
	x.n.Release, x.n.Released = records.CheckPassed, x.now+200
	x.release("o/tool", "v1.0.4", "m1", 700, false)
	x.now += 300
	x.look()
	if !x.d.Done || x.problem != "" || x.d.Targets[0].Tag != "v1.0.4" {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
}

// A killed runner leaves a run with jobs blocked for good, which Forgejo reads as not
// finished and won't rerun, so it is cancelled first.
func TestAnAbandonedReleaseRunIsCancelledThenRerun(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.n.Release = records.CheckFailed
	x.f.statuses["m1"] = []forgejo.Status{{Context: "ci / build (push)", Status: "failure", TargetURL: "/o/tool/actions/runs/5/jobs/0"},
		{Context: "ci / release (push)", Status: "pending", Description: blockedJob, TargetURL: "/o/tool/actions/runs/5/jobs/1"}}
	x.f.actionRuns[5] = forgejo.Run{ID: 640, Status: "running"}
	if _, err := x.rerun("the runner was killed mid-build"); err != nil || len(x.f.cancelled) != 1 || x.f.cancelled[0] != 640 || len(x.f.reran) != 1 || x.f.reran[0] != 640 {
		t.Fatalf("%v cancelled %v reran %v", err, x.f.cancelled, x.f.reran)
	}
}

func TestOnlyAFailedForgejoReleaseIsRerun(t *testing.T) {
	failed := []forgejo.Status{{Context: "ci", Status: "failure", TargetURL: "/o/tool/actions/runs/19/jobs/0"}}
	for name, c := range map[string]struct {
		change func(x *delivery)
		why    string
	}{
		"no reason":           {func(*delivery) {}, " "},
		"a released change":   {func(x *delivery) { x.d.Targets = []records.Target{{Repo: "o/tool", Tag: "v1", Released: true}} }, "flake"},
		"a GitHub PR":         {func(x *delivery) { x.n.Host = "" }, "flake"},
		"no failed run on it": {func(x *delivery) { x.f.statuses["m1"] = nil }, "flake"},
		"a run still going":   {func(x *delivery) { x.f.actionRuns[19] = forgejo.Run{ID: 1, Status: "running"} }, "flake"},
	} {
		x := newDelivery(t, "o/tool")
		x.n.Release = records.CheckFailed
		x.f.statuses["m1"] = failed
		x.f.actionRuns[19] = forgejo.Run{ID: 6752, Status: "failure"}
		c.change(x)
		if ran, err := x.rerun(c.why); err == nil || len(ran) != 0 || len(x.f.reran) != 0 || x.d.Targets[0].Reran != 0 {
			t.Errorf("%s: %q %v %v", name, ran, err, x.f.reran)
		}
	}
}

func runStatus(context, status string, run int) forgejo.Status {
	return forgejo.Status{Context: context, Status: status, TargetURL: fmt.Sprintf("/o/r/actions/runs/%d/jobs/0", run)}
}

// A run on the merge commit that failed, and that a later PR put right, is carried by a
// later commit's run of the same workflow only once that run has run and passed the job
// that failed: one that skipped it carries nothing, as it never checked the change again
// (SO-4; AGT-19: shell-config-profile-home 448). The session hears nothing more of the old
// failure once it is carried.
func TestAFailedCheckIsCarriedOnlyByALaterRunThatRanTheFailedJob(t *testing.T) {
	x := newDelivery(t, "o/home")
	x.f.files["o/home@main:.forgejo/workflows/ci.yml"] = "on:\n  push:\n    branches: [main]\njobs: {}\n"
	x.n.Release = records.CheckFailed
	x.runOn("m1", 771, "ci", deliveredJob("powershell", "failure"), deliveredJob("files", "success"))
	x.runOn("m1", 772, "home-sync", deliveredJob("home-sync", "success"))
	x.f.history["o/home@main"] = []string{"m1"}
	x.look()
	if !strings.Contains(x.problem, "or a run on main passing at a commit holding it") || x.d.Done {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
	// The next push runs it again; while that runs, and where it runs only another
	// workflow, nothing carries it yet.
	x.f.history["o/home@main"] = []string{"c3", "c2", "m1"}
	x.runOn("c2", 775, "home-sync", deliveredJob("home-sync", "success"))
	x.runOn("c3", 778, "ci", deliveredJob("powershell", "running"), deliveredJob("files", "success"))
	x.look()
	if x.problem == "" || x.d.Done {
		t.Fatalf("carried before its workflow passed again: %+v", x.d)
	}
	// A later run that skipped the failed job never checked the change again.
	x.runOn("c3", 778, "ci", deliveredJob("powershell", "skipped"), deliveredJob("files", "success"))
	x.look()
	if x.problem == "" || x.d.Done || x.d.Targets[0].Held != "" {
		t.Fatalf("a skipped job carried the failed one: %q %+v", x.problem, x.d)
	}
	x.runOn("c3", 778, "ci", deliveredJob("powershell", "success"), deliveredJob("files", "success"))
	x.now += 3600
	x.look()
	if !x.d.Done || x.problem != "" || x.d.Targets[0].Held != "ci's run https://forgejo.romaine.life/o/home/actions/runs/778 on c3, which passed" {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
	if len(x.times) != 0 {
		t.Fatalf("the wait for a later run was timed as a release: %+v", x.times)
	}
}

// A failed tofu apply is carried only by a later run that applied: a later push that
// didn't touch tofu reports nothing to deliver and carries nothing, and a run reporting
// an apply does (infra-bootstrap run 485, SO-4).
func TestAFailedApplyIsCarriedOnlyByALaterApply(t *testing.T) {
	x := newDelivery(t, "o/infra")
	x.n.Release = records.CheckFailed
	x.runOn("m1", 485, "Suite tofu", deliveredJob("scope", "success"), deliveredJob("apply", "failure"))
	x.f.history["o/infra@main"] = []string{"c2", "m1"}
	x.runOn("c2", 486, "Suite tofu", deliveredJob("scope", "success", "none"), deliveredJob("apply", "skipped"))
	x.look()
	if x.problem == "" || x.d.Done || x.d.Targets[0].Held != "" {
		t.Fatalf("a push with nothing to apply carried the failed apply: %q %+v", x.problem, x.d)
	}
	x.f.history["o/infra@main"] = []string{"c3", "c2", "m1"}
	x.runOn("c3", 490, "Suite tofu", deliveredJob("scope", "success"), deliveredJob("apply", "success", "applied"))
	x.look()
	if !x.d.Done || x.problem != "" || x.d.Targets[0].Held != "Suite tofu's run https://forgejo.romaine.life/o/infra/actions/runs/490 on c3, which applied" {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
}

// A merge whose own run applied records that, with the run, which the post names rather
// than a bare "passed"; one whose run decided it had nothing to deliver records that (SO-4).
func TestAPassedMainRunRecordsWhatItDelivered(t *testing.T) {
	x := newDelivery(t, "o/infra")
	x.n.Release, x.n.ReleaseRun = records.CheckPassed, "https://forgejo.romaine.life/o/infra/actions/runs/489"
	x.runOn("m1", 489, "Suite default", deliveredJob("scope", "success"))
	x.runOn("m1", 490, "Suite tofu", deliveredJob("scope", "success"), deliveredJob("apply", "success", "applied"))
	x.look()
	if got := x.d.Targets[0]; !x.d.Done || got.Delivered != "applied" || got.DeliveredRun != "https://forgejo.romaine.life/o/infra/actions/runs/490" {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
	y := newDelivery(t, "o/infra")
	y.n.Release = records.CheckPassed
	y.runOn("m1", 491, "Suite tofu", deliveredJob("scope", "success", "none"), deliveredJob("apply", "skipped"))
	y.look()
	if got := y.d.Targets[0]; !y.d.Done || got.Delivered != "none" {
		t.Fatalf("%q %+v", y.problem, y.d)
	}
}

// A repo whose release only runs when started has it started once a later run carries the
// change, and that release is waited for from then, not from the merge.
func TestAHandRunReleaseIsStartedOnceALaterRunHoldsTheChange(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.f.files["o/lib@main:.forgejo/workflows/release.yml"] = "on:\n  workflow_dispatch:\njobs: {}\n"
	x.n.Release = records.CheckFailed
	x.runOn("m1", 96, "CI", deliveredJob("test", "failure"))
	x.runOn("c2", 99, "CI", deliveredJob("test", "success"))
	x.f.history["o/lib@main"] = []string{"c2", "m1"}
	x.now = merged + 4*3600
	x.look()
	if x.problem != "" || strings.Join(x.f.dispatched, "|") != "o/lib release.yml main" || x.d.Targets[0].Since != x.now {
		t.Fatalf("%q %q %+v", x.problem, x.f.dispatched, x.d.Targets[0])
	}
}

// The cluster running a later commit never carries a failed run: what Argo CD runs says
// nothing of the failed job's work. A later run that published does (SO-4, replacing
// AGT-19's cluster stand-in: session-index 29).
func TestTheClusterNeverCarriesAFailedRun(t *testing.T) {
	x := newDelivery(t, "o/index")
	x.n.Release = records.CheckFailed
	x.runOn("m1", 64, "CI", deliveredJob("changes", "failure"), deliveredJob("image", "skipped"))
	x.runOn("c2", 66, "CI", deliveredJob("changes", "success"), deliveredJob("image", "running"))
	x.f.history["o/index@main"] = []string{"c2", "m1"}
	x.f.history["o/index@c2"] = []string{"c2", "m1"}
	index := app("index", "o/index", "c2", "forgejo.romaine.life/o/index:c2")
	index.OperationRevision = "c2"
	x.onCluster(index)
	x.look()
	if x.problem == "" || x.d.Done || x.d.Targets[0].Held != "" {
		t.Fatalf("carried by the cluster: %q %+v", x.problem, x.d)
	}
	x.runOn("c2", 66, "CI", deliveredJob("changes", "success", "none"), deliveredJob("image", "success", "published v0.1.5"))
	x.look()
	if x.d.Targets[0].Held != "CI's run https://forgejo.romaine.life/o/index/actions/runs/66 on c2, which published v0.1.5" {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
}

// Once the default branch has moved past the merge commit, a rerun starts the failed run's
// workflow afresh on the branch, which holds the merge, so nothing old is replayed, and the
// delivery is followed from scratch, even after a look counted a later run as carrying it.
func TestARerunAfterTheBranchMovedOnStartsTheFailedWorkflowOnTheBranch(t *testing.T) {
	x := newDelivery(t, "o/home")
	x.n.Release = records.CheckFailed
	x.runOn("m1", 771, "ci.yml", deliveredJob("powershell", "failure"))
	x.runOn("c2", 774, "ci.yml", deliveredJob("powershell", "success"))
	x.f.history["o/home@main"] = []string{"c2", "m1"}
	x.look()
	if !x.d.Done || x.d.Targets[0].Held == "" {
		t.Fatalf("the later run wasn't counted first: %+v", x.d)
	}
	x.now += 60
	ran, err := x.rerun("Forgejo answered 503 while it restarted")
	if err != nil || strings.Join(ran, "|") != "ci.yml on main" || len(x.f.reran) != 0 || strings.Join(x.f.dispatched, "|") != "o/home ci.yml main" {
		t.Fatalf("%q %v reran %v dispatched %v", ran, err, x.f.reran, x.f.dispatched)
	}
	if got := x.d.Targets[0]; x.d.Done || got.Released || got.Held != "" || got.Reran != x.now || got.Since != x.now {
		t.Fatalf("not followed from scratch: %+v", x.d)
	}
}

// A workflow that failed twice on the merge commit starts once.
func TestEachFailedWorkflowStartsOnce(t *testing.T) {
	x := newDelivery(t, "o/home")
	x.n.Release = records.CheckFailed
	x.f.statuses["m1"] = []forgejo.Status{runStatus("Suite release / finalize (push)", "failure", 771), runStatus("Suite release / build (push)", "failure", 772)}
	x.f.actionRuns[771] = forgejo.Run{ID: 9001, Workflow: "release/ci.yml", Status: "failure"}
	x.f.actionRuns[772] = forgejo.Run{ID: 9002, Workflow: "release/ci.yml", Status: "failure"}
	x.f.statuses["c2"] = []forgejo.Status{runStatus("Suite release / finalize (push)", "success", 774)}
	x.f.history["o/home@main"] = []string{"c2", "m1"}
	if ran, err := x.rerun("draft read 404"); err != nil || strings.Join(x.f.dispatched, "|") != "o/home release/ci.yml main" || len(ran) != 1 {
		t.Fatalf("%q %v %v", ran, err, x.f.dispatched)
	}
}

// Only a commit with the merge in its history holds it: one merged in beside it doesn't.
func TestHoldersFollowParents(t *testing.T) {
	commits := []forgejo.Commit{
		{SHA: "join", Parents: []forgejo.Commit{{SHA: "after"}, {SHA: "side"}}},
		{SHA: "side", Parents: []forgejo.Commit{{SHA: "base"}}},
		{SHA: "after", Parents: []forgejo.Commit{{SHA: "m1"}}},
	}
	if got := strings.Join(holders(commits, "m1"), " "); got != "after join" {
		t.Fatal(got)
	}
}

func TestVersionsCompareByNumber(t *testing.T) {
	for _, c := range []struct {
		have, want string
		ok         bool
	}{{"v0.1.135", "v0.1.99", true}, {"v0.1.99", "v0.1.135", false}, {"v1.0.0", "v0.9.9", true}, {"v0.2.0", "v0.2.0", true},
		{"v0.25.1.2", "v0.25.1.3", false}, {"v0.25.1.3", "v0.25.1.2", true}, {"v0.25.1.3", "v0.25.1", true}, {"v0.25.1", "v0.25.1.3", false}, {"v17.0.1.10", "v17.0.1.9", true}} {
		if atLeast(c.have, c.want) != c.ok {
			t.Fatalf("%s >= %s", c.have, c.want)
		}
	}
	if required("require (\n\texample.com/a v1.2.3 // indirect\n)\n", "example.com/a") != "v1.2.3" {
		t.Fatal("required")
	}
	if names("modules: example.com/a-b", "example.com/a") || !names("modules: example.com/x example.com/a", "example.com/a") {
		t.Fatal("names")
	}
}

// A go.mod's requirement is compared as Go compares module versions: a pre-release or a
// pseudo-version comes before the release it leads to, and after the one before it.
func TestARequirementComparesAsAGoVersion(t *testing.T) {
	for _, c := range []struct {
		have, want string
		ok         bool
	}{
		{"v0.1.136", "v0.1.135", true},
		{"v0.1.135-0.20261130000000-abcdef123456", "v0.1.135", false},
		{"v0.1.136-0.20261130000000-abcdef123456", "v0.1.135", true},
		{"v0.2.0-rc.1", "v0.2.0", false},
		{"v2.0.0+incompatible", "v2.0.0", true},
		{"v0.25.1.3", "v0.25.1.2", true},
	} {
		if goAtLeast(c.have, c.want) != c.ok {
			t.Errorf("%s >= %s: want %v", c.have, c.want, c.ok)
		}
	}
}

// What was already there at the first look took none of the delivery's time, so it
// counts toward no usual time.
func TestWhatWasAlreadyThereIsNotTimed(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/picker"}
	x.f.files["o/picker@main:.forgejo/workflows/dispatch.yml"] = "      modules: example.com/o/lib\n"
	x.release("o/picker", "v0.1.87", "p2", 15, false)
	x.f.files["o/picker@v0.1.87:go.mod"] = "require example.com/o/lib v0.1.136\n"
	x.look()
	if !x.d.Done || len(x.f.dispatched) != 0 || len(x.times) != 1 || x.times[0].Repo != "o/lib" {
		t.Fatalf("%+v %q %+v", x.d, x.f.dispatched, x.times)
	}
}

// A push the runner dropped leaves its merge commit with no run, and no release: its
// push workflow is started again (at-tmux, TMUX-114).
func TestADroppedPushRunIsStartedAgain(t *testing.T) {
	x := newDelivery(t, "o/tmux")
	x.release("o/tmux", "v3.6a-1", "old", -900, false)
	x.f.files["o/tmux@main:.forgejo/workflows/tests.yml"] = "on:\n  schedule:\n    - cron: '0 11 * * *'\n  workflow_dispatch:\njobs: {}\n"
	x.f.files["o/tmux@main:.forgejo/workflows/ci.yml"] = "on:\n  push:\n    branches: [main]\n  pull_request:\n  workflow_dispatch:\njobs: {}\n"
	x.n.Release = records.CheckWaiting
	x.look()
	if len(x.f.dispatched) != 0 {
		t.Fatalf("started while its run may yet start: %q", x.f.dispatched)
	}
	x.n.Release = ""
	x.look()
	x.look()
	if strings.Join(x.f.dispatched, "|") != "o/tmux ci.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
}

// A suite repo's dropped push is its publishing suite, started again; a suite repo
// that publishes nothing is delivered by its merge.
func TestASuiteRepoDroppedPushStartsItsPublishingSuite(t *testing.T) {
	x := newDelivery(t, "o/svc")
	x.release("o/svc", "v0.1.4", "old", -900, false)
	x.f.topics = map[string][]string{"o/svc": {"ci-go", "ci-cluster-service"}, "o/notes": {"ci-docs"}}
	x.look()
	x.look()
	if strings.Join(x.f.dispatched, "|") != "o/svc cluster-service/ci.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
	y := newDelivery(t, "o/notes")
	y.f.topics = x.f.topics
	y.look()
	if !y.d.Done || len(y.f.dispatched) != 0 {
		t.Fatalf("%+v %q", y.d, y.f.dispatched)
	}
}

// A suite repo whose suites check pull requests only gets no run on its merge commit: the
// merge is its delivery, not a release still waiting to start.
func TestASuiteRepoWithNothingToRunOnPushIsDeliveredAtMerge(t *testing.T) {
	x := newDelivery(t, "o/lab")
	x.n.Release = records.CheckWaiting
	x.f.topics = map[string][]string{"o/lab": {"ci-python"}}
	x.look()
	if !x.d.Done || x.problem != "" || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q %q", x.d, x.problem, x.f.dispatched)
	}
	// Nothing ran, so the time from the merge to the look is no release's (AHT-177).
	if len(x.times) != 0 || x.d.Targets[0].Steps[0].Took != 0 {
		t.Fatalf("timed: %+v %+v", x.times, x.d.Targets[0].Steps)
	}
}

// A suite repo may keep a release workflow of its own that runs on a push (AGT-30:
// guitar-looper-cli's release.yml beside its rust suite): its merge waits for that
// release, as any repo's does, instead of counting as delivered.
func TestASuiteRepoWithItsOwnReleaseWorkflowWaitsForIt(t *testing.T) {
	x := newDelivery(t, "o/looper")
	x.n.Release = records.CheckWaiting
	x.f.topics = map[string][]string{"o/looper": {"ci-rust"}}
	x.f.files["o/looper@main:.forgejo/workflows/release.yml"] = "name: Release\non:\n  pull_request:\n  push:\n    branches: [main]\n  workflow_dispatch:\n\njobs:\n  x: {}\n"
	x.look()
	if x.d.Done || x.d.Targets[0].Released || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q", x.d, x.f.dispatched)
	}
	x.n.Release = records.CheckRunning
	x.now += 60
	x.look()
	if x.d.Done || x.d.Targets[0].Released {
		t.Fatalf("%+v", x.d)
	}
	x.release("o/looper", "v0.1.2", "m1", 300, false)
	x.installed["o/looper"] = Install{Tool: "looper", Repo: "o/looper", Tag: "v0.1.2"}
	x.n.Release = records.CheckPassed
	x.now += 300
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	if got := x.post(); !strings.Contains(got, "| install looper |") {
		t.Fatal(got)
	}
}

// upstream is GitHub as a delivery reads it: files at a ref, and each ref's commits.
type upstream struct {
	files   map[string]string   // repo@ref:path
	history map[string][]string // repo@ref
	bodies  map[string]string   // repo#number
}

func (u upstream) Body(repo string, number int) (string, error) {
	return u.bodies[fmt.Sprintf("%s#%d", repo, number)], nil
}

func (u upstream) File(repo, ref, path string) ([]byte, error) {
	data, ok := u.files[repo+"@"+ref+":"+path]
	if !ok {
		return nil, forgejo.ErrNotFound
	}
	return []byte(data), nil
}
func (u upstream) Contains(repo, ref, sha string) (bool, error) {
	for _, c := range u.history[repo+"@"+ref] {
		if c == sha {
			return true, nil
		}
	}
	return false, nil
}

const ghMerge = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// newGitHubDelivery is a merged GitHub PR in o/lib whose merge applies nothing.
func newGitHubDelivery(t *testing.T) (*delivery, upstream) {
	x := newDelivery(t, "o/lib")
	x.n.Host, x.n.Merge = "", ghMerge
	fakeGH(t, map[string]string{"actions/workflows": `{"workflows":[]}`})
	u := upstream{files: map[string]string{"o/lib@" + ghMerge + ":go.mod": "module github.com/o/lib\n"}, history: map[string][]string{}}
	return x, u
}

func (x *delivery) lookGitHub(u Upstream, forge Forge) {
	x.t.Helper()
	l := Look{Forge: forge, GitHub: u, Installed: func() (map[string]Install, error) { return x.installed, nil },
		Usual: func(string, string) int64 { return x.usual }, Now: func() time.Time { return time.Unix(x.now, 0) }}
	var err error
	x.d, x.problem, _, err = l.AdvanceGitHub(x.n, x.d)
	noLeaks(x.t, x.problem)
	if err != nil {
		x.t.Fatal(err)
	}
}

// A GitHub module a Forgejo repo takes up by commit (agent-tools in at-home-tools) is
// bumped there, released and installed, and a release pinning a commit without the merge
// doesn't carry it (AGENT-236).
func TestAGitHubChangeIsBumpedReleasedAndInstalledDownstream(t *testing.T) {
	x, u := newGitHubDelivery(t)
	x.f.repos = []string{"o/home", "o/other"}
	x.f.files["o/home@main:.forgejo/workflows/dispatch.yml"] = "    env:\n      MODULES: github.com/o/lib\n"
	x.f.files["o/home@main:go.mod"] = "require github.com/o/lib v0.0.0-20261110000000-111111111111\n"
	x.release("o/home", "v1.0.1", "h1", -100, false)
	x.f.files["o/home@v1.0.1:go.mod"] = "require github.com/o/lib v0.0.0-20261110000000-111111111111\n"
	x.installed["o/home"] = Install{Tool: "at-home-tools", Repo: "o/home", Tag: "v1.0.1"}
	x.f.history["o/lib@main"] = []string{ghMerge}
	x.lookGitHub(u, x.f)
	if len(x.d.Targets) != 2 || !x.d.Targets[0].Done || x.d.Targets[1].Repo != "o/home" || x.d.Targets[1].Needs != "github.com/o/lib "+ghMerge {
		t.Fatalf("%+v", x.d.Targets)
	}
	if strings.Join(x.f.dispatched, "|") != "o/home dispatch.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
	if got := x.d.Doing(func(string, string) int64 { return 0 }); got != "home taking lib aaaaaaa" {
		t.Fatal(got)
	}
	x.release("o/home", "v1.0.2", "h2", 200, false)
	x.f.files["o/home@v1.0.2:go.mod"] = "require github.com/o/lib v0.0.0-20261110000000-222222222222\n"
	x.now += 300
	x.lookGitHub(u, x.f)
	if x.d.Targets[1].Released {
		t.Fatalf("a pin without the merge carried it: %+v", x.d.Targets[1])
	}
	u.history["o/lib@333333333333"] = []string{"333333333333", ghMerge}
	x.release("o/home", "v1.0.3", "h3", 400, false)
	x.f.files["o/home@v1.0.3:go.mod"] = "require github.com/o/lib v0.0.0-20261110000000-333333333333\n"
	x.now += 300
	x.lookGitHub(u, x.f)
	if x.d.Done || x.d.Targets[1].Tag != "v1.0.3" {
		t.Fatalf("%+v", x.d)
	}
	x.installed["o/home"] = Install{Tool: "at-home-tools", Repo: "o/home", Tag: "v1.0.3"}
	u.bodies = map[string]string{fmt.Sprintf("o/lib#%d", x.n.Number): "Does it.\n\nhttps://openproject.home.romaine.life/wp/ATC-155\n"}
	x.lookGitHub(u, x.f)
	if !x.d.Done || len(x.f.dispatched) != 1 || x.problem != "" {
		t.Fatalf("%+v %q %q", x.d, x.f.dispatched, x.problem)
	}
	// Its post names the work package the GitHub PR's description links, and lists the
	// release that carried it, not the module's own repo, which releases nothing (ATC-155).
	post := x.post()
	for _, want := range []string{"| release | home v1.0.3 |", "| ticket | [ATC-155](https://openproject.home.romaine.life/wp/ATC-155) |", "| install at-home-tools |"} {
		if !strings.Contains(post, want) {
			t.Errorf("the post has no %q:\n%s", want, post)
		}
	}
	if strings.Contains(post, "lib: none") || strings.Contains(post, "| release lib |") {
		t.Errorf("the post lists the module's own repo:\n%s", post)
	}
}

// A GitHub change nothing on Forgejo takes up, or on a machine with no Forgejo sign-in,
// is delivered at its merge, as before.
func TestAGitHubChangeNothingTakesUpIsDeliveredAtItsMerge(t *testing.T) {
	x, u := newGitHubDelivery(t)
	x.lookGitHub(u, nil)
	if !x.d.Done || len(x.d.Targets) != 0 {
		t.Fatalf("no Forgejo: %+v", x.d)
	}
	x, u = newGitHubDelivery(t)
	x.f.repos = []string{"o/other"}
	u.bodies = map[string]string{fmt.Sprintf("o/lib#%d", x.n.Number): "https://openproject.home.romaine.life/wp/ATC-155"}
	x.lookGitHub(u, x.f)
	if !x.d.Done || len(x.d.Targets) != 0 || len(x.f.dispatched) != 0 {
		t.Fatalf("no taker: %+v %q", x.d, x.f.dispatched)
	}
	if x.d.Ticket != "https://openproject.home.romaine.life/wp/ATC-155" {
		t.Fatalf("delivered at its merge without its work package: %+v", x.d)
	}
}

// A GitHub change is taken up only once Forgejo's copy of its repo, which the take-up
// reads the module from, holds the merge; until then the strip says so, and a copy that
// never gets it is late. A repo with no copy on Forgejo is told (FORGEJO-29).
func TestAGitHubChangeWaitsForForgejosCopy(t *testing.T) {
	taker := func() (*delivery, upstream) {
		x, u := newGitHubDelivery(t)
		x.f.repos = []string{"o/home"}
		x.f.files["o/home@main:.forgejo/workflows/dispatch.yml"] = "      modules: github.com/o/lib\n"
		x.f.files["o/home@main:go.mod"] = "require github.com/o/lib v0.0.0-20261110000000-111111111111\n"
		return x, u
	}
	x, u := taker()
	x.f.history["o/lib@main"] = []string{"bbbbbbb"}
	x.lookGitHub(u, x.f)
	if len(x.f.dispatched) != 0 || x.problem != "" {
		t.Fatalf("started before the copy held it: %q %q", x.f.dispatched, x.problem)
	}
	if got := x.d.Doing(func(string, string) int64 { return 0 }); got != "Forgejo copying lib aaaaaaa" {
		t.Fatal(got)
	}
	x.now += 31 * 60
	x.lookGitHub(u, x.f)
	if step, _, _, late := x.d.Now(func(string, string) int64 { return 0 }); x.problem != "" || step != records.StepCopying || late != 30*60 {
		t.Fatalf("%q %d %q", step, late, x.problem)
	}
	x.f.history["o/lib@main"] = []string{ghMerge, "bbbbbbb"}
	x.lookGitHub(u, x.f)
	if strings.Join(x.f.dispatched, "|") != "o/home dispatch.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
	if got := x.d.Doing(func(string, string) int64 { return 0 }); got != "home taking lib aaaaaaa" {
		t.Fatal(got)
	}

	x, u = taker()
	x.f.gone = map[string]bool{"o/lib": true}
	x.lookGitHub(u, x.f)
	if !strings.HasPrefix(x.problem, "**Forgejo copy missing**\n\n| | |\n|---|---|\n| PR | https://pr/7 |\n| repo | o/lib, not on Forgejo |\n"+
		"| waiting for | a Forgejo copy of o/lib, which the take-up reads from |\n\n"+records.ForClaude+"\n\n| | |\n|---|---|\n"+
		"| version | aaaaaaa |\n"+
		"| this step | Forgejo's copy of github.com/o/lib has to hold commit aaaaaaa before strip-owner starts home's take-up; ") || len(x.f.dispatched) != 0 {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
}

// takingUp is a lib delivery whose picker take-up run has opened its PR, on deps/<run id>.
func takingUp(t *testing.T) (*delivery, *forgejo.PR) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/picker"}
	x.f.files["o/picker@main:.forgejo/workflows/dispatch.yml"] = "      modules: example.com/o/lib\n"
	x.f.files["o/picker@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.look()
	if strings.Join(x.f.dispatched, "|") != "o/picker dispatch.yml main" {
		t.Fatalf("%q", x.f.dispatched)
	}
	x.f.runs["o/picker dispatch.yml"] = []forgejo.WorkflowRun{{ID: 5106, Workflow: "dispatch.yml", Status: "success", Created: at(30), HTMLURL: "https://run/5106"}}
	pr := &forgejo.PR{Number: 72, HTMLURL: "https://picker/pulls/72", State: "open", Mergeable: true, Created: at(40)}
	pr.Head.Ref, pr.Head.SHA = "deps/5106", "h1"
	x.f.prs["o/picker deps/5106"] = pr
	x.now = merged + 100
	return x, pr
}

// A repo on the Go suite (PIPT-12) whose go.mod requires the module takes it up by
// merge-queue's bump on its main (MQ-8), and strip-owner starts nothing for it: the target
// waits for main's go.mod, then for the release its push makes, which is timed. One whose
// go.mod requires another module, or that isn't on the Go suite, takes nothing (PIPT-34),
// nor does one carrying the no-take-up topic, which merge-queue skips too (AHT-257).
func TestASuiteRepoTakesUpWhatItsGoModRequires(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/tools", "o/web", "o/other", "o/kept"}
	x.f.topics = map[string][]string{"o/tools": {"ci-go", "ci-release"}, "o/web": {"ci-web-app"}, "o/other": {"ci-go"}, "o/kept": {"ci-go", "ci-release", "no-take-up"}}
	x.f.files["o/kept@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.f.files["o/web@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.f.files["o/other@main:go.mod"] = "require example.com/o/libx v0.1.1\n"
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.look()
	if len(x.d.Targets) != 2 || x.d.Targets[1].Repo != "o/tools" || x.d.Targets[1].ModPath != "." {
		t.Fatalf("%+v", x.d.Targets)
	}
	if len(x.f.dispatched) != 0 || x.problem != "" {
		t.Fatalf("started a take-up: %q %q", x.f.dispatched, x.problem)
	}
	if got := x.d.Doing(func(string, string) int64 { return 0 }); got != "tools taking lib v0.1.135" {
		t.Fatal(got)
	}
	// merge-queue's bump lands on main (or, before it writes them, a take-up PR merges),
	// and its push runs the release suite.
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.135\n"
	x.now += 60
	x.look()
	if x.d.Targets[1].Released || len(x.f.dispatched) != 0 || x.problem != "" {
		t.Fatalf("a push releases a suite repo's bump: %+v %q %q", x.d.Targets[1], x.f.dispatched, x.problem)
	}
	x.release("o/tools", "v0.2.9", "t2", 120, false)
	x.f.files["o/tools@v0.2.9:go.mod"] = "require example.com/o/lib v0.1.135\n"
	x.now += 60
	x.look()
	if !x.d.Done || x.d.Targets[1].Tag != "v0.2.9" || x.problem != "" || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q %q", x.d, x.problem, x.f.dispatched)
	}
	if i := slices.IndexFunc(x.times, func(t records.Timing) bool { return t.Repo == "o/tools" }); i < 0 || x.times[i].Name != records.StageDownstream || x.times[i].Seconds != 120 {
		t.Fatalf("the bump and its release untimed: %+v", x.times)
	}
}

// merge-queue's comment on the PR it landed, saying it couldn't write a repo's bump, is
// told with its reason, the same on every look; the target waits on for main to carry the
// module, which moves it on. Those words from anyone else, or of another repo, are not.
func TestABumpMergeQueueCouldNotWriteIsTold(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/tools"}
	x.f.topics = map[string][]string{"o/tools": {"ci-go"}}
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	said := func(who, repo, why string) forgejo.Comment {
		var c forgejo.Comment
		c.User.Login = who
		c.Body = "merge-queue couldn't write " + repo + "'s dependency bump for this change, so it doesn't take it yet: " + why
		return c
	}
	x.f.comments = map[string][]forgejo.Comment{"o/lib#7": {
		said("nelson", "o/tools", "quoted"),
		said("merge-queue", "o/other", "another repo"),
	}}
	x.look()
	if x.problem != "" {
		t.Fatalf("told of others' words: %q", x.problem)
	}
	x.f.comments["o/lib#7"] = append(x.f.comments["o/lib#7"], said("merge-queue", "o/tools", "go mod tidy in the root: missing go.sum entry\nfor module example.com/o/lib"))
	x.look()
	for _, want := range []string{
		"**Dependency bump failed**",
		"| repo | tools |",
		"| version | lib v0.1.135 |",
		"| merge-queue said | go mod tidy in the root: missing go.sum entry for module example.com/o/lib |",
		"| waiting for | main of tools requiring lib v0.1.135 or newer |",
		"| this step | merge-queue writes tools's dependency bump to lib v0.1.135 onto its main as one commit",
	} {
		if !strings.Contains(x.problem, want) {
			t.Errorf("no %q in:\n%s", want, x.problem)
		}
	}
	if strings.Contains(x.problem, "take-up run opens a PR") || len(x.f.dispatched) != 0 || x.d.Done {
		t.Fatalf("%q %q %+v", x.problem, x.f.dispatched, x.d)
	}
	told := x.problem
	x.look()
	if x.problem != told {
		t.Fatalf("told differently on the next look: %q", x.problem)
	}
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.136\n"
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("main carrying a newer version: %+v %q", x.d, x.problem)
	}
}

// A change merge-queue says on its PR bumps no Go user (MQ-14: nothing it changes is
// compiled by one) has no take-ups: repos listed to take it up, waiting already, are dropped
// on the next look, and the delivery ends with the library's own release (SO-8). The same words
// from anyone else end nothing.
func TestAChangeMergeQueueBumpsNobodyEndsWithItsRelease(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/tools", "o/home"}
	x.f.topics = map[string][]string{"o/tools": {"ci-go"}, "o/home": {"ci-go"}}
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.f.files["o/home@main:go.mod"] = "require example.com/o/lib v0.1.130\n"
	said := func(who string) forgejo.Comment {
		var c forgejo.Comment
		c.User.Login = who
		c.Body = "merge-queue writes no dependency bump for this change. Nothing it changes is compiled by a Go user of its library (MQ-14), so no repository takes it up."
		return c
	}
	x.f.comments = map[string][]forgejo.Comment{"o/lib#7": {said("nelson")}}
	x.look()
	x.look()
	if len(x.d.Targets) != 3 || x.d.Done {
		t.Fatalf("someone else's words ended the take-ups: %+v", x.d.Targets)
	}
	x.f.comments["o/lib#7"] = append(x.f.comments["o/lib#7"], said("merge-queue"))
	x.now += 60
	x.look()
	if !x.d.Done || len(x.d.Targets) != 1 || x.d.Targets[0].Repo != "o/lib" || x.problem != "" || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q %q", x.d, x.problem, x.f.dispatched)
	}
}

// A repo listed to take a module up that no longer requires it on main (its go.mod gone, its
// Go become Rust; or the requirement dropped) gets no bump, so it is no target: the delivery
// ends without it on the next look (SO-8). One that still requires it waits as before.
func TestATakerThatLeftTheModuleIsDropped(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/tools", "o/rusty"}
	x.f.topics = map[string][]string{"o/tools": {"ci-go"}, "o/rusty": {"ci-go"}}
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.f.files["o/rusty@main:go.mod"] = "require example.com/o/lib v0.1.130\n"
	x.look()
	if len(x.d.Targets) != 3 || x.d.Done {
		t.Fatalf("%+v", x.d.Targets)
	}
	delete(x.f.files, "o/rusty@main:go.mod")
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/other v0.1.0\n"
	x.now += 60
	x.look()
	if !x.d.Done || len(x.d.Targets) != 1 || x.problem != "" || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q %q", x.d, x.problem, x.f.dispatched)
	}
}

// A take-up strip-owner started before merge-queue wrote the bumps isn't followed as a
// run: its target waits for main like any other on the suites, and nothing is started.
func TestATakeUpStartedBeforeMergeQueueBumpsWaitsForMain(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.topics = map[string][]string{"o/tools": {"ci-go"}}
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.f.runs["o/tools "+oldSuiteBump] = []forgejo.WorkflowRun{{ID: 6100, Workflow: oldSuiteBump, Status: "failure", HTMLURL: "https://run/6100"}}
	x.d.Targets = []records.Target{
		{Repo: "o/lib", Tag: "v0.1.135", Released: true, Followed: true, Deployed: true, Applied: true, Done: true},
		{Repo: "o/tools", Needs: "example.com/o/lib v0.1.135", ModPath: ".", Since: merged, Started: merged, Run: oldSuiteBump},
	}
	x.look()
	if len(x.f.dispatched) != 0 || x.problem != "" || x.d.Done || x.d.Targets[1].Run != "" || !x.d.Targets[1].QueueBumps {
		t.Fatalf("%q %q %+v", x.f.dispatched, x.problem, x.d.Targets[1])
	}
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.135\n"
	x.look()
	if !x.d.Done || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q", x.d, x.f.dispatched)
	}
}

// A suite repo's bump already on main is released by its push, which is waited for as
// after any bump; nothing is started for it.
func TestASuiteRepoBumpAlreadyOnMainWaitsForItsPush(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/tools"}
	x.f.topics = map[string][]string{"o/tools": {"ci-go", "ci-release"}}
	x.f.files["o/tools@main:go.mod"] = "require example.com/o/lib v0.1.135\n"
	x.look()
	if len(x.f.dispatched) != 0 || len(x.d.Targets) != 2 || x.d.Targets[1].Released {
		t.Fatalf("%q %+v", x.f.dispatched, x.d.Targets)
	}
}

// AGT-66: fzt-emoji, on the Go suite alone with no workflow of its own, took auth v0.1.71
// up in a take-up that landed at 00:09:54, two minutes before auth's delivery reached it.
// With no publishing suite to start, the target waited on "fzt-emoji taking auth v0.1.71"
// for good, and was told as running late. Main carrying it, with nothing to release it, is
// its delivery, untimed since none of it was ours.
func TestASuiteRepoThatTookItUpBeforeTheLookAndPublishesNothingIsDelivered(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.71", "m1", 20, false)
	x.f.files["o/lib@v0.1.71:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/emoji"}
	x.f.topics = map[string][]string{"o/emoji": {"ci-go"}}
	x.f.files["o/emoji@main:go.mod"] = "require example.com/o/lib v0.1.71 // indirect\n"
	x.look()
	if len(x.d.Targets) != 2 || x.d.Targets[1].Repo != "o/emoji" {
		t.Fatalf("%+v", x.d.Targets)
	}
	if !x.d.Done || x.problem != "" || len(x.f.dispatched) != 0 {
		t.Fatalf("want delivered with nothing started: %+v %q %q", x.d, x.problem, x.f.dispatched)
	}
	if steps := x.d.Targets[1].Steps; len(steps) != 1 || steps[0].Took != 0 {
		t.Fatalf("timed: %+v", steps)
	}
	if !strings.Contains(x.post(), "| release emoji |") {
		t.Fatal(x.post())
	}
}

// One whose own release workflow runs only when started has it started; one a push
// releases waits for that release.
func TestASuiteRepoThatTookItUpBeforeTheLookReleasesByItsOwnWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name, workflow, dispatched string
	}{
		{"by hand", "on:\n  workflow_dispatch:\n", "o/emoji release.yml main"},
		{"on a push", "on:\n  push:\n    branches: [main]\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newDelivery(t, "o/lib")
			x.release("o/lib", "v0.1.71", "m1", 20, false)
			x.f.files["o/lib@v0.1.71:go.mod"] = "module example.com/o/lib\n"
			x.f.repos = []string{"o/emoji"}
			x.f.topics = map[string][]string{"o/emoji": {"ci-go"}}
			x.f.files["o/emoji@main:go.mod"] = "require example.com/o/lib v0.1.71\n"
			x.f.files["o/emoji@main:.forgejo/workflows/release.yml"] = tc.workflow
			x.look()
			if x.d.Done || x.d.Targets[1].Released || strings.Join(x.f.dispatched, "|") != tc.dispatched {
				t.Fatalf("%+v %q", x.d.Targets[1], x.f.dispatched)
			}
		})
	}
}

// A take-up whose checks are running is waited for; one whose check failed is told.
func TestATakeUpPRsFailedCheckIsTold(t *testing.T) {
	x, _ := takingUp(t)
	x.f.statuses["h1"] = []forgejo.Status{{Context: "CI / build (pull_request)", Status: "pending"}}
	x.look()
	if x.problem != "" || len(x.f.dispatched) != 1 {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
	x.f.statuses["h1"] = []forgejo.Status{{Context: "CI / build (pull_request)", Status: "failure"}, {Context: "CI / test (pull_request)", Status: "success"}}
	x.look()
	if !(strings.Contains(x.problem, "https://picker/pulls/72") && strings.Contains(x.problem, "| failed | CI / build (pull\\_request) |")) || strings.Contains(x.problem, "CI / test") {
		t.Fatal(x.problem)
	}
}

// A take-up that conflicts with main is taken up once more, and a second conflict is told.
// One just opened, which Forgejo is still checking, is not a conflict.
func TestAConflictedTakeUpIsTakenUpOnceMore(t *testing.T) {
	x, pr := takingUp(t)
	pr.Mergeable = false
	pr.Created = at(95)
	x.look()
	if x.problem != "" || len(x.f.dispatched) != 1 {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
	x.now = merged + 200
	x.look()
	if x.problem != "" || strings.Join(x.f.dispatched, "|") != "o/picker dispatch.yml main|o/picker dispatch.yml main" {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
	x.f.runs["o/picker dispatch.yml"] = []forgejo.WorkflowRun{{ID: 5120, Workflow: "dispatch.yml", Status: "success", Created: at(210), HTMLURL: "https://run/5120"}}
	again := &forgejo.PR{Number: 74, HTMLURL: "https://picker/pulls/74", State: "open", Created: at(220)}
	again.Head.Ref = "deps/5120"
	x.f.prs["o/picker deps/5120"] = again
	x.now = merged + 400
	x.look()
	if !(strings.Contains(x.problem, "**Dependency update conflicts again**") && strings.Contains(x.problem, "| update PR | picker https://picker/pulls/74 |") && strings.Contains(x.problem, "| base | main |") && strings.Contains(x.problem, "[the update PR before it](https://picker/pulls/72)")) || len(x.f.dispatched) != 2 {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
}

// A take-up closed by a newer one, or merged, is waited for: main carries it soon.
func TestAClosedTakeUpIsWaitedFor(t *testing.T) {
	x, pr := takingUp(t)
	pr.State = "closed"
	x.f.statuses["h1"] = []forgejo.Status{{Context: "CI / build (pull_request)", Status: "failure"}}
	x.look()
	if x.problem != "" || len(x.f.dispatched) != 1 {
		t.Fatalf("%q %q", x.problem, x.f.dispatched)
	}
}

// A take-up behind main, where main refuses an outdated branch, is brought level once
// per head, and waited for; where main takes an outdated branch, it is left alone.
func TestATakeUpBehindAMainThatRefusesOutdatedIsBroughtLevel(t *testing.T) {
	x, pr := takingUp(t)
	x.f.statuses["h1"] = []forgejo.Status{{Context: "CI / build (pull_request)", Status: "success"}}
	x.f.behind["h1"] = 1
	x.look()
	if len(x.f.updated) != 0 {
		t.Fatalf("updated where main takes an outdated branch: %q", x.f.updated)
	}
	x.f.outdated["o/picker"] = true
	x.look()
	x.look()
	if x.problem != "" || strings.Join(x.f.updated, "|") != "o/picker#72" || len(x.f.dispatched) != 1 {
		t.Fatalf("%q %q %q", x.problem, x.f.updated, x.f.dispatched)
	}
	pr.Head.SHA = "h2"
	x.f.behind["h2"] = 0
	x.look()
	if len(x.f.updated) != 1 {
		t.Fatalf("updated a level head: %q", x.f.updated)
	}
}

// A take-up that merges between its read and its update, deleting its branch, is not
// told; one still open whose update fails is.
func TestATakeUpThatMergesAsItIsUpdatedIsNotTold(t *testing.T) {
	x, pr := takingUp(t)
	x.f.statuses["h1"] = []forgejo.Status{{Context: "CI / build (pull_request)", Status: "success"}}
	x.f.behind["h1"] = 1
	x.f.outdated["o/picker"] = true
	x.f.onUpdate = func() error {
		pr.State = "closed"
		return errors.New("branch does not exist [name: deps/5106]")
	}
	x.look()
	if x.problem != "" || len(x.f.updated) != 1 {
		t.Fatalf("%q %q", x.problem, x.f.updated)
	}
	x, _ = takingUp(t)
	x.f.statuses["h1"] = []forgejo.Status{{Context: "CI / build (pull_request)", Status: "success"}}
	x.f.behind["h1"] = 1
	x.f.outdated["o/picker"] = true
	x.f.onUpdate = func() error { return errors.New("try again") }
	x.look()
	if !(strings.Contains(x.problem, "**Dependency update behind**") && strings.Contains(x.problem, "| update PR | picker https://picker/pulls/72 |") && strings.Contains(x.problem, "try again")) {
		t.Fatal(x.problem)
	}
}

func TestAPushTriggerForAnotherBranchIsNotStarted(t *testing.T) {
	x := newDelivery(t, "o/mail")
	x.release("o/mail", "v0.1.0", "old", -900, false)
	x.f.files["o/mail@main:.forgejo/workflows/ci.yml"] = "on:\n  push:\n    branches: [release]\n  workflow_dispatch:\n\npermissions:\n  contents: write\njobs: {}\n"
	x.f.files["o/mail@main:.forgejo/workflows/lint.yml"] = "on:\n  pull_request:\njobs: {}\n"
	x.look()
	if !x.d.Done || x.problem != "" || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q %q", x.d, x.problem, x.f.dispatched)
	}
}

func TestPushRunsOnReadsTheBranchFilters(t *testing.T) {
	for on, want := range map[string]bool{
		"on: push":                                                  true,
		"on: [pull_request, push]":                                  true,
		"on:\n  push:\n  workflow_dispatch:":                        true,
		"on:\n  push:\n    branches: [main]":                        true,
		"on:\n  push:\n    branches: [release]":                     false,
		"on:\n  push:\n    branches:\n      - 'rel*'\n      - main": true,
		"on:\n  push:\n    branches: ['feature/**']":                false,
		"on:\n  push:\n    branches-ignore: [main]":                 false,
		"on:\n  push:\n    branches-ignore: [release]":              true,
		"on:\n  push:\n    tags: ['v*']":                            false,
		"on:\n  push:\n    paths: [go.mod]":                         true,
		"on:\n  pull_request:\n  workflow_dispatch:":                false,
	} {
		if got := pushRunsOn(on, "main"); got != want {
			t.Errorf("pushRunsOn(main) = %v for:\n%s", got, on)
		}
	}
	if !pushRunsOn("on:\n  push:\n    branches: ['feature/**']", "feature/a/b") || pushRunsOn("on:\n  push:\n    branches: ['feature/*']", "feature/a/b") {
		t.Error("* crosses a / or ** doesn't")
	}
}

// An open PR's CI that failed outside the change, a take-up or a pin PR during a network
// outage, is rerun on its head, whether or not strip-owner follows it (AHT-154).
func TestAnOpenPRsFailedCIIsRerunOnItsHead(t *testing.T) {
	x := newDelivery(t, "o/tool")
	open := &forgejo.PR{Number: 7, State: "open"}
	open.Head.SHA = "h1"
	x.f.numbered = map[string]*forgejo.PR{"o/tool#7": open}
	x.f.statuses["h1"] = []forgejo.Status{{Context: "ci / changes (pull_request)", Status: "success", TargetURL: "/o/tool/actions/runs/29/jobs/0"},
		{Context: "ci / build (pull_request)", Status: "failure", TargetURL: "/o/tool/actions/runs/30/jobs/1"}}
	x.f.actionRuns[29] = forgejo.Run{ID: 899, Status: "success"}
	x.f.actionRuns[30] = forgejo.Run{ID: 900, Status: "failure"}
	l := Look{Forge: x.f, Now: func() time.Time { return time.Unix(x.now, 0) }}
	ran, err := l.RerunOpen(x.n, "the router rebooted mid-job")
	if err != nil || len(ran) != 1 || ran[0] != "https://forgejo.romaine.life/o/tool/actions/runs/30" || len(x.f.reran) != 1 || x.f.reran[0] != 900 {
		t.Fatalf("%q %v reran %v", ran, err, x.f.reran)
	}

	x.f.statuses["h1"][1].Status = "success"
	if _, err := l.RerunOpen(x.n, "again"); err == nil || !strings.Contains(err.Error(), "no failed run on its head h1") || len(x.f.reran) != 1 {
		t.Fatalf("a passing head was rerun: %v %v", err, x.f.reran)
	}
	x.f.statuses["h1"][1].Status = "failure"
	for name, c := range map[string]struct {
		change func()
		why    string
	}{
		"merged":     {func() { open.Merged, open.State = true, "closed" }, "merged"},
		"closed":     {func() { open.Merged, open.State = false, "closed" }, "closed"},
		"no reason":  {func() { open.State = "open" }, "say why"},
		"GitHub PR":  {func() { x.n.Host = "" }, "only a Forgejo PR"},
		"no such PR": {func() { x.n.Host, x.n.Number = forgejo.Host, 8 }, "not found"},
	} {
		x.n.Host, x.n.Number, open.Merged, open.State = forgejo.Host, 7, false, "open"
		c.change()
		why := "the router rebooted"
		if name == "no reason" {
			why = " "
		}
		if _, err := l.RerunOpen(x.n, why); err == nil || !strings.Contains(err.Error(), c.why) || len(x.f.reran) != 1 {
			t.Errorf("%s: %v reran %v", name, err, x.f.reran)
		}
	}
}

// What strip-owner recorded of the release doesn't decide a rerun: a merged PR it never
// followed has none, and a status no run posts (a release's own "Release assets/<tag>",
// left pending when it failed) reads as running. The failed run on the merge commit does.
func TestTheFailedRunDecidesARerunNotTheRecordedReleaseState(t *testing.T) {
	for _, recorded := range []string{"", records.CheckRunning} {
		x := newDelivery(t, "o/tool")
		x.n.Release = recorded
		x.f.statuses["m1"] = []forgejo.Status{{Context: "Release assets/v0.1.93", Status: "pending"}, runStatus("Suite release / finalize (push)", "failure", 19)}
		x.f.actionRuns[19] = forgejo.Run{ID: 6752, Workflow: "release/ci.yml", Status: "failure"}
		if ran, err := x.rerun("draft read 404"); err != nil || len(ran) != 1 || len(x.f.reran) != 1 {
			t.Fatalf("recorded %q: %q %v %v", recorded, ran, err, x.f.reran)
		}
	}
}

// A merged PR whose release run passed and released nothing (the suites judged its push
// unchanged) is released on the session's word by starting the repo's release workflow on
// the branch, which then releases the head, and is followed to the release holding it.
// at's README PR merged while v0.1.11 was unusable, signed without its tag (PIPT-37).
func TestAPassedRunThatReleasedNothingIsStartedOnTheSessionsWord(t *testing.T) {
	x := newDelivery(t, "o/at")
	x.f.topics = map[string][]string{"o/at": {"ci-powershell", "ci-release"}}
	x.n.Release = records.CheckPassed
	x.f.statuses["m1"] = []forgejo.Status{runStatus("Suite release / scope (push)", "success", 801)}
	x.now += 60
	ran, err := x.rerun("v0.1.11's signature has no tag; home-sync refuses it")
	if err != nil || strings.Join(ran, "|") != "release/ci.yml on main" || strings.Join(x.f.dispatched, "|") != "o/at release/ci.yml main" {
		t.Fatalf("%q %v dispatched %v", ran, err, x.f.dispatched)
	}
	if got := x.d.Targets[0]; x.d.Done || got.Started != x.now || got.Run != "release/ci.yml" || got.Reran != x.now {
		t.Fatalf("not followed as a started run: %+v", x.d)
	}
	x.f.runs["o/at release/ci.yml"] = []forgejo.WorkflowRun{{Status: "success", HTMLURL: "https://forgejo.romaine.life/o/at/actions/runs/802"}}
	x.release("o/at", "v0.1.12", "m1", 300, false)
	x.now += 300
	x.look()
	if got := x.d.Targets[0]; got.Tag != "v0.1.12" || !got.Released || got.Unreleased != "" {
		t.Fatalf("the started release wasn't followed: %+v %q", x.d, x.problem)
	}
}

// Runs still going, or none at all, leave nothing to start.
func TestNothingIsStartedForARunStillGoingOrNoRun(t *testing.T) {
	for name, statuses := range map[string][]forgejo.Status{
		"still going": {runStatus("Suite release / scope (push)", "pending", 801)},
		"no run":      nil,
	} {
		x := newDelivery(t, "o/at")
		x.f.topics = map[string][]string{"o/at": {"ci-release"}}
		x.f.statuses["m1"] = statuses
		if ran, err := x.rerun("flake"); err == nil || len(ran) != 0 || len(x.f.dispatched) != 0 {
			t.Errorf("%s: %q %v %v", name, ran, err, x.f.dispatched)
		}
	}
}

// A downstream release left a draft by its failed run is told, not counted as releasing
// (FORGEJO-56: fzt-picker v0.1.148), and published, it moves on.
func TestADraftReleaseWhoseRunFailedIsTold(t *testing.T) {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/picker"}
	x.f.files["o/picker@main:.forgejo/workflows/dispatch.yml"] = "      modules: example.com/o/lib\n"
	x.f.files["o/picker@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
	x.look()
	x.f.files["o/picker@main:go.mod"] = "require example.com/o/lib v0.1.135\n"
	x.release("o/picker", "v0.1.87", "p2", 200, true)
	x.f.files["o/picker@v0.1.87:go.mod"] = "require example.com/o/lib v0.1.135\n"
	x.f.statuses["p2"] = []forgejo.Status{{Status: "failure", Context: "release / publish (push)", TargetURL: "/o/picker/actions/runs/426/jobs/3"}}
	x.now += 300
	x.look()
	if x.d.Targets[1].Released || !(strings.Contains(x.problem, "**Release unpublished**") && strings.Contains(x.problem, "| release | picker v0.1.87, still a draft |")) || !strings.Contains(x.problem, "/o/picker/actions/runs/426") {
		t.Fatalf("a draft whose run failed: %q %+v", x.problem, x.d.Targets[1])
	}
	x.f.statuses["p2"] = []forgejo.Status{{Status: "pending", Context: "release / publish (push)", TargetURL: "/o/picker/actions/runs/427/jobs/3"}}
	x.look()
	if x.problem != "" {
		t.Fatalf("a draft still being published is told: %q", x.problem)
	}
	x.f.releases["o/picker"][0].Draft = false
	x.look()
	if !x.d.Targets[1].Released {
		t.Fatalf("published, it isn't released: %+v", x.d.Targets[1])
	}
}

// A bump onto the main of a repo that runs nothing on a push, and keeps no release to
// start by hand, is its delivery, with no release time (fzt-emoji: the go suite alone,
// topic go-test-windows, and no .forgejo folder, FORGEJO-56). One whose push runs a
// release waits for it.
func TestATakeUpWhereNothingRunsOnAPushIsDeliveredAtItsMerge(t *testing.T) {
	for _, tc := range []struct {
		name      string
		topics    []string
		delivered bool
	}{
		{"nothing runs on a push", []string{"ci-go", "go-test-windows"}, true},
		{"a push releases", []string{"ci-go", "ci-release"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newDelivery(t, "o/lib")
			x.release("o/lib", "v0.1.135", "m1", 20, false)
			x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
			x.f.repos = []string{"o/emoji"}
			x.f.topics = map[string][]string{"o/emoji": tc.topics}
			x.f.files["o/emoji@main:go.mod"] = "require example.com/o/lib v0.1.134\n"
			x.look()
			if len(x.f.dispatched) != 0 || x.d.Done {
				t.Fatalf("%q %+v", x.f.dispatched, x.d)
			}
			x.f.files["o/emoji@main:go.mod"] = "require example.com/o/lib v0.1.135\n"
			x.now += 300
			x.look()
			if x.d.Done != tc.delivered || x.problem != "" || len(x.f.dispatched) != 0 {
				t.Fatalf("done %v, want %v: %+v %q %q", x.d.Done, tc.delivered, x.d.Targets, x.problem, x.f.dispatched)
			}
			emojiTimes := slices.IndexFunc(x.times, func(t records.Timing) bool { return t.Repo == "o/emoji" })
			if tc.delivered && (x.d.Targets[1].Unreleased != "" || emojiTimes >= 0) {
				t.Fatalf("a take-up with nothing to release: %+v, times %+v", x.d.Targets[1], x.times)
			}
		})
	}
}

// A config merge whose home-sync run waits behind the one before it has no job on its
// merge commit, so its other runs passing doesn't deliver it; once that run shows and
// fails or is cancelled, the delivery waits on a later home-sync run passing (AGT-57:
// shell-config-profile-home 602 was delivered while its home-sync run waited).
func TestAPushRunWithNoJobOnTheMergeYetIsWaitedFor(t *testing.T) {
	x := newDelivery(t, "o/home")
	x.f.files["o/home@main:.forgejo/workflows/home-sync.yml"] = "name: home-sync\non:\n  push:\n    branches: [main]\njobs: {}\n"
	x.f.files["o/home@main:.forgejo/workflows/docs.yml"] = "on:\n  push:\n    paths: ['docs/**']\njobs: {}\n"
	x.f.files["o/home@main:.forgejo/workflows/checks.yml"] = "name: Checks\non:\n  pull_request:\njobs: {}\n"
	x.n.Release = records.CheckPassed
	x.f.statuses["m1"] = []forgejo.Status{runStatus("Suite cluster-service / scope (push)", "success", 1837)}
	x.look()
	if x.d.Done || x.d.Targets[0].Released {
		t.Fatalf("delivered while its home-sync run hadn't shown: %+v", x.d)
	}
	x.n.Release = records.CheckFailed
	x.runOn("m1", 1836, "home-sync", deliveredJob("pcs", "failure"))
	x.f.history["o/home@main"] = []string{"m1"}
	x.look()
	if x.d.Done || x.problem == "" {
		t.Fatalf("a cancelled home-sync run was taken as delivery: %q %+v", x.problem, x.d)
	}
	x.f.history["o/home@main"] = []string{"c2", "m1"}
	x.runOn("c2", 1851, "home-sync", deliveredJob("pcs", "success"))
	x.look()
	if !x.d.Done {
		t.Fatalf("not delivered once a later home-sync run passed: %q %+v", x.problem, x.d)
	}
}

// A repo whose home PCs' home-sync runs in the default suite's push run (pipeline-templates
// PIPT-85) keeps no workflow of its own: the run waiting behind the one before it, its pcs
// job with no status yet, holds the delivery as AGT-57's own workflow did, until it's over.
func TestTheDefaultSuitePushRunIsWaitedFor(t *testing.T) {
	x := newDelivery(t, "o/home")
	x.n.Release = records.CheckPassed
	x.f.statuses["m1"] = []forgejo.Status{runStatus("Suite default / scope (push)", "success", 1837)}
	x.f.actionRuns[1837] = forgejo.Run{Workflow: "default/ci.yml", CommitSHA: "m1", Status: "waiting", Event: "push"}
	x.f.actionRuns[1836] = forgejo.Run{Workflow: "default/ci.yml", CommitSHA: "m1", Status: "running", Event: "pull_request"}
	x.look()
	if x.d.Done || x.d.Targets[0].Released {
		t.Fatalf("delivered while its default suite push run waited: %+v", x.d)
	}
	x.f.actionRuns[1837] = forgejo.Run{Workflow: "default/ci.yml", CommitSHA: "m1", Status: "success", Event: "push"}
	x.f.statuses["m1"] = append(x.f.statuses["m1"], runStatus("Suite default / pcs (push)", "success", 1837))
	x.look()
	if !x.d.Done {
		t.Fatalf("not delivered once its default suite push run passed: %q %+v", x.problem, x.d)
	}
}

func TestWorkflowTitleIsItsNameOrItsFile(t *testing.T) {
	if got := workflowTitle("name: 'home-sync' # shown\non:\n  push:\n", "h.yml"); got != "home-sync" {
		t.Fatal(got)
	}
	if got := workflowTitle("on:\n  push:\njobs:\n  a:\n    name: x\n", "ci.yml"); got != "ci.yml" {
		t.Fatal(got)
	}
}

// An app's release is installed once every home PC it targets has said so on the
// activity topic, not only this one: the install waits for each PC not checked out, a PC
// that failed or is checked out ends its wait with that, and the delivered post lists
// each PC's result, with the release a PC that didn't take it still runs (AGT-67).
func TestAnInstallWaitsForEveryPCAndThePostListsEach(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.f.files["romaine-life/shell-config-profile-home@main:machine/state.json"] = `{"machines": {"nelsonpc": {}, "upstairspc": {"forgejoRunner": {"name": "u"}}, "treadmill": {}, "nelsonlaptop": {}}}`
	x.f.files["romaine-life/pipeline-templates@main:home-sync/checked-out.json"] = `["nelsonlaptop"]`
	var reports []PCReport
	l := func() {
		x.t.Helper()
		look := Look{Forge: x.f, Installed: func() (map[string]Install, error) { return x.installed, nil },
			Usual: func(string, string) int64 { return 0 }, Now: func() time.Time { return time.Unix(x.now, 0) },
			PCReports: func(tool string, since int64) ([]PCReport, error) {
				if tool != "tool" {
					t.Fatalf("reports read for %q", tool)
				}
				var out []PCReport
				for _, r := range reports {
					if r.At >= since {
						out = append(out, r)
					}
				}
				return out, nil
			}}
		var err error
		if x.d, x.problem, _, err = look.Advance(x.n, x.d); err != nil {
			t.Fatal(err)
		}
	}
	reports = []PCReport{{PC: "treadmill", Version: "v1.0.3", At: merged - 3600}, {PC: "nelsonlaptop", Version: "v1.0.2", At: merged - 7200}}
	x.release("o/tool", "v1.0.4", "m2", 30, false)
	x.f.history["o/tool@m2"] = []string{"m2", "m1"}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.4"}
	x.now += 60
	l()
	if x.d.Done {
		t.Fatalf("installed before any PC said so: %+v", x.d)
	}
	if got := x.d.Doing(func(string, string) int64 { return 0 }); got != "installing tool v1.0.4 on nelsonpc, treadmill, upstairspc" {
		t.Fatal(got)
	}
	reports = append(reports,
		PCReport{PC: "nelsonpc", Version: "v1.0.4", At: x.now + 30},
		PCReport{PC: "upstairspc", Failed: "download: HTTP 502\nmore", At: x.now + 40})
	x.now += 60
	l()
	if x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing tool v1.0.4 on treadmill" {
		t.Fatalf("%+v", x.d)
	}
	reports = append(reports, PCReport{PC: "treadmill", Failed: "an older failure", At: x.now - 600},
		PCReport{PC: "treadmill", Version: "v1.0.4", At: x.now + 50})
	x.now += 60
	l()
	// A PC that failed holds the delivery: Release complete is said only once every
	// targeted PC has the release (AGT-84).
	if x.d.Done || !strings.Contains(x.problem, "**Install failed**") || !strings.Contains(x.problem, "| upstairspc | didn't take it |") ||
		!strings.Contains(x.problem, "| upstairspc failed | download: HTTP 502 |") ||
		!strings.Contains(x.problem, "| waiting for | tool v1.0.4 or later on each PC above |") || strings.Contains(x.problem, "treadmill") {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	reports = append(reports, PCReport{PC: "upstairspc", Version: "v1.0.4", At: x.now + 50})
	x.now += 60
	l()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	got := x.post()
	for _, want := range []string{
		"| nelsonlaptop | tool: checked out, runs v1.0.2 |",
		"| nelsonpc | tool v1.0.4 |",
		"| treadmill | tool v1.0.4 |",
		"| upstairspc | tool v1.0.4 |",
		"| install tool |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
}

// Only a PC the app's manifest at the release tag targets installs it, so only those are
// waited for and listed: forgejo-runner targets the PC that runs the runner. A manifest
// naming no targets, or a release without one, is every home PC; but a release without one
// is home-sync's to install, which puts the Forgejo runner only on a PC that runs one.
func TestOnlyTheManifestsTargetsAreWaitedFor(t *testing.T) {
	x := newDelivery(t, "o/runner")
	x.f.files["romaine-life/shell-config-profile-home@main:machine/state.json"] = `{"machines": {"nelsonpc": {}, "upstairspc": {"forgejoRunner": {"name": "u"}}, "treadmill": {}}}`
	x.f.files["o/runner@v2:at-app.json"] = string([]byte{0xEF, 0xBB, 0xBF}) + `{"schema": 1, "apps": {"forgejo-runner": {"assets": {"r.exe": "r.exe"}, "entry": "r.exe", "targets": ["UpstairsPC"]}, "other": {"assets": {"o.exe": "o.exe"}, "entry": "o.exe"}}}`
	for _, c := range []struct {
		tag, tool string
		want      []string
	}{
		{"v2", "forgejo-runner", []string{"upstairspc"}},
		{"v2", "other", []string{"nelsonpc", "treadmill", "upstairspc"}},
		{"v1", "forgejo-runner", []string{"upstairspc"}},
		{"v1", "other", []string{"nelsonpc", "treadmill", "upstairspc"}},
	} {
		pcs, away, err := Look{Forge: x.f}.pcs("o/runner", c.tag, c.tool)
		if err != nil || !slices.Equal(pcs, c.want) || len(away) != 0 {
			t.Errorf("%s %s: %q %q %v, want %q", c.tool, c.tag, pcs, away, err, c.want)
		}
	}
	// A manifest at-update can't read is refused on every PC, each saying why in the
	// release run's delivery, so every PC is waited for (chrome-tab v0.1.0, AGT-84).
	x.f.files["o/runner@v3:at-app.json"] = `{"apps": `
	if pcs, _, err := (Look{Forge: x.f}).pcs("o/runner", "v3", "forgejo-runner"); err != nil || !slices.Equal(pcs, []string{"nelsonpc", "treadmill", "upstairspc"}) {
		t.Errorf("an unreadable manifest: %q %v", pcs, err)
	}
}

// at-update's word of an app on the activity topic: an upgrade names the release in to,
// an install in its subject, and a failed step installing it starts "tool <name>: "
// (at-update's report.Events). home-sync installs no app (AHT-231), so its word is not read.
func TestPCReportOfReadsAtUpdatesWord(t *testing.T) {
	for _, c := range []struct {
		source, machine, action, typ, name, to, reason string
		want                                           PCReport
		ok                                             bool
	}{
		{"at-update", "treadmill", "upgraded", "tool", "tool", "v1.0.4", "", PCReport{PC: "treadmill", Version: "v1.0.4", At: 5}, true},
		{"at-update", "treadmill", "installed", "tool", "tool v1.0.4", "", "", PCReport{PC: "treadmill", Version: "v1.0.4", At: 5}, true},
		{"at-update", "treadmill", "failed", "machine", "treadmill", "", "tool tool: HTTP 502", PCReport{PC: "treadmill", Failed: "HTTP 502", At: 5}, true},
		{"at-update", "treadmill", "failed", "machine", "treadmill", "", "tool toolbox: HTTP 502", PCReport{}, false},
		{"at-update", "treadmill", "upgraded", "tool", "toolbox", "v2", "", PCReport{}, false},
		{"at-update", "", "upgraded", "tool", "tool", "v1.0.4", "", PCReport{}, false},
		{"home-sync", "treadmill", "upgraded", "tool", "tool", "v1.0.4", "", PCReport{}, false},
		{"home-sync", "treadmill", "failed", "machine", "treadmill", "", "tool tool: HTTP 502", PCReport{}, false},
		{"homesvc", "treadmill", "upgraded", "tool", "tool", "v1.0.4", "", PCReport{}, false},
	} {
		got, ok := PCReportOf(c.source, c.machine, c.action, c.typ, c.name, c.to, c.reason, 5, "tool")
		if got != c.want || ok != c.ok {
			t.Errorf("%+v: %+v %v", c, got, ok)
		}
	}
}

// A release whose run runs at-update on every PC it targets (the release suite with the
// app topic) says so in its step's facts, which a failure notice carries in its Claude
// rows, so a session never guesses how the release reaches the PCs (AHT-221). home-sync's
// old topic delivers nothing (AHT-231).
func TestAnAppReleaseSaysItRunsAtUpdateOnEveryPC(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.f.topics = map[string][]string{"o/tool": {"ci-go", "ci-release", "app", "release-go"}}
	x.n.Release = records.CheckRunning
	x.look()
	if does := x.d.Targets[0].Does(); !strings.HasPrefix(does, "the release run on tool's main publishes its release, then runs at-update on every home PC its at-app.json targets") {
		t.Fatal(does)
	}
	if !x.d.Targets[0].Delivers || x.d.Targets[0].Job != records.JobDeliver {
		t.Fatalf("%+v", x.d.Targets[0])
	}
	for topics, want := range map[string]string{"app": records.JobDeliver, "home-sync": "", "app home-sync": records.JobDeliver,
		"release-go": "", "app release-module": "", "home-sync release-module": ""} {
		x := newDelivery(t, "o/tool")
		x.f.topics = map[string][]string{"o/tool": append([]string{"ci-go", "ci-release"}, strings.Fields(topics)...)}
		x.n.Release = records.CheckRunning
		x.look()
		if got := x.d.Targets[0]; got.Job != want || got.Delivers != (want != "") {
			t.Errorf("topics %s: delivers %v by job %q, want %q", topics, got.Delivers, got.Job, want)
		}
	}
}

func (f *forge) Jobs(_ string, runID int64) ([]forgejo.Job, error) { return f.jobs[runID], nil }

// Job is a job of jobs by its id, with the steps a test gave it: its latest attempt's.
func (f *forge) Job(_ string, id int64) (*forgejo.Job, error) {
	for _, jobs := range f.jobs {
		for _, j := range jobs {
			if j.ID == id {
				return &j, nil
			}
		}
	}
	return nil, forgejo.ErrNotFound
}
func (f *forge) JobLog(_ string, id, _ int64) ([]byte, error) {
	log, ok := f.logs[id]
	if !ok {
		return nil, forgejo.ErrNoLog
	}
	return []byte(log), nil
}

// A PC that never says it installed a release (off, and not checked out) ends the install
// once the release run's delivery job has ended, named with what that job last said of it,
// rather than holding the delivery forever (AGT-79: nelsonlaptop off for at-claude v0.1.289).
// A PC the app's manifest doesn't target (upstairspc here) is neither waited for nor listed.
// The job's end is its own state among the run's jobs, never the commit status, which the
// suite's skipped pcs job shares with it (SES-318).
func TestAnInstallEndsWithTheReleaseRunsDelivery(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.f.topics = map[string][]string{"o/tool": {"ci-go", "ci-release", "app", "release-go"}}
	x.f.files["romaine-life/shell-config-profile-home@main:machine/state.json"] = `{"machines": {"nelsonpc": {}, "nelsonlaptop": {}, "treadmill": {}, "upstairspc": {}}}`
	x.f.files["o/tool@v1.0.4:at-app.json"] = `{"schema": 1, "apps": {"tool": {"assets": {"tool.exe": "tool.exe"}, "entry": "tool.exe", "targets": ["nelsonpc", "nelsonlaptop", "treadmill"]}}}`
	x.f.files["romaine-life/pipeline-templates@main:home-sync/checked-out.json"] = `[]`
	x.f.tags["o/tool"] = []forgejo.Tag{{Name: "v1.0.4"}}
	x.f.tags["o/tool"][0].Commit.SHA = "m2"
	x.f.statuses["m2"] = []forgejo.Status{runStatus("Suite release / deliver (push)", "failure", 1804), runStatus("CI / test (push)", "success", 1803)}
	x.f.actionRuns[1803] = forgejo.Run{ID: 98}
	x.f.actionRuns[1804] = forgejo.Run{ID: 99}
	x.f.jobs = map[int64][]forgejo.Job{98: {{ID: 3, Name: "test", Status: "success"}},
		99: {{ID: 5, Name: "pcs", Status: "skipped"}, {ID: 6, Name: "finalize", Status: "blocked"}, {ID: 7, Name: "deliver", Status: "running"}}}
	x.f.logs = map[int64]string{7: "2026-11-29T09:50:31.1191234Z nelsonpc: 2026-11-29T01:50:31 info run started\n" +
		"2026-11-29T09:50:41.0000000Z nelsonlaptop: ssh: connect to host 100.100.110.91 port 22: Connection timed out\r\n" +
		"2026-11-29T09:51:10.0000000Z nelsonpc: Upgraded tool tool from v1.0.3 to v1.0.4\n" +
		"2026-11-29T09:51:20.0000000Z treadmill: waiting for the run already in progress\n" +
		"2026-11-29T09:51:21.0000000Z treadmill: up to date\n" +
		"2026-11-29T09:52:30.0000000Z nelsonlaptop: not reachable, and it isn't checked out (home-sync/checked-out.json)\n"}
	reports := []PCReport{}
	l := func() {
		x.t.Helper()
		look := Look{Forge: x.f, Installed: func() (map[string]Install, error) { return x.installed, nil },
			Usual: func(string, string) int64 { return 0 }, Now: func() time.Time { return time.Unix(x.now, 0) },
			PCReports: func(string, int64) ([]PCReport, error) { return reports, nil }}
		var err error
		if x.d, x.problem, _, err = look.Advance(x.n, x.d); err != nil {
			t.Fatal(err)
		}
	}
	x.release("o/tool", "v1.0.4", "m2", 30, false)
	x.f.history["o/tool@m2"] = []string{"m2", "m1"}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.4"}
	x.now += 60
	reports = append(reports, PCReport{PC: "nelsonpc", Version: "v1.0.4", At: x.now})
	l()
	if !x.d.Targets[0].Delivers || x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing tool v1.0.4 on nelsonlaptop, treadmill" {
		t.Fatalf("ended while the release run's delivery ran: %+v", x.d)
	}
	x.f.statuses["m2"][0].Status = "pending"
	x.f.jobs[99][2].Status = "failure"
	x.now += 60
	l()
	// The job has ended, so no PC is waited for; the one it couldn't reach is told, and
	// holds the delivery until it takes the release (AGT-84).
	if x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing tool v1.0.4" ||
		!strings.Contains(x.problem, "| nelsonlaptop failed | not reachable, and it isn't checked out (home-sync/checked-out.json) |") ||
		!strings.Contains(x.problem, "| run | [run 1804](https://forgejo.romaine.life/o/tool/actions/runs/1804), job deliver |") ||
		!strings.Contains(x.problem, "`pull-request rerun https://forgejo.romaine.life/o/tool/actions/runs/1804 --job deliver`") {
		t.Fatalf("a PC the release run couldn't reach: %+v %q", x.d, x.problem)
	}
	reports = append(reports, PCReport{PC: "nelsonlaptop", Version: "v1.0.4", At: x.now + 30})
	x.now += 60
	l()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("still waiting once every PC took it: %+v %q", x.d, x.problem)
	}
	got := x.post()
	for _, want := range []string{
		"| nelsonpc | tool v1.0.4 |",
		"| treadmill | tool v1.0.4 |",
		"| nelsonlaptop | tool v1.0.4 |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "upstairspc") {
		t.Errorf("a PC the manifest doesn't target is listed:\n%s", got)
	}
}

// A commit status two jobs share said a delivery failed when the job had passed, and
// every PC read "install failed" having installed it (SES-318): the job's own state says
// it passed, so a PC with no word of its own has the release, and the per-PC lines are
// the log of the job that ran, not the skipped one's.
func TestADeliveryIsReadFromTheJobThatRan(t *testing.T) {
	x := newDelivery(t, "o/tool")
	x.f.topics = map[string][]string{"o/tool": {"ci-go", "ci-release", "app", "release-go"}}
	x.f.files["romaine-life/shell-config-profile-home@main:machine/state.json"] = `{"machines": {"nelsonpc": {}, "treadmill": {}, "upstairspc": {}}}`
	x.f.files["romaine-life/pipeline-templates@main:home-sync/checked-out.json"] = `[]`
	x.f.tags["o/tool"] = []forgejo.Tag{{Name: "v1.0.4"}}
	x.f.tags["o/tool"][0].Commit.SHA = "m2"
	x.f.statuses["m2"] = []forgejo.Status{runStatus("Suite release / deliver (push)", "failure", 1804)}
	x.f.actionRuns[1804] = forgejo.Run{ID: 99}
	x.f.jobs = map[int64][]forgejo.Job{99: {{ID: 5, Name: "deliver", Status: "skipped"}, {ID: 6, Name: "publish", Status: "success"}, {ID: 7, Name: "deliver", Status: "success"}}}
	x.f.logs = map[int64]string{5: "treadmill: not reachable, and it isn't checked out (home-sync/checked-out.json)\n",
		7: "2026-11-29T09:51:10.0000000Z nelsonpc: Upgraded tool tool from v1.0.3 to v1.0.4\n2026-11-29T09:51:21.0000000Z treadmill: up to date\n"}
	x.release("o/tool", "v1.0.4", "m2", 30, false)
	x.f.history["o/tool@m2"] = []string{"m2", "m1"}
	x.installed["o/tool"] = Install{Tool: "tool", Repo: "o/tool", Tag: "v1.0.4"}
	x.now += 60
	look := Look{Forge: x.f, Installed: func() (map[string]Install, error) { return x.installed, nil },
		Usual: func(string, string) int64 { return 0 }, Now: func() time.Time { return time.Unix(x.now, 0) },
		PCReports: func(string, int64) ([]PCReport, error) { return nil, nil }}
	var err error
	if x.d, x.problem, _, err = look.Advance(x.n, x.d); err != nil {
		t.Fatal(err)
	}
	if !x.d.Done || x.d.Targets[0].Job != records.JobDeliver {
		t.Fatalf("still waiting once the deliver job passed: %+v", x.d)
	}
	got, _, _ := strings.Cut(x.post(), records.ForClaude)
	for _, want := range []string{"| nelsonpc | tool v1.0.4 |", "| treadmill | tool v1.0.4 |", "| upstairspc | tool v1.0.4 |"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "failed") {
		t.Errorf("a passed delivery reads as failed:\n%s", got)
	}
}

// A release run whose log can't be read still ends the wait, saying so. The delivery job
// is the one of the name its repo's topic gives it that ran: never a skipped one, and
// deliver where a delivery kept no name.
func TestDeliverySaidWithNoLog(t *testing.T) {
	f := &forge{}
	if said := deliveryWords((Look{Forge: f}).deliveryLog("o/tool", 4), []string{"nelsonpc"}, "tool", "o/tool"); len(said) != 0 {
		t.Fatalf("%v", said)
	}
	jobs := []forgejo.Job{{ID: 1, Name: "deliver", Status: "skipped"}, {ID: 2, Name: "mypcs", Status: "success"}, {ID: 3, Name: "home-sync / pcs", Status: "running"}, {ID: 4, Name: "deliver", Status: "success"}}
	for name, want := range map[string]int64{records.JobDeliver: 4, "": 4} {
		if job, ok := deliveryJob(&records.Target{Job: name}, jobs); !ok || job.ID != want {
			t.Errorf("job %q: %+v %v, want %d", name, job, ok, want)
		}
	}
	if job, ok := deliveryJob(&records.Target{Job: records.JobDeliver}, jobs[:3]); ok {
		t.Errorf("a skipped job is the delivery: %+v", job)
	}
}

// Only the release run's own word of not reaching a PC is a failure: a PC whose run
// printed anything else ran at-update to the end (AGT-79: "failed: up to date").
func TestGaveUpIsOnlyTheJobsOwnWord(t *testing.T) {
	for line, want := range map[string]bool{
		"not reachable, and it isn't checked out (home-sync/checked-out.json)": true,
		"still not reachable 3 minutes after its wake packet":                  true,
		"SSH exit 1": true,
		"up to date": false,
		"Upgraded tool at-claude from v0.1.288 to v0.1.289 (a new release was published)": false,
		"": false,
	} {
		if gaveUp(line) != want {
			t.Errorf("gaveUp(%q) != %v", line, want)
		}
	}
}

// deliveredJob is a job of a run as Forgejo's jobs list gives it, with the delivered output it
// reported, if any.
func deliveredJob(name, status string, delivered ...string) forgejo.Job {
	j := forgejo.Job{Name: name, Status: status}
	if len(delivered) > 0 {
		j.Outputs = map[string]string{deliveredOutput: delivered[0]}
	}
	return j
}

// runOn puts run number of workflow on sha, with its jobs, as Forgejo's runs and jobs
// lists give them, and the statuses its jobs write on the commit. The run's status is its
// jobs': running while one is, else failed where one failed, else success.
func (x *delivery) runOn(sha string, number int, workflow string, jobs ...forgejo.Job) {
	status := "success"
	for _, j := range jobs {
		switch {
		case !jobOver(j.Status):
			status = "running"
		case (j.Status == "failure" || j.Status == "cancelled") && status != "running":
			status = "failure"
		}
	}
	id := int64(100000 + number)
	x.f.actionRuns[number] = forgejo.Run{ID: id, Workflow: workflow, CommitSHA: sha, Status: status, Event: "push"}
	x.f.jobs[id] = jobs
	kept := slices.DeleteFunc(x.f.statuses[sha], func(s forgejo.Status) bool { return runNumber(s) == number })
	for i, j := range jobs {
		state := j.Status
		if !jobOver(state) {
			state = "pending"
		}
		kept = append(kept, forgejo.Status{Context: workflow + " / " + j.Name + " (push)", Status: state,
			TargetURL: fmt.Sprintf("/%s/actions/runs/%d/jobs/%d", x.n.Repo, number, i)})
	}
	x.f.statuses[sha] = kept
}
