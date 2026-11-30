package pr

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// The release runs strip-owner misread on 2026-11-29 (AGT-81, AGT-84), as Forgejo answered
// for them: each run's workflow, event, commit and state, each job's state, and the lines
// its deliver job printed for each PC (pull-request logs <run> --job deliver).

// releaseSuiteJobs are the jobs of pipeline-templates' release suite, as a run of
// release/ci.yml names them in its commit's statuses.
var releaseSuiteJobs = []string{"scope", "module", "reserve", "build (go, ubuntu-latest) (, go, false, ubuntu-latest, , go)",
	"finalize", "deliver", "deliver-prune", "publish", "check-build (go, ubuntu-latest) (, go, false, ubuntu-latest, , go)",
	"check-package", "deploy-image", "reused-checks"}

// suiteStatuses are the statuses a run of the release suite leaves on its commit, each job
// in state with description: Forgejo fails each job of a run it cancelled before any job
// started, "Has been cancelled".
func suiteStatuses(repo string, run int, event, state, description string) []forgejo.Status {
	var out []forgejo.Status
	for i, job := range releaseSuiteJobs {
		out = append(out, forgejo.Status{Context: "Suite release / " + job + " (" + event + ")", Status: state, Description: description,
			TargetURL: fmt.Sprintf("/%s/actions/runs/%d/jobs/%d", repo, run, i)})
	}
	return out
}

// releaseSuiteRun is a run's jobs, each cancelled before a runner took it (no task) where
// it never ran, the deliver job in deliver with a task where it did.
func releaseSuiteRun(deliver string, task int64, id int64) []forgejo.Job {
	var jobs []forgejo.Job
	for i, name := range releaseSuiteJobs {
		j := forgejo.Job{ID: id*100 + int64(i), Name: name, Status: "cancelled"}
		if task != 0 {
			j.Status, j.TaskID = "success", task+int64(i)
		}
		if name == "deliver" {
			j.Status = deliver
			if deliver == "waiting" {
				j.TaskID = 0
			}
		}
		jobs = append(jobs, j)
	}
	return jobs
}

const homePCs = `{"machines": {"nelsonpc": {}, "upstairspc": {}, "treadmill": {}, "nelsonlaptop": {}}}`

// A release run Forgejo cancelled before it started, because the next merge's run replaced
// it in its concurrency group, failed nothing: at-home-tools 635's run 3990, replaced by
// 3999 on #636's commit, which released v1.0.565, and 637's run 4032, replaced by 4041 on
// #640's, which released v1.0.568. strip-owner told each as Release failed (AGT-81); the
// replacing run is followed instead, and its release is the delivery.
func TestAReleaseRunReplacedByALaterMergesRunIsNoFailure(t *testing.T) {
	const repo = "romaine-life/at-home-tools"
	for _, c := range []struct {
		pr                   int
		merge, later, tag    string
		cancelled, replacing int
	}{
		{635, "5d87061d1fd216bffa0041830d1e99bf07c0ab49", "93dfe6258194571728f8cd17f54a7fdba7f6dc5c", "v1.0.565", 3990, 3999},
		{637, "d859ee3aedee18ee4f1d498f94c3ae6034948850", "d03eb11342d9248e21c47319bd8d63036fe46d43", "v1.0.568", 4032, 4041},
	} {
		t.Run(fmt.Sprint(c.pr), func(t *testing.T) {
			x := newDelivery(t, repo)
			x.n.Number, x.n.Merge = c.pr, c.merge
			// The run on its merge commit ended cancelled, which the strip reads as failed.
			x.n.Release = records.CheckFailed
			x.f.statuses[c.merge] = suiteStatuses(repo, c.cancelled, "push", "failure", "Has been cancelled")
			x.f.actionRuns[c.cancelled] = forgejo.Run{ID: int64(c.cancelled) + 100000, Workflow: "release/ci.yml", CommitSHA: c.merge, Status: "cancelled", Event: "push"}
			x.f.history[repo+"@main"] = []string{c.later, c.merge}
			x.f.statuses[c.later] = suiteStatuses(repo, c.replacing, "push", "pending", blockedJob)
			x.f.actionRuns[c.replacing] = forgejo.Run{ID: int64(c.replacing) + 100000, Workflow: "release/ci.yml", CommitSHA: c.later, Status: "running", Event: "push"}
			x.now = merged + 300
			x.look()
			if x.problem != "" || x.d.Done || x.d.Targets[0].Released {
				t.Fatalf("a run replaced by one still going is told: %q %+v", x.problem, x.d)
			}
			// The replacing run releases the later commit, which holds the merge.
			x.release(repo, c.tag, c.later, 500, false)
			x.f.history[repo+"@"+c.later] = []string{c.later, c.merge}
			r := x.f.actionRuns[c.replacing]
			r.Status = "success"
			x.f.actionRuns[c.replacing] = r
			x.now = merged + 900
			x.look()
			if x.problem != "" || !x.d.Done || x.d.Targets[0].Tag != c.tag {
				t.Fatalf("the replacing run's release isn't the delivery: %q %+v", x.problem, x.d)
			}
		})
	}
}

