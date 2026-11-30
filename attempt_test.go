package pr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// The deliveries strip-owner misjudged across delivery attempts (AGT-89), with the lines
// their deliver jobs printed (pull-request logs <run> --job deliver --attempt <n>), kept in
// testdata from the "is already published" line on.

// fixture is a deliver job's lines kept in testdata, each ending in a bare newline as
// Forgejo prints them, whatever line endings a Windows checkout gave the file.
func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

// upTo is log through the first line holding text, which must be there.
func upTo(t *testing.T, log, text string) string {
	t.Helper()
	i := strings.Index(log, text)
	if i < 0 {
		t.Fatalf("no %q in the log", text)
	}
	end := strings.IndexByte(log[i:], '\n')
	return log[:i+end+1]
}

// begunAt is a job's steps as Forgejo answers them for an attempt that began at at: its
// "Set up job" started then.
func begunAt(at int64) []forgejo.Step {
	return []forgejo.Step{{Number: 0, Name: "Set up job", Status: "success", Started: time.Unix(at, 0).UTC().Format(time.RFC3339)}}
}

// at-home-tools v1.0.592 (PR 679) went out in run 4384. Its deliver job's first attempt
// failed on all four PCs, at-update refusing a release without owner-guard.exe, and each
// PC's at-update said so on the activity topic. After at-update #94 dropped that check,
// the job was rerun: its second attempt began at 8:16:12 AM and installed v1.0.592 on all
// four by 8:16:22. While it ran, strip-owner told Install failed again from the first
// attempt's words, on all four PCs at 8:16:15 and on nelsonlaptop and treadmill at 8:16:17.
// The latest attempt is what counts: a failure heard before it began is of an earlier one.
// The same holds where the latest attempt is a newer run at the tag's commit.
func TestADeliveryIsJudgedByItsLatestAttempt(t *testing.T) {
	const repo, commit, tag = "romaine-life/at-home-tools", "c99f3ebe4d87596cccd0c4cfc0901c33a4065721", "v1.0.592"
	const refused = "tool at-home-tools: at-home-tools release must include owner-guard.exe before hand-over"
	// clock is a time on 2026-11-30, the merge (7:51:52 AM) being merged.
	clock := func(hms string) int64 {
		at, err := time.Parse("15:04:05", hms)
		if err != nil {
			t.Fatal(err)
		}
		return merged + int64(at.Sub(time.Date(0, 1, 1, 7, 51, 52, 0, time.UTC)).Seconds())
	}
	first, second := fixture(t, "at-home-tools-run-4384-deliver-attempt-1.log"), fixture(t, "at-home-tools-run-4384-deliver-attempt-2.log")
	// Each PC's at-update's word on the activity topic of the first attempt, as it ended
	// there (its "app at-home-tools" step, outcome=failed).
	var heard []PCReport
	for _, w := range []struct{ pc, at string }{{"upstairspc", "07:53:00"}, {"nelsonpc", "07:53:00"}, {"treadmill", "07:53:00"}, {"nelsonlaptop", "07:53:03"}} {
		r, ok := PCReportOf("at-update", w.pc, ReportFailed, "machine", "", "", refused, clock(w.at), "at-home-tools")
		if !ok {
			t.Fatalf("%s's failure isn't a report of at-home-tools", w.pc)
		}
		heard = append(heard, r)
	}
	for _, rerun := range []bool{true, false} {
		name := "rerun of its job"
		if !rerun {
			name = "newer run at the tag"
		}
		t.Run(name, func(t *testing.T) {
			x := newDelivery(t, repo)
			x.n.Number, x.n.Merge = 679, commit
			x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"romaine-life/at-home-tools": {"suites": ["go", "release"], "topics": ["app", "release-go"]}}}`
			x.f.files[homeRepo+"@main:"+homeState] = homePCs
			x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
			x.f.files[repo+"@"+tag+":at-app.json"] = `{"schema": 1, "apps": {"at-home-tools": {"assets": {"claude-pane.exe": "claude-pane.exe"}, "entry": "claude-pane.exe"}}}`
			x.f.tags[repo] = []forgejo.Tag{{Name: tag}}
			x.f.tags[repo][0].Commit.SHA = commit
			x.f.statuses[commit] = suiteStatuses(repo, 4384, "push", "failure", "Failing after 4s")
			x.f.actionRuns[4384] = forgejo.Run{ID: 104384, Workflow: "release/ci.yml", CommitSHA: commit, Status: "failure", Event: "push"}
			x.f.jobs = map[int64][]forgejo.Job{104384: releaseSuiteRun("failure", 93284, 104384)}
			// The first attempt began before its PCs' first lines, at 7:52:59.
			x.f.jobs[104384][5].Steps = begunAt(clock("07:52:57"))
			x.f.logs = map[int64]string{104384*100 + 5: first}
			x.installed[repo] = Install{Tool: "at-home-tools", Repo: repo, Tag: "v1.0.591"}
			x.release(repo, tag, commit, 60, false)
			x.now = clock("07:53:07")
			lookHearing(x, heard)
			if x.d.Done || !strings.Contains(x.problem, "**Install failed**") {
				t.Fatalf("the first attempt's failure isn't told: %q %+v", x.problem, x.d)
			}
			for _, pc := range []string{"nelsonlaptop", "nelsonpc", "treadmill", "upstairspc"} {
				if want := "| " + pc + " | " + refused + " |"; !strings.Contains(x.problem, want) {
					t.Errorf("no %q in\n%s", want, x.problem)
				}
			}

			// The delivery again: the job rerun, a new attempt of it with no task yet, or a
			// run dispatched at the tag's commit, its deliver job waiting.
			deliver, id := &x.f.jobs[104384][5], int64(104384*100+5)
			if rerun {
				deliver.Status, deliver.TaskID, deliver.Steps = "waiting", 0, nil
				x.f.actionRuns[4384] = forgejo.Run{ID: 104384, Workflow: "release/ci.yml", CommitSHA: commit, Status: "waiting", Event: "push"}
				delete(x.f.logs, id)
			} else {
				x.f.actionRuns[4390] = forgejo.Run{ID: 104390, Workflow: "release/ci.yml", CommitSHA: commit, Status: "running", Event: "workflow_dispatch"}
				x.f.jobs[104390] = releaseSuiteRun("waiting", 93360, 104390)
				deliver, id = &x.f.jobs[104390][5], 104390*100+5
			}
			x.now = clock("08:16:10")
			lookHearing(x, heard)
			if x.problem != "" || x.d.Done {
				t.Fatalf("while the next attempt waits, the last one's failure is told: %q %+v", x.problem, x.d)
			}

			// It begins at 8:16:12; by 8:16:15 no PC has said what it did.
			deliver.Status, deliver.TaskID, deliver.Steps = "running", 93369, begunAt(clock("08:16:12"))
			x.f.logs[id] = upTo(t, second, `nelsonlaptop: 2026-11-30T08:16:16.322-08:00 pid=12748 info step name="app repositories"`)
			x.now = clock("08:16:15")
			lookHearing(x, heard)
			if x.problem != "" || x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing at-home-tools v1.0.592 on nelsonlaptop, nelsonpc, treadmill, upstairspc" {
				t.Fatalf("8:16:15, the first attempt's failure told again: %q %+v", x.problem, x.d)
			}

			// By 8:16:17 nelsonpc and upstairspc have installed it.
			x.f.logs[id] = upTo(t, second, "upstairspc: Installed tool at-home-tools v1.0.592 (it was not installed)")
			x.now = clock("08:16:17")
			lookHearing(x, heard)
			if x.problem != "" || x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing at-home-tools v1.0.592 on nelsonlaptop, treadmill" {
				t.Fatalf("8:16:17, the first attempt's failure told again: %q %+v", x.problem, x.d)
			}

			// The job passes at 8:16:23, every PC having installed it.
			deliver.Status = "success"
			x.f.logs[id] = second
			x.now = clock("08:16:23")
			lookHearing(x, heard)
			if x.problem != "" || !x.d.Done {
				t.Fatalf("the latest attempt delivered it to every PC: %q %+v", x.problem, x.d)
			}
			got, _, _ := strings.Cut(x.post(), records.ForClaude)
			for _, pc := range []string{"nelsonlaptop", "nelsonpc", "treadmill", "upstairspc"} {
				if want := "| " + pc + " | at-home-tools v1.0.592 |"; !strings.Contains(got, want) {
					t.Errorf("no %q in\n%s", want, got)
				}
			}
			if strings.Contains(got, "failed") || strings.Contains(got, "owner-guard.exe") {
				t.Errorf("a delivered release reads as failed:\n%s", got)
			}
		})
	}
}

// A failure the latest attempt itself prints is told: the rerun failing again on a PC
// holds the delivery with that PC's own error, the first attempt's words aside.
func TestALatestAttemptsOwnFailureIsTold(t *testing.T) {
	const repo, commit, tag = "romaine-life/at-home-tools", "c99f3ebe4d87596cccd0c4cfc0901c33a4065721", "v1.0.592"
	x := newDelivery(t, repo)
	x.n.Number, x.n.Merge = 679, commit
	x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"romaine-life/at-home-tools": {"suites": ["go", "release"], "topics": ["app", "release-go"]}}}`
	x.f.files[homeRepo+"@main:"+homeState] = homePCs
	x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
	x.f.files[repo+"@"+tag+":at-app.json"] = `{"schema": 1, "apps": {"at-home-tools": {"entry": "claude-pane.exe"}}}`
	x.f.tags[repo] = []forgejo.Tag{{Name: tag}}
	x.f.tags[repo][0].Commit.SHA = commit
	x.f.statuses[commit] = suiteStatuses(repo, 4384, "push", "failure", "Failing after 4s")
	x.f.actionRuns[4384] = forgejo.Run{ID: 104384, Workflow: "release/ci.yml", CommitSHA: commit, Status: "failure", Event: "push"}
	x.f.jobs = map[int64][]forgejo.Job{104384: releaseSuiteRun("failure", 93369, 104384)}
	x.f.jobs[104384][5].Steps = begunAt(merged + 1460)
	// The second attempt as it ran, except that treadmill was refused again.
	log := strings.Replace(fixture(t, "at-home-tools-run-4384-deliver-attempt-2.log"),
		"treadmill: Installed tool at-home-tools v1.0.592 (it was not installed)\n",
		"treadmill: error: tool at-home-tools: download: HTTP 502\ntreadmill: at-update --task-run: at-update reported errors\ntreadmill: SSH exit 1\n", 1)
	log = strings.Replace(log, `treadmill: 2026-11-30T08:16:21.436-08:00 pid=5728 info step name="app at-home-tools" outcome="missing -> v1.0.592"`,
		`treadmill: 2026-11-30T08:16:21.436-08:00 pid=5728 info step name="app at-home-tools" outcome=failed`, 1)
	x.f.logs = map[int64]string{104384*100 + 5: log}
	x.installed[repo] = Install{Tool: "at-home-tools", Repo: repo, Tag: "v1.0.591"}
	x.release(repo, tag, commit, 60, false)
	x.now = merged + 1475
	lookHearing(x, nil)
	if x.d.Done || !strings.Contains(x.problem, "| treadmill | tool at-home-tools: download: HTTP 502 |") {
		t.Fatalf("%q %+v", x.problem, x.d)
	}
	for _, pc := range []string{"nelsonlaptop", "nelsonpc", "upstairspc"} {
		if strings.Contains(x.problem, "| "+pc+" |") {
			t.Errorf("%s took the release, yet is told as failed:\n%s", pc, x.problem)
		}
	}
}

// owner-guard v0.1.0 (run 9) and claude-transcripts v0.1.0 (run 4), each a repo's first
// release, were told Release complete on 2026-11-29 by a strip-owner that predated
// agent-tools PR 244, while at-update refused each on every PC, its at-app.json holding an
// invalid escape; treadmill, asleep, was woken first for owner-guard's. From their deliver
// jobs' lines, each is an Install failed naming every PC's refusal, and stays open.
func TestAFirstReleaseEveryPCRefusedIsNotComplete(t *testing.T) {
	for _, c := range []struct {
		repo, commit, manifest, log, why, began string
		run                                     int
	}{
		{"romaine-life/owner-guard", "fd63641", `{"schema": 1, "apps": {"owner-guard": {"assets": {"owner-guard.exe": "owner-guard.exe"}, "entry": "owner-guard.exe", "registers": {"logs": ["%LOCALAPPDATA%\owner-guard\owner-guard.log"]}}}}`,
			"owner-guard-run-9-deliver.log", "romaine-life/owner-guard at v0.1.0: at-app.json: invalid character 'o' in string escape code", "2026-11-30T04:29:00Z", 9},
		{"romaine-life/claude-transcripts", "8aee13d", `{"schema": 1, "apps": {"claude-transcripts": {"assets": {"claude-transcripts.exe": "claude-transcripts.exe"}, "entry": "claude-transcripts.exe", "registers": {"logs": ["%USERPROFILE%\.local\state\claude-transcripts\claude-transcripts*.log"]}}}}`,
			"claude-transcripts-run-4-deliver.log", "romaine-life/claude-transcripts at v0.1.0: at-app.json: invalid character '.' in string escape code", "2026-11-30T04:33:04Z", 4},
	} {
		t.Run(c.repo, func(t *testing.T) {
			x := newDelivery(t, c.repo)
			x.n.Merge = c.commit
			x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"` + c.repo + `": {"suites": ["go", "release"], "topics": ["app", "release-go"]}}}`
			x.f.files[homeRepo+"@main:"+homeState] = homePCs
			x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
			x.f.files[c.repo+"@v0.1.0:at-app.json"] = c.manifest
			x.f.tags[c.repo] = []forgejo.Tag{{Name: "v0.1.0"}}
			x.f.tags[c.repo][0].Commit.SHA = c.commit
			x.f.statuses[c.commit] = suiteStatuses(c.repo, c.run, "push", "failure", "Failing after 26s")
			id := int64(c.run) + 700
			x.f.actionRuns[c.run] = forgejo.Run{ID: id, Workflow: "release/ci.yml", CommitSHA: c.commit, Status: "failure", Event: "push"}
			x.f.jobs = map[int64][]forgejo.Job{id: releaseSuiteRun("failure", 85900, id)}
			x.f.jobs[id][5].Steps = []forgejo.Step{{Number: 0, Name: "Set up job", Status: "success", Started: c.began}}
			x.f.logs = map[int64]string{id*100 + 5: fixture(t, c.log)}
			x.release(c.repo, "v0.1.0", c.commit, 300, false)
			for _, now := range []int64{merged + 900, merged + 4000} {
				x.now = now
				lookHearing(x, nil)
				if x.d.Done || !strings.Contains(x.problem, "**Install failed**") {
					t.Fatalf("complete while at-update refused it on every PC: %q %+v", x.problem, x.d)
				}
				for _, pc := range []string{"nelsonlaptop", "nelsonpc", "treadmill", "upstairspc"} {
					if want := "| " + pc + " | " + c.why + " |"; !strings.Contains(x.problem, want) {
						t.Errorf("no %q in\n%s", want, x.problem)
					}
				}
			}
		})
	}
}
