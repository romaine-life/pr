package pr

import (
	"errors"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// withAppliers gives the delivery appliers that report, with no report yet, and the
// repos' topics.
func (x *delivery) withAppliers(topics map[string][]string) {
	x.reports = map[string][]ApplyReport{}
	x.f.topics = topics
}

// report is source's report of applying repo at commit.
func (x *delivery) report(source, repo, action, commit, reason string) {
	key := source + " " + repo
	x.reports[key] = append(x.reports[key], ApplyReport{Action: action, To: commit, Reason: reason, At: x.now})
}

// nas-backup's way (AHT-177): on the python suite alone, nothing releases it, and homesvc
// on the NAS pulls its main and applies it, so its merge is delivered only once the NAS
// says it applied a commit holding it.
func TestANASRepoIsDeliveredWhenTheNASAppliesTheChange(t *testing.T) {
	x := newDelivery(t, "o/backup")
	x.n.Release = records.CheckWaiting
	x.withAppliers(map[string][]string{"o/backup": {"ci-python", "nas"}})
	x.look()
	if x.d.Done || x.problem != "" || x.d.Doing(func(string, string) int64 { return 0 }) != "homesvc/nas applying backup" || x.d.Targets[0].Applying != "no word from homesvc/nas since the merge" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	x.report(nasApplier, "o/backup", ReportApplied, "before", "")
	x.now += 30
	x.look()
	if x.d.Done || x.d.Targets[0].Applying != "homesvc/nas has backup at before, before the change" {
		t.Fatalf("%+v", x.d)
	}
	x.f.history["o/backup@later"] = []string{"later", "m1", "before"}
	x.report(nasApplier, "o/backup", ReportApplied, "later", "")
	x.now += 60
	x.look()
	if !x.d.Done || x.problem != "" || x.d.Targets[0].AppliedCommit != "later" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	// The release took none of ours; the NAS step is timed from the first look.
	if len(x.times) != 1 || x.times[0].Name != records.StageApply || x.times[0].Seconds != 90 {
		t.Fatalf("%+v", x.times)
	}
	post := x.post()
	// The post's row for the applier links the commit it applied; how it words it is
	// strip-protocol's, pinned there (SO-12).
	for _, want := range []string{"| homesvc/nas | backup ", "](https://" + forgejo.Host + "/o/backup/commit/later) |", "| homesvc/nas backup |"} {
		if !strings.Contains(post, want) {
			t.Errorf("no %q in\n%s", want, post)
		}
	}
	if strings.Contains(post, ": none") {
		t.Errorf("a repo the NAS applied is still called released as none:\n%s", post)
	}
}

// A failed apply of a commit holding the change is the session's to hear; a later apply
// holding it moves the delivery on.
func TestAFailedNASApplyOfTheChangeIsTold(t *testing.T) {
	x := newDelivery(t, "o/backup")
	x.withAppliers(map[string][]string{"o/backup": {"ci-python", "nas"}})
	x.report(nasApplier, "o/backup", ReportFailed, "old", "an older failure")
	x.look()
	if x.d.Done || x.problem != "" || x.d.Targets[0].Applying != "homesvc/nas failed to apply backup at old, before the change" {
		t.Fatalf("a failure before the change was told: %+v %q", x.d, x.problem)
	}
	x.report(nasApplier, "o/backup", ReportFailed, "m1", "docker compose up: exit 1\nmore")
	x.look()
	for _, want := range []string{"**Apply failed**", "| repo | backup |", "| commit | m1 |", "| homesvc/nas | docker compose up: exit 1 |", "| waiting for | homesvc/nas applying a commit holding the change |"} {
		if !strings.Contains(x.problem, want) {
			t.Errorf("no %q in\n%s", want, x.problem)
		}
	}
	if x.d.Done {
		t.Fatalf("%+v", x.d)
	}
	x.f.history["o/backup@fix"] = []string{"fix", "m1"}
	x.report(nasApplier, "o/backup", ReportApplied, "fix", "")
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

func TestARepoTheNASDoesNotApplyIsNotHeld(t *testing.T) {
	x := newDelivery(t, "o/lab")
	x.withAppliers(map[string][]string{"o/lab": {"ci-python"}})
	x.report(nasApplier, "o/lab", ReportFailed, "m1", "not ours to wait on")
	x.look()
	if !x.d.Done || x.problem != "" || x.d.Targets[0].Applier != "" || len(x.d.Targets[0].Steps) != 1 {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// homesvc updates itself on the NAS from its own release, and reports the release's
// commit: the delivery waits for that before at-update's install here.
func TestHomesvcWaitsForTheNASBeforeItsInstall(t *testing.T) {
	x := newDelivery(t, homesvcRepo)
	x.reports = map[string][]ApplyReport{}
	x.release(homesvcRepo, "v0.3.2", "r1", 30, false)
	x.f.history[homesvcRepo+"@r1"] = []string{"r1", "m1"}
	x.installed[homesvcRepo] = Install{Tool: "homesvc", Repo: homesvcRepo, Tag: "v0.3.2"}
	x.now += 60
	x.look()
	if x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "homesvc/nas applying homesvc" {
		t.Fatalf("%+v", x.d)
	}
	x.report(nasApplier, homesvcRepo, ReportApplied, "r1", "")
	x.now += 20
	x.look()
	if !x.d.Done || x.d.Targets[0].Tool != "homesvc" {
		t.Fatalf("%+v", x.d)
	}
	var stages []string
	for _, s := range x.d.Targets[0].Steps {
		stages = append(stages, s.Stage)
	}
	if strings.Join(stages, " ") != records.StageRelease+" "+records.StageApply+" "+records.StageInstall {
		t.Fatalf("steps %q", stages)
	}
	if post := x.post(); !strings.Contains(post, "| release | homesvc v0.3.2 |") || strings.Contains(post, "| homesvc/nas | ") {
		t.Fatalf("a released repo's post names the NAS's commit instead of its release:\n%s", post)
	}
}

// A NAS strip-owner can't hear holds the delivery, with why kept on its step, and once it
// is late the strip shows it, waking nobody (AGT-83).
func TestANASThatCannotBeReadIsLateOnTheStrip(t *testing.T) {
	x := newDelivery(t, "o/backup")
	x.withAppliers(map[string][]string{"o/backup": {"ci-python", "nas"}})
	x.reportErr = errors.New("strip-owner can't read homesvc/nas's reports on ntfy's activity topic: replay answered 401 Unauthorized")
	x.look()
	if x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	x.now = merged + 31*60
	x.look()
	got := x.d.Targets[0]
	if x.problem != "" || got.Late != 30*60 || got.Applying != "strip-owner can't read homesvc/nas's reports on ntfy's activity topic: replay answered 401 Unauthorized" {
		t.Fatalf("%+v %q", got, x.problem)
	}
	if step, _, _, late := x.d.Now(func(string, string) int64 { return 0 }); step != records.StepApplying || late != 30*60 {
		t.Fatalf("%q %d", step, late)
	}
}

// avatar-pack's way (AVATARS-6): its merge releases it, and home's avatars service loads
// each release and reports as avatars/home, so the release is delivered once avatars/home
// says it applied the release's commit; the post names the release and the applier.
func TestAReleasedRepoWaitsForTheApplierItsTopicNames(t *testing.T) {
	x := newDelivery(t, "o/avatar-pack")
	x.withAppliers(map[string][]string{"o/avatar-pack": {"ci-go", "ci-release", "release-module", "applier-avatars.home"}})
	x.release("o/avatar-pack", "v0.1.1", "m1", 30, false)
	x.now += 60
	x.look()
	if x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "avatars/home applying avatar-pack" || x.d.Targets[0].Applying != "no word from avatars/home since the merge" {
		t.Fatalf("%+v", x.d)
	}
	// homesvc's word on the same repo is not the applier's.
	x.report(nasApplier, "o/avatar-pack", ReportApplied, "m1", "")
	x.report("avatars/home", "o/avatar-pack", ReportFailed, "m1", "pack refused: format 2\nmore")
	x.look()
	for _, want := range []string{"**Apply failed**", "| repo | avatar-pack |", "| avatars/home | pack refused: format 2 |", "| waiting for | avatars/home applying a commit holding the change |"} {
		if !strings.Contains(x.problem, want) {
			t.Errorf("no %q in\n%s", want, x.problem)
		}
	}
	x.report("avatars/home", "o/avatar-pack", ReportApplied, "m1", "")
	x.now += 20
	x.look()
	if !x.d.Done || x.problem != "" || x.d.Targets[0].Applier != "avatars/home" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	post := x.post()
	for _, want := range []string{"| release | avatar-pack v0.1.1 |", "| avatars/home avatar-pack |"} {
		if !strings.Contains(post, want) {
			t.Errorf("no %q in\n%s", want, post)
		}
	}
}

// An applier that loads releases has nothing to load of a merge that released nothing,
// such as one changing only avatar-pack's README: that merge waits for no report.
func TestAMergeThatReleasedNothingWaitsForNoReleaseApplier(t *testing.T) {
	x := newDelivery(t, "o/avatar-pack")
	x.n.Release = records.CheckPassed
	x.withAppliers(map[string][]string{"o/avatar-pack": {"ci-go", "ci-release", "applier-avatars.home"}})
	x.look()
	if !x.d.Done || x.problem != "" || x.d.Targets[0].Applier != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}