// Where the run replacing a cancelled one fails, that run's failure is told, not the
// cancelled one's.
func TestTheRunReplacingACancelledOneIsWhatFails(t *testing.T) {
	const repo = "romaine-life/at-home-tools"
	merge, later := "5d87061d1fd216bffa0041830d1e99bf07c0ab49", "93dfe6258194571728f8cd17f54a7fdba7f6dc5c"
	x := newDelivery(t, repo)
	x.n.Number, x.n.Merge = 635, merge
	x.n.Release = records.CheckFailed
	x.f.statuses[merge] = suiteStatuses(repo, 3990, "push", "failure", "Has been cancelled")
	x.f.actionRuns[3990] = forgejo.Run{ID: 103990, Workflow: "release/ci.yml", CommitSHA: merge, Status: "cancelled", Event: "push"}
	x.f.history[repo+"@main"] = []string{later, merge}
	x.f.statuses[later] = suiteStatuses(repo, 3999, "push", "failure", "Failing after 30s")
	x.f.actionRuns[3999] = forgejo.Run{ID: 103999, Workflow: "release/ci.yml", CommitSHA: later, Status: "failure", Event: "push"}
	x.look()
	if !strings.Contains(x.problem, "**Release failed**") || !strings.Contains(x.problem, "[run 3999](https://forgejo.romaine.life/romaine-life/at-home-tools/actions/runs/3999)") ||
		strings.Contains(x.problem, "3990") {
		t.Fatalf("%q", x.problem)
	}
}

