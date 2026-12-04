package pr

import (
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// A landing's batch (MQ-11) as merge-queue's batch.go writes it on each app commit, and the
// deliver.yml run in pipeline-templates it links once dispatched.
const (
	batchLanding = "o/lib#7"
	landingPR    = "https://forgejo.romaine.life/o/lib/pulls/7"
	batchRunURL  = "https://forgejo.romaine.life/romaine-life/pipeline-templates/actions/runs/900"
)

func heldStatus() forgejo.Status {
	return forgejo.Status{Context: batchContext, Status: "pending", Description: "delivered with " + batchLanding + "'s batch", TargetURL: landingPR}
}

func deliveringStatus(state string) forgejo.Status {
	s := forgejo.Status{Context: batchContext, Status: state, Description: "delivering with " + batchLanding + "'s batch", TargetURL: batchRunURL}
	switch state {
	case "success":
		s.Description = "delivered with " + batchLanding + "'s batch"
	case "failure":
		s.Description = batchLanding + "'s batch delivery ended failure; its run says which release or PC failed"
	}
	return s
}

// batched is o/lib#7 landed, with merge-queue's bumps on o/alpha and o/beta, both apps on
// the release suite, whose release runs (70 and 71) passed, skipped their deliver jobs, and
// left v0.2.0 and v0.3.0 complete drafts that merge-queue holds for the landing's batch.
// Run 900 is also a number of o/alpha's own runs, one that failed delivering an older
// release to every PC: the batch's status links pipeline-templates' run 900, never that one.
func batched(t *testing.T) *delivery {
	x := newDelivery(t, "o/lib")
	x.release("o/lib", "v0.1.135", "m1", 20, false)
	x.f.files["o/lib@v0.1.135:go.mod"] = "module example.com/o/lib\n"
	x.f.repos = []string{"o/alpha", "o/beta"}
	x.f.topics = map[string][]string{"o/alpha": {"ci-go", "ci-release", "app"}, "o/beta": {"ci-go", "ci-release", "app"}}
	x.f.files[homeRepo+"@main:"+homeState] = homePCs
	x.f.files[suitesRepo+"@main:"+checkedOut] = `[]`
	x.f.suiteRuns = map[int]forgejo.Run{}
	x.f.jobs = map[int64][]forgejo.Job{}
	x.f.logs = map[int64]string{}
	for i, app := range []struct{ repo, tag, commit string }{{"o/alpha", "v0.2.0", "a2"}, {"o/beta", "v0.3.0", "b2"}} {
		x.f.files[app.repo+"@main:go.mod"] = "require example.com/o/lib v0.1.135\n"
		x.f.files[app.repo+"@"+app.tag+":go.mod"] = "require example.com/o/lib v0.1.135\n"
		x.release(app.repo, app.tag, app.commit, 200, true)
		x.f.tags[app.repo] = []forgejo.Tag{{Name: app.tag}}
		x.f.tags[app.repo][0].Commit.SHA = app.commit
		run, id := 70+i, int64(170+i)
		x.f.statuses[app.commit] = append(suiteStatuses(app.repo, run, "push", "success", "Successful in 1m"), heldStatus())
		x.f.actionRuns[run] = forgejo.Run{ID: id, Workflow: "release/ci.yml", CommitSHA: app.commit, Status: "success", Event: "push"}
		x.f.jobs[id] = releaseSuiteRun("skipped", 7000, id)
	}
	x.f.actionRuns[900] = forgejo.Run{ID: 1900, Workflow: "release/ci.yml", CommitSHA: "a0", Status: "failure", Event: "push"}
	x.f.jobs[1900] = []forgejo.Job{{ID: 19005, Name: "deliver", Status: "failure", TaskID: 1}}
	x.f.logs[19005] = "nelsonpc: SSH exit 1\nupstairspc: SSH exit 1\ntreadmill: SSH exit 1\nnelsonlaptop: SSH exit 1\n"
	x.now = merged + 300
	return x
}

// dispatch is merge-queue starting the batch's run: pipeline-templates' run 900, its deliver
// job running and printing what log says.
func (x *delivery) dispatch(log string) {
	x.f.suiteRuns[900] = forgejo.Run{ID: 5900, Workflow: "deliver.yml", Status: "running", Event: "workflow_dispatch"}
	x.f.jobs[5900] = []forgejo.Job{{ID: 59001, Name: "deliver", Status: "running", TaskID: 2, Steps: []forgejo.Step{{Number: 0, Started: at(310)}}},
		{ID: 59002, Name: "prune", Status: "blocked"}}
	x.f.logs[59001] = log
	for _, commit := range []string{"a2", "b2"} {
		statuses := x.f.statuses[commit]
		statuses[len(statuses)-1] = deliveringStatus("pending")
	}
}

func target(x *delivery, repo string) records.Target {
	for _, t := range x.d.Targets {
		if t.Repo == repo {
			return t
		}
	}
	x.t.Fatalf("no target %s in %+v", repo, x.d.Targets)
	return records.Target{}
}

// A complete draft whose release run passed while merge-queue holds its delivery for the
// landing's batch is waiting, not failed and not released. Once the batch's run publishes
// the drafts, the install step follows that run's deliver job in pipeline-templates, its
// lines read per app: a PC whose at-update installed one app of the batch and failed the
// other holds only the one it failed, told with its own reason and the batch's run, while
// the app it took is delivered.
func TestABatchIsFollowedPerAppToEveryPC(t *testing.T) {
	x := batched(t)
	lookHearing(x, nil)
	for _, repo := range []string{"o/alpha", "o/beta"} {
		if got := target(x, repo); got.Released || x.problem != "" {
			t.Fatalf("a held draft is released or told: %q %+v", x.problem, got)
		}
	}
	if x.d.Doing(func(string, string) int64 { return 0 }) != "alpha taking lib v0.1.135" {
		t.Fatalf("%q", x.d.Doing(func(string, string) int64 { return 0 }))
	}

	// merge-queue dispatches the batch, and its run publishes both drafts, then asks each
	// PC for both in one request.
	x.dispatch("Landing o/lib#7: o/alpha v0.2.0, o/beta v0.3.0\n" +
		"o/alpha: Published v0.2.0 at 2026-12-01T10:00:00.000Z\n" +
		"o/beta: Published v0.3.0 at 2026-12-01T10:00:01.000Z\n" +
		"2026-12-01T10:00:20.0000000Z nelsonpc: Upgraded tool alpha from v0.1.9 to v0.2.0 (a new release was published)\n" +
		"2026-12-01T10:00:21.0000000Z nelsonpc: Upgraded tool beta from v0.2.9 to v0.3.0 (a new release was published)\n" +
		"2026-12-01T10:00:21.0000000Z nelsonpc: o/alpha v0.2.0: ok\n" +
		"2026-12-01T10:00:21.0000000Z nelsonpc: o/beta v0.3.0: ok\n" +
		// treadmill's own catch-up took both once they were published: its answer alone says so.
		"2026-12-01T10:00:22.0000000Z treadmill: up to date\n" +
		"2026-12-01T10:00:22.0000000Z treadmill: o/alpha v0.2.0: ok\n" +
		"2026-12-01T10:00:22.0000000Z treadmill: o/beta v0.3.0: ok\n")
	x.f.releases["o/alpha"][0].Draft, x.f.releases["o/beta"][0].Draft = false, false
	x.now = merged + 400
	lookHearing(x, nil)
	if x.problem != "" || x.d.Done {
		t.Fatalf("told or done while the batch run goes: %q %+v", x.problem, x.d)
	}
	if got := x.d.Doing(func(string, string) int64 { return 0 }); got != "installing alpha v0.2.0 on nelsonlaptop, upstairspc" {
		t.Fatalf("a PC the batch's log says took alpha is waited for: %q", got)
	}

	// The run ends failed: upstairspc, which already had alpha v0.2.0, failed beta, which
	// fails its at-update run and so its SSH session; nelsonlaptop took both.
	x.f.logs[59001] += "2026-12-01T10:00:30.0000000Z upstairspc: error: tool beta: download: HTTP 502\n" +
		"2026-12-01T10:00:30.0000000Z upstairspc: o/alpha v0.2.0: ok\n" +
		"2026-12-01T10:00:30.0000000Z upstairspc: o/beta v0.3.0: failed: tool beta: download: HTTP 502\n" +
		"2026-12-01T10:00:30.0000000Z upstairspc: at-update --task-run: at-update reported errors\n" +
		"2026-12-01T10:00:32.0000000Z nelsonlaptop: Upgraded tool alpha from v0.1.9 to v0.2.0 (a new release was published)\n" +
		"2026-12-01T10:00:32.0000000Z nelsonlaptop: Upgraded tool beta from v0.2.9 to v0.3.0 (a new release was published)\n" +
		"2026-12-01T10:00:32.0000000Z nelsonlaptop: o/alpha v0.2.0: ok\n" +
		"2026-12-01T10:00:32.0000000Z nelsonlaptop: o/beta v0.3.0: ok\n" +
		"2026-12-01T10:00:33.0000000Z upstairspc: SSH exit 1\n" +
		"Landing o/lib#7, each release:\n" +
		"  o/alpha v0.2.0: published; a PC failed (above)\n" +
		"  o/beta v0.3.0: published; a PC failed (above)\n"
	x.f.jobs[5900][0].Status = "failure"
	for _, commit := range []string{"a2", "b2"} {
		statuses := x.f.statuses[commit]
		statuses[len(statuses)-1] = deliveringStatus("failure")
	}
	x.now = merged + 500
	lookHearing(x, nil)
	if alpha := target(x, "o/alpha"); !alpha.Done {
		t.Fatalf("alpha, which every PC took, waits on beta's failure: %+v", alpha)
	}
	if beta := target(x, "o/beta"); beta.Done {
		t.Fatalf("beta is done while upstairspc failed it: %+v", beta)
	}
	for _, want := range []string{
		"**Install failed**",
		"| release | beta v0.3.0 |",
		"| upstairspc | didn't take it |",
		"| upstairspc failed | tool beta: download: HTTP 502 |",
		"| run | pipeline-templates [run 900](" + batchRunURL + "), job deliver, o/lib#7's batch |",
		"`pull-request rerun " + batchRunURL + " --job deliver`",
	} {
		if !strings.Contains(x.problem, want) {
			t.Errorf("no %q in\n%s", want, x.problem)
		}
	}
	for _, unwanted := range []string{"alpha", "| nelsonpc |", "| treadmill |", "| nelsonlaptop |", "/o/beta/actions/runs/900", "/o/alpha/actions/runs/900"} {
		if strings.Contains(x.problem, unwanted) {
			t.Errorf("%q in\n%s", unwanted, x.problem)
		}
	}
	pcs := map[string]records.PCResult{}
	for _, r := range target(x, "o/beta").PCs {
		pcs[r.Name] = r
	}
	if pcs["nelsonpc"].Version != "v0.3.0" || pcs["treadmill"].Version != "v0.3.0" || pcs["nelsonlaptop"].Version != "v0.3.0" || pcs["upstairspc"].Failed == "" {
		t.Errorf("%+v", pcs)
	}
}

// While merge-queue holds a published release's delivery with no batch run to read (it
// links none yet, or Forgejo doesn't list the run's deliver job yet), the install step
// waits: no PC has failed and none is delivered. A status that ended with no job to read
// ends the step as it says.
func TestAHeldBatchWaitsAtTheInstallStep(t *testing.T) {
	x := batched(t)
	x.f.releases["o/alpha"][0].Draft, x.f.releases["o/beta"][0].Draft = false, false
	lookHearing(x, nil)
	if x.problem != "" || x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "installing alpha v0.2.0 on nelsonlaptop, nelsonpc, treadmill, upstairspc" {
		t.Fatalf("a held batch with no run: %q %+v", x.problem, x.d)
	}
	for _, commit := range []string{"a2", "b2"} {
		statuses := x.f.statuses[commit]
		statuses[len(statuses)-1] = deliveringStatus("pending")
	}
	x.now += 60
	lookHearing(x, nil)
	if x.problem != "" || x.d.Done {
		t.Fatalf("a batch run Forgejo doesn't list yet: %q %+v", x.problem, x.d)
	}
	for _, commit := range []string{"a2", "b2"} {
		statuses := x.f.statuses[commit]
		statuses[len(statuses)-1] = deliveringStatus("success")
	}
	x.now += 60
	lookHearing(x, nil)
	if x.problem != "" || !x.d.Done {
		t.Fatalf("merge-queue says the batch delivered it: %q %+v", x.problem, x.d)
	}
	for _, r := range target(x, "o/beta").PCs {
		if r.Version != "v0.3.0" {
			t.Errorf("%+v", r)
		}
	}
}

// A draft the batch was to publish, whose delivery status failed (Forgejo refused the
// batch's run, or the run failed before publishing it), is told with merge-queue's word
// and what it links, since nothing will publish it now; its release run's own runs, all
// passed, aren't named as failing, nor is a run of its repo that shares the batch run's
// number.
func TestABatchThatWontPublishADraftIsTold(t *testing.T) {
	x := batched(t)
	refused := forgejo.Status{Context: batchContext, Status: "failure", TargetURL: landingPR,
		Description: "not delivered: o/lib#7's batch didn't start (workflow not found); a rerun of its release delivers it itself"}
	statuses := x.f.statuses["a2"]
	statuses[len(statuses)-1] = refused
	lookHearing(x, nil)
	for _, want := range []string{
		"**Release unpublished**",
		"| release | alpha v0.2.0, still a draft |",
		"| batch | [o/lib#7's batch](" + landingPR + ") |",
		"| merge-queue said | not delivered: o/lib#7's batch didn't start (workflow not found); a rerun of its release delivers it itself |",
		"| waiting for | a published release holding the change |",
	} {
		if !strings.Contains(x.problem, want) {
			t.Errorf("no %q in\n%s", want, x.problem)
		}
	}
	if strings.Contains(x.problem, "beta") || strings.Contains(x.problem, "pull-request logs") || strings.Contains(x.problem, "/actions/runs/") {
		t.Errorf("a held app, or a run, is named:\n%s", x.problem)
	}
	statuses[len(statuses)-1] = deliveringStatus("failure")
	x.f.suiteRuns[900] = forgejo.Run{ID: 5900, Workflow: "deliver.yml", Status: "failure"}
	x.now += 60
	lookHearing(x, nil)
	for _, want := range []string{
		"| batch | [o/lib#7's batch](" + batchRunURL + ") |",
		"`pull-request logs " + batchRunURL + " --job deliver`",
	} {
		if !strings.Contains(x.problem, want) {
			t.Errorf("no %q in\n%s", want, x.problem)
		}
	}
	if strings.Contains(x.problem, "/o/alpha/actions/runs/900") {
		t.Errorf("the batch's run read as alpha's:\n%s", x.problem)
	}
}

// A PC's answer for each release of a request naming several is read for the repo's own,
// whatever case Forgejo gives its name; another repo's answer, or a line that only looks
// like one, says nothing of it.
func TestAPCsAnswerIsReadForItsOwnRelease(t *testing.T) {
	words := deliveryWords("nelsonpc: Romaine-Life/Alpha v0.2.0: ok\n"+
		"nelsonpc: romaine-life/beta v0.3.0: failed: tool beta: download: HTTP 502\n"+
		"upstairspc: romaine-life/alpha v0.2.0: failed: tool alpha: registration: access denied\n"+
		"upstairspc: romaine-life/beta v0.3.0: ok\n"+
		"treadmill: romaine-life/beta v0.3.0: ok\n"+
		"nelsonlaptop: romaine-life/alpha v0.2.0: okay then\n", []string{"nelsonpc", "upstairspc", "treadmill", "nelsonlaptop"}, "alpha", "romaine-life/alpha")
	if w := words["nelsonpc"]; !w.answered || w.answerTag != "v0.2.0" || w.refused != "" {
		t.Errorf("nelsonpc: %+v", w)
	}
	if w := words["upstairspc"]; !w.answered || w.refused != "tool alpha: registration: access denied" {
		t.Errorf("upstairspc: %+v", w)
	}
	for _, pc := range []string{"treadmill", "nelsonlaptop"} {
		if w := words[pc]; w.answered {
			t.Errorf("%s: %+v", pc, w)
		}
	}
}

// Only merge-queue's delivery status links a run that isn't the commit's repo's: a status
// of any other context names its run as before.
func TestTheBatchStatusNamesNoRunOfItsCommit(t *testing.T) {
	if n := runNumber(deliveringStatus("pending")); n != 0 {
		t.Errorf("the batch's status names run %d", n)
	}
	if n := runNumber(forgejo.Status{Context: "Suite release / deliver (push)", TargetURL: batchRunURL}); n != 900 {
		t.Errorf("another status names run %d", n)
	}
	if batchRun(heldStatus()) != 0 || batchRun(deliveringStatus("pending")) != 900 {
		t.Error("the batch run a status links")
	}
	if landing(heldStatus()) != batchLanding || landing(deliveringStatus("pending")) != batchLanding || landing(deliveringStatus("failure")) != batchLanding || landing(forgejo.Status{Description: "its release run made no release, so there is nothing to deliver"}) != "a landing" {
		t.Error("the landing a status names")
	}
}