// phone's run 52 on 070ac48 was cancelled before it started when run 53, which a
// workflow_dispatch started at the same commit, replaced it; 53 reserved v0.1.8 as a draft,
// published it and ran at-update on all four PCs, each upgrading from v0.1.7. A dispatched
// run writes no commit status, so the commit showed run 52 alone: strip-owner told
// "Release unpublished, failed run 52" while 53 published it, then Release complete with
// every PC "failed: the release run's at-update failed without saying why", read from 52's
// cancelled deliver job (AGT-81). Neither is said: 53 is the release run, and its deliver
// job says each PC took v0.1.8, whatever cleanup line follows.
func phoneRun53(t *testing.T, draft bool) *delivery {
	const repo, commit = "romaine-life/phone", "070ac48288c2653815eb24d58085e88716856786"
	x := newDelivery(t, repo)
	x.n.Number, x.n.Merge = 10, commit
	x.n.Release = records.CheckFailed
	x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"romaine-life/phone": {"suites": ["go", "release"], "topics": ["app", "release-go"]}}}`
	x.f.files[homeRepo+"@main:"+homeState] = homePCs
	x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
	x.f.files[repo+"@v0.1.8:at-app.json"] = `{"schema": 1, "apps": {"phone": {"assets": {"phone.exe": "phone.exe"}, "entry": "phone.exe", "registers": {"logs": ["%LOCALAPPDATA%\\phone\\phone.log"]}}}}`
	x.f.statuses[commit] = suiteStatuses(repo, 52, "push", "failure", "Has been cancelled")
	x.f.actionRuns[52] = forgejo.Run{ID: 1052, Workflow: "release/ci.yml", CommitSHA: commit, Status: "cancelled", Event: "push"}
	x.f.actionRuns[53] = forgejo.Run{ID: 1053, Workflow: "release/ci.yml", CommitSHA: commit, Status: "running", Event: "workflow_dispatch"}
	x.f.jobs = map[int64][]forgejo.Job{1052: releaseSuiteRun("cancelled", 0, 1052), 1053: releaseSuiteRun("waiting", 85000, 1053)}
	x.f.tags[repo] = []forgejo.Tag{{Name: "v0.1.8"}}
	x.f.tags[repo][0].Commit.SHA = commit
	x.installed[repo] = Install{Tool: "phone", Repo: repo, Tag: "v0.1.7"}
	// 53's reserve made the draft, which its publish job publishes.
	x.release(repo, "v0.1.8", commit, 300, draft)
	x.now = merged + 420
	return x
}

func TestARunDispatchedAtTheSameCommitPublishesTheDraft(t *testing.T) {
	x := phoneRun53(t, true)
	x.look()
	if x.problem != "" || x.d.Targets[0].Released {
		t.Fatalf("a draft its run is still publishing is told: %q %+v", x.problem, x.d.Targets[0])
	}
	x.f.releases["romaine-life/phone"][0].Draft = false
	x.look()
	if x.problem != "" || !x.d.Targets[0].Released {
		t.Fatalf("published, it isn't released: %q %+v", x.problem, x.d.Targets[0])
	}
}

func TestARunDispatchedAtTheSameCommitDeliversIt(t *testing.T) {
	x := phoneRun53(t, false)
	x.f.jobs[1053][5].Status, x.f.jobs[1053][5].TaskID = "running", 85075
	x.f.logs = map[int64]string{105305: "v0.1.8 is already published\n" +
		"2026-11-30T03:53:49.2320000Z nelsonpc: 2026-11-29T19:53:49.232-08:00 pid=48664 info run started\n" +
		"2026-11-30T03:53:50.2270000Z nelsonpc: 2026-11-29T19:53:50.227-08:00 pid=48664 info step name=\"app phone\" outcome=\"v0.1.7 -> v0.1.8\"\n" +
		"upstairspc: 2026-11-29T19:53:50.249-08:00 pid=36568 info step name=\"app phone\"\n"}
	x.now = merged + 500
	lookHearing(x, nil)
	if x.problem != "" || x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing phone v0.1.8 on nelsonlaptop, treadmill, upstairspc" {
		t.Fatalf("while 53 delivers, a PC its log says took it is still waited for: %q %+v", x.problem, x.d)
	}
	x.f.jobs[1053][5].Status = "success"
	x.f.logs[105305] += "treadmill: 2026-11-29T19:53:51.044-08:00 pid=14148 info step name=\"app phone\" outcome=\"v0.1.7 -> v0.1.8\"\n" +
		"upstairspc: 2026-11-29T19:53:50.639-08:00 pid=36568 info step name=\"app phone\" outcome=\"v0.1.7 -> v0.1.8\"\n" +
		"nelsonlaptop: 2026-11-29T19:53:50.990-08:00 pid=32716 info step name=\"app phone\" outcome=\"v0.1.7 -> v0.1.8\"\n" +
		"upstairspc: Upgraded tool phone from v0.1.7 to v0.1.8 (a new release was published)\n" +
		"upstairspc: Removed tool phone v0.1.7 (an older release nothing uses any more; the current one stays)\n" +
		"treadmill: Upgraded tool phone from v0.1.7 to v0.1.8 (a new release was published)\n" +
		"treadmill: Removed tool phone v0.1.7 (an older release nothing uses any more; the current one stays)\n" +
		"nelsonlaptop: Upgraded tool phone from v0.1.7 to v0.1.8 (a new release was published)\n" +
		"nelsonlaptop: Removed tool phone v0.1.7 (an older release nothing uses any more; the current one stays)\n" +
		"nelsonpc: Upgraded tool phone from v0.1.7 to v0.1.8 (a new release was published)\n" +
		"nelsonpc: Removed tool phone v0.1.7 (an older release nothing uses any more; the current one stays)\n"
	x.now = merged + 560
	lookHearing(x, nil)
	if x.problem != "" || !x.d.Done {
		t.Fatalf("53 delivered to every PC: %q %+v", x.problem, x.d)
	}
	got, _, _ := strings.Cut(x.post(), records.ForClaude)
	for _, pc := range []string{"nelsonpc", "upstairspc", "treadmill", "nelsonlaptop"} {
		if want := "| " + pc + " | phone v0.1.8 |"; !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "failed") {
		t.Errorf("a delivered release reads as failed:\n%s", got)
	}
}

// A PC's install result is the line of its at-update naming the app at the release, or
// its "up to date", never what surrounds it: an older release, or another app's, removed,
// or another app's error, which fails the PC's run (AGT-81: "failed: Removed tool
// gvoice-tui v0.1.73", "failed: up to date"). A PC its log says took the release is not
// waited for while the job still runs for the others (AGT-81: "Running late, installing
// fzt-automate v0.1.207 on nelsonpc" when it had it). A PC whose run failed is named with
// its at-update's own error, not the job's word of its exit.
func TestAPCsResultIsTheLineNamingTheApp(t *testing.T) {
	const repo = "romaine-life/guitar-tabs"
	x := newDelivery(t, repo)
	x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"romaine-life/guitar-tabs": {"suites": ["go", "release"], "topics": ["app", "release-go"]}}}`
	x.f.files[homeRepo+"@main:"+homeState] = homePCs
	x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
	x.f.tags[repo] = []forgejo.Tag{{Name: "v0.1.75"}}
	x.f.tags[repo][0].Commit.SHA = "m1"
	x.f.statuses["m1"] = suiteStatuses(repo, 61, "push", "pending", blockedJob)
	x.f.actionRuns[61] = forgejo.Run{ID: 961, Workflow: "release/ci.yml", CommitSHA: "m1", Status: "running", Event: "push"}
	x.f.jobs = map[int64][]forgejo.Job{961: releaseSuiteRun("running", 7000, 961)}
	x.f.logs = map[int64]string{96105: "nelsonpc: 2026-11-29T02:47:10.000-08:00 pid=1 info step name=\"app guitar-tabs\" outcome=\"v0.1.74 -> v0.1.75\"\n" +
		"nelsonpc: Upgraded tool guitar-tabs from v0.1.74 to v0.1.75 (a new release was published)\n" +
		"nelsonpc: Removed tool gvoice-tui v0.1.73 (an older release nothing uses any more; the current one stays)\n"}
	x.installed[repo] = Install{Tool: "guitar-tabs", Repo: repo, Tag: "v0.1.74"}
	x.release(repo, "v0.1.75", "m1", 300, false)
	x.now = merged + 400
	x.look()
	if x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing guitar-tabs v0.1.75 on nelsonlaptop, treadmill, upstairspc" {
		t.Fatalf("a PC its log says took it is waited for: %+v", x.d)
	}
	x.f.jobs[961][5].Status = "failure"
	x.f.logs[96105] += "treadmill: up to date\n" +
		"upstairspc: Upgraded tool guitar-tabs from v0.1.74 to v0.1.75 (a new release was published)\n" +
		"upstairspc: error: tool gvoice-tui: download: HTTP 502\n" +
		"upstairspc: at-update --task-run: at-update reported errors\n" +
		"nelsonlaptop: error: tool guitar-tabs: download: HTTP 502\n" +
		"nelsonlaptop: at-update --task-run: at-update reported errors\n" +
		"upstairspc: SSH exit 1\n" +
		"nelsonlaptop: SSH exit 1\n"
	x.now = merged + 500
	x.look()
	if x.d.Done || !strings.Contains(x.problem, "**Install failed**") || !strings.Contains(x.problem, "| nelsonlaptop | tool guitar-tabs: download: HTTP 502 |") {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
	for _, pc := range []string{"nelsonpc", "treadmill", "upstairspc"} {
		if strings.Contains(x.problem, "| "+pc+" |") {
			t.Errorf("%s took the release, yet is told as failed:\n%s", pc, x.problem)
		}
	}
	pcs := map[string]records.PCResult{}
	for _, r := range x.d.Targets[0].PCs {
		pcs[r.Name] = r
	}
	if pcs["nelsonpc"].Version != "v0.1.75" || pcs["treadmill"].Version != "v0.1.75" || pcs["upstairspc"].Version != "v0.1.75" {
		t.Errorf("%+v", pcs)
	}
}

// A PC the job couldn't reach that is checked out takes the release at its next run: it
// is away, not failed, even where the checked-out list strip-owner reads changed since.
func TestACheckedOutPCTheJobCouldntReachIsAway(t *testing.T) {
	words := deliveryWords("nelsonlaptop: checked out and not reachable, so it takes the release at its next at-update run\n"+
		"treadmill wake E8:FF:1E:D8:9B:FB: SSH exit 255\n"+
		"nelsonpc: still not reachable 3 minutes after its wake packet\n", []string{"nelsonlaptop", "treadmill", "nelsonpc"}, "tool")
	if w := words["nelsonlaptop"]; !w.away || w.failed != "" {
		t.Errorf("checked out: %+v", w)
	}
	if words["treadmill"].failed != "SSH exit 255" || words["nelsonpc"].failed != "still not reachable 3 minutes after its wake packet" {
		t.Errorf("%+v", words)
	}
	for text, want := range map[string]string{
		`2026-11-29T20:12:42.046-08:00 pid=79708 info step name="app phone" outcome="v0.1.9, unchanged"`: "v0.1.9",
		`info step name="app phone" outcome="v0.1.8 -> v0.1.9"`:                                          "v0.1.9",
		`info step name="app phone"`:               "",
		"Installed tool phone v0.1.0 (it is new)":  "v0.1.0",
		"Upgraded tool phone-helper from v1 to v2": "",
		"Removed tool phone v0.1.7 (an older release nothing uses any more; the current one stays)": "",
	} {
		if got := tookRelease(text, "phone"); got != want {
			t.Errorf("tookRelease(%q) = %q, want %q", text, got, want)
		}
	}
}

// A release its run delivers is complete only once every targeted PC has it, whether or
// not this PC ever installed the app (AGT-84): chrome-tab v0.1.0 (run 4) and browser-test
// v0.1.0 (run 5) were told complete while at-update refused them on every PC, and
// chrome-tab v0.1.2 (run 18) once it was published, before its deliver job began.
func TestAReleaseIsCompleteOnlyOnceItsRunDeliveredIt(t *testing.T) {
	for _, c := range []struct {
		repo, tag, manifest, why string
		run                      int
	}{
		{"romaine-life/chrome-tab", "v0.1.0", `{"schema": 1, "apps": {"chrome-tab": {"registers": {"logs": ["%LOCALAPPDATA%\chrome-tab\chrome-tab.log"]}}}}`,
			"romaine-life/chrome-tab at v0.1.0: at-app.json: invalid character 'c' in string escape code", 4},
		{"romaine-life/browser-test", "v0.1.0", `{"schema": 1, "apps": {"browser-test": {"registers": {"logs": ["%LOCALAPPDATA%\browser-test\browser-test.log"]}}}}`,
			`romaine-life/browser-test at v0.1.0: at-app.json: app browser-test: log "%LOCALAPPDATA%\browser-test\browser-test.log": a path from {current} or a %VAR%, inside it`, 5},
	} {
		t.Run(c.repo, func(t *testing.T) {
			x := newDelivery(t, c.repo)
			x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"` + c.repo + `": {"suites": ["go", "release"], "topics": ["app", "release-go"]}}}`
			x.f.files[homeRepo+"@main:"+homeState] = homePCs
			x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
			x.f.files[c.repo+"@"+c.tag+":at-app.json"] = c.manifest
			x.f.tags[c.repo] = []forgejo.Tag{{Name: c.tag}}
			x.f.tags[c.repo][0].Commit.SHA = "m1"
			x.f.statuses["m1"] = suiteStatuses(c.repo, c.run, "push", "failure", "Failing after 27s")
			id := int64(c.run) + 500
			x.f.actionRuns[c.run] = forgejo.Run{ID: id, Workflow: "release/ci.yml", CommitSHA: "m1", Status: "failure", Event: "push"}
			x.f.jobs = map[int64][]forgejo.Job{id: releaseSuiteRun("failure", 9000, id)}
			log := "v0.1.0 is already published\n"
			for _, pc := range []string{"upstairspc", "treadmill", "nelsonpc", "nelsonlaptop"} {
				log += pc + ": 2026-11-29T20:06:21.357-08:00 pid=42112 info step name=registrations\n" +
					pc + ": error: " + c.why + "\n" + pc + ": at-update --task-run: at-update reported errors\n"
			}
			for _, pc := range []string{"nelsonpc", "upstairspc", "treadmill", "nelsonlaptop"} {
				log += pc + ": SSH exit 1\n"
			}
			x.f.logs = map[int64]string{id*100 + 5: log + "Job 'deliver' failed\n"}
			x.release(c.repo, c.tag, "m1", 300, false)
			x.now = merged + 900
			x.look()
			if x.d.Done || !strings.Contains(x.problem, "**Install failed**") {
				t.Fatalf("complete while at-update refused it on every PC: %q %+v", x.problem, x.d)
			}
			for _, pc := range []string{"nelsonpc", "upstairspc", "treadmill", "nelsonlaptop"} {
				if want := "| " + pc + " | " + strings.ReplaceAll(c.why, `\`, `\\`) + " |"; !strings.Contains(x.problem, want) {
					t.Errorf("no %q in\n%s", want, x.problem)
				}
			}
		})
	}
	x := newDelivery(t, "romaine-life/chrome-tab")
	x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"romaine-life/chrome-tab": {"suites": ["go", "release"], "topics": ["app", "release-go"]}}}`
	x.f.files[homeRepo+"@main:"+homeState] = homePCs
	x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
	x.f.tags["romaine-life/chrome-tab"] = []forgejo.Tag{{Name: "v0.1.2"}}
	x.f.tags["romaine-life/chrome-tab"][0].Commit.SHA = "m1"
	x.f.actionRuns[18] = forgejo.Run{ID: 518, Workflow: "release/ci.yml", CommitSHA: "m1", Status: "running", Event: "workflow_dispatch"}
	x.f.jobs = map[int64][]forgejo.Job{518: releaseSuiteRun("waiting", 9100, 518)}
	x.release("romaine-life/chrome-tab", "v0.1.2", "m1", 300, false)
	x.now = merged + 900
	x.look()
	if x.d.Done || x.problem != "" || x.d.Doing(func(string, string) int64 { return 0 }) != "installing chrome-tab v0.1.2 on nelsonlaptop, nelsonpc, treadmill, upstairspc" {
		t.Fatalf("complete before its deliver job began: %q %+v", x.problem, x.d)
	}
}

// lookHearing is a look that hears reports, at-update's words on the activity topic, as
// strip-owner does with an ntfy token: none, where its PCs' words of a release were missed.
func lookHearing(x *delivery, reports []PCReport) {
	x.t.Helper()
	l := Look{Forge: x.f, Installed: func() (map[string]Install, error) { return x.installed, nil },
		Usual: func(string, string) int64 { return 0 }, Now: func() time.Time { return time.Unix(x.now, 0) },
		PCReports: func(string, int64) ([]PCReport, error) { return reports, nil }}
	var err error
	if x.d, x.problem, _, err = l.Advance(x.n, x.d); err != nil {
		x.t.Fatal(err)
	}
}
