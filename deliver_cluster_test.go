package pr

import (
	"errors"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/cluster"
	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// onCluster gives the delivery a cluster running apps, which each test changes as Argo
// CD would.
func (x *delivery) onCluster(apps ...*cluster.App) {
	x.cluster = func() ([]cluster.App, error) {
		var out []cluster.App
		for _, a := range apps {
			out = append(out, *a)
		}
		return out, nil
	}
}

func app(name, repo, revision, image string) *cluster.App {
	a := &cluster.App{Name: name, Sources: []cluster.Source{{Repo: repo, Revision: revision}}, Sync: "Synced", Health: "Healthy", Operation: "Succeeded", OperationRevision: revision}
	if image != "" {
		a.Images = []string{image}
	}
	return a
}

// fzt-frontend's way (AGENT-234): its release makes the image, a later commit pins it, and
// the cluster runs it only once Argo CD has synced that pin.
func TestAReleasedAppIsDeliveredWhenTheClusterRunsItsImage(t *testing.T) {
	x := newDelivery(t, "o/web")
	x.n.Release = records.CheckRunning
	web := app("web", "o/web", "old", "forgejo.romaine.life/o/web:v0.1.4")
	other := app("other", "o/other", "x", "")
	x.onCluster(web, other)
	x.release("o/web", "v0.1.5", "m1", 30, false)
	x.now += 60
	x.look()
	if x.d.Done || x.d.Doing(func(string, string) int64 { return 0 }) != "web rolling out on the cluster" {
		t.Fatalf("%+v", x.d)
	}
	// Argo CD syncs the merge, but the pin still names the last release.
	web.Sources[0].Revision = "m1"
	x.now += 30
	x.look()
	if x.d.Done || x.problem != "" || x.d.Targets[0].Cluster != "web runs web:v0.1.4, not v0.1.5 yet" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	web.Sources[0].Revision, web.Sync, web.Health = "pin", "OutOfSync", "Healthy"
	x.f.history["o/web@pin"] = []string{"pin", "m1"}
	x.look()
	if x.d.Done || x.d.Targets[0].Cluster != "web is OutOfSync" {
		t.Fatalf("%+v", x.d)
	}
	web.Sync, web.Health, web.Images = "Synced", "Progressing", []string{"forgejo.romaine.life/o/web:v0.1.5"}
	x.look()
	if x.d.Done || x.d.Targets[0].Cluster != "web is Progressing" {
		t.Fatalf("%+v", x.d)
	}
	web.Health = "Healthy"
	x.now += 40
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	if got := x.post(); !strings.Contains(got, "| cluster web |") {
		t.Fatal(got)
	}
	last := x.times[len(x.times)-1]
	if last.Name != records.StageCluster || last.Seconds != 70 {
		t.Fatalf("%+v", x.times)
	}
}

// A repo the cluster builds apps from without releasing (home-cluster) is delivered when
// every one of them has synced the merge, Healthy.
func TestARepoThatReleasesNothingWaitsForEveryAppBuiltFromIt(t *testing.T) {
	x := newDelivery(t, "o/infra")
	a, b := app("apps", "o/infra", "m1", ""), app("gateway", "o/infra", "before", "")
	x.onCluster(a, b)
	x.look()
	if x.d.Done || x.d.Targets[0].Cluster != "Argo CD has gateway at before, before the change" {
		t.Fatalf("%+v", x.d)
	}
	b.Sources[0].Revision = "later"
	x.f.history["o/infra@later"] = []string{"later", "m1"}
	x.look()
	if !x.d.Done || !strings.Contains(x.post(), "| cluster apps and gateway |") {
		t.Fatalf("%+v %q", x.d, x.post())
	}
}

func TestARepoNoAppIsBuiltFromIsNotHeldByTheCluster(t *testing.T) {
	x := newDelivery(t, "o/docs")
	x.onCluster(app("web", "o/web", "x", ""))
	x.look()
	if !x.d.Done || len(x.d.Targets[0].Apps) != 0 {
		t.Fatalf("%+v", x.d)
	}
}

func TestAFailedSyncOfTheChangeIsTold(t *testing.T) {
	x := newDelivery(t, "o/infra")
	a := app("gateway", "o/infra", "m1", "")
	a.Sync, a.Operation, a.OperationMessage = "OutOfSync", "Failed", "one or more objects failed to apply\nmore"
	x.onCluster(a)
	x.look()
	if x.d.Done || !(strings.Contains(x.problem, "**Cluster sync failed**") && strings.Contains(x.problem, "| app | gateway |") && strings.Contains(x.problem, "| commit | m1 |") && strings.Contains(x.problem, "| Argo CD | one or more objects failed to apply |")) {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// A sync that failed before the change is Argo CD's old news: the change waits for its
// own sync.
func TestASyncThatFailedBeforeTheChangeIsNotTold(t *testing.T) {
	x := newDelivery(t, "o/infra")
	a := app("gateway", "o/infra", "before", "")
	a.Sync, a.Operation, a.OperationRevision = "OutOfSync", "Failed", "before"
	x.onCluster(a)
	x.look()
	if x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

func TestAnAppBrokenAtTheChangeIsTold(t *testing.T) {
	x := newDelivery(t, "o/infra")
	a := app("gateway", "o/infra", "m1", "")
	a.Health, a.HealthMessage = "Degraded", "Deployment exceeded its progress deadline"
	x.onCluster(a)
	x.look()
	if !(strings.Contains(x.problem, "**Cluster unhealthy**") && strings.Contains(x.problem, "| app | gateway |") && strings.Contains(x.problem, "| health | Degraded |") && strings.Contains(x.problem, "Deployment exceeded its progress deadline")) {
		t.Fatal(x.problem)
	}
	a.Health, a.Errors = "Healthy", []string{"Failed to load target state: kustomize build failed"}
	x.look()
	if !strings.Contains(x.problem, "**Cluster can't apply**") || !strings.Contains(x.problem, "| Argo CD | Failed to load target state: kustomize build failed |") {
		t.Fatal(x.problem)
	}
}

// An image tagged by commit is run once it was built from a commit holding the change.
func TestAnImageTaggedByCommitIsRunOnceBuiltFromTheChange(t *testing.T) {
	x := newDelivery(t, "o/player")
	a := app("player", "o/player", "m1", "forgejo.romaine.life/o/player:aaaaaaa")
	x.onCluster(a)
	x.look()
	if x.d.Done || x.d.Targets[0].Cluster != "player runs player:aaaaaaa, built before the change" {
		t.Fatalf("%+v", x.d)
	}
	a.Images = []string{"forgejo.romaine.life/o/player:bbbbbbb@sha256:00"}
	x.f.history["o/player@bbbbbbb"] = []string{"bbbbbbb", "m1"}
	x.look()
	if !x.d.Done {
		t.Fatalf("%+v", x.d)
	}
}

// A cluster strip-owner can't read holds the delivery, with why kept on its step, and once
// it is late the strip shows it, waking nobody (AGT-83).
func TestAClusterThatCannotBeReadIsLateOnTheStrip(t *testing.T) {
	x := newDelivery(t, "o/infra")
	x.cluster = func() ([]cluster.App, error) {
		return nil, errors.New("strip-owner can't read the cluster's Argo CD apps: the cluster answered 401")
	}
	x.look()
	if x.d.Done || x.problem != "" || x.d.Doing(func(string, string) int64 { return 0 }) != "reading the cluster for infra" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	x.now = merged + 31*60
	x.look()
	got := x.d.Targets[0]
	if x.problem != "" || got.Late != 30*60 || got.Cluster != "strip-owner can't read the cluster's Argo CD apps: the cluster answered 401" {
		t.Fatalf("%+v %q", got, x.problem)
	}
	if step, _, _, late := x.d.Now(func(string, string) int64 { return 0 }); step != records.StepReading || late != 30*60 {
		t.Fatalf("%q %d", step, late)
	}
}

// tag puts a tag on commit in repo, newest first, as Forgejo lists them.
func (x *delivery) tag(repo, name, commit string) {
	g := forgejo.Tag{Name: name}
	g.Commit.SHA = commit
	x.f.tags[repo] = append([]forgejo.Tag{g}, x.f.tags[repo]...)
}

// nelsong6/forgejo's way (AHT-148): main's CI tags a component's build, publishes its
// image under the version and opens a PR pinning it, so the cluster runs the change only
// once that PR is merged and synced, whatever main's merge says.
func TestAComponentBuildIsDeliveredWhenTheClusterRunsItsPin(t *testing.T) {
	x := newDelivery(t, "o/forgejo")
	x.n.Release = records.CheckPassed
	x.tag("o/forgejo", "runner-docker-v29.8.2.0", "a0")
	x.tag("o/forgejo", "forgejo-v17.0.1.3", "a1")
	x.tag("o/forgejo", "forgejo-v17.0.1.4", "m1")
	x.f.history["o/forgejo@m1"] = []string{"m1", "a1", "a0"}
	server := app("forgejo", "o/forgejo", "m1", "forgejo.romaine.life/o/forgejo:v17.0.1.3@sha256:00")
	server.Images = append(server.Images, "forgejo.romaine.life/o/runner-docker:v29.8.2.0", "ghcr.io/x/postgres:18")
	x.onCluster(server)
	x.look()
	if x.d.Done || x.problem != "" || x.d.Targets[0].Cluster != "forgejo runs forgejo:v17.0.1.3, built before the change" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	// The pin PR merges and Argo CD syncs it.
	server.Sources[0].Revision = "pin"
	server.Images[0] = "forgejo.romaine.life/o/forgejo:v17.0.1.4@sha256:11"
	x.f.history["o/forgejo@pin"] = []string{"pin", "m1", "a1", "a0"}
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// A change no build of a component holds (a CI change, say) didn't rebuild it: the
// cluster runs the change once it has synced the merge.
func TestAComponentTheChangeDidNotRebuildHoldsNothing(t *testing.T) {
	x := newDelivery(t, "o/forgejo")
	x.n.Release = records.CheckPassed
	x.tag("o/forgejo", "forgejo-v17.0.1.3", "a1")
	x.f.history["o/forgejo@m1"] = []string{"m1", "a1"}
	x.onCluster(app("forgejo", "o/forgejo", "m1", "forgejo.romaine.life/o/forgejo:v17.0.1.3"))
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// spotify-player's way (AGT-29): Argo CD synced past the merge while the app, named
// otherwise, still ran the last release's image of the repo, which isn't the change running.
func TestAnAppRunningItsRepositorysImageAtAnOlderReleaseWaits(t *testing.T) {
	x := newDelivery(t, "o/player")
	x.n.Release = records.CheckRunning
	x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"o/player": {"suites": ["cluster-service", "release"]}}}`
	session := app("session", "o/player", "m1", "forgejo.romaine.life/o/player:v0.25.1.2@sha256:00")
	x.onCluster(session)
	x.release("o/player", "v0.25.1.3", "m1", 30, false)
	x.now += 60
	x.look()
	if x.d.Done || x.problem != "" || x.d.Targets[0].Cluster != "session runs player:v0.25.1.2, not v0.25.1.3 yet" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	session.Images = []string{"forgejo.romaine.life/o/player:v0.25.1.3@sha256:11"}
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// spotify-player's v0.25.1.5 (AGT-35): a release whose image inputs are unchanged builds no
// image and carries the last one on, naming it in its image.txt. The app running that
// image runs the change; one still on an older image waits for the carried one.
func TestAReleaseCarryingItsLastImageOnWaitsForThatImage(t *testing.T) {
	x := newDelivery(t, "o/player")
	x.n.Release = records.CheckRunning
	x.f.files[suitesRepo+"@main:fleet.json"] = `{"repos": {"o/player": {"suites": ["cluster-service", "release"]}}}`
	x.f.files["o/player@release/v0.25.1.5:image.txt"] = "forgejo.romaine.life/o/player:v0.25.1.4@sha256:11\n"
	session := app("session", "o/player", "m1", "forgejo.romaine.life/o/player:v0.25.1.3@sha256:00")
	x.onCluster(session)
	x.release("o/player", "v0.25.1.5", "m1", 30, false)
	x.now += 60
	x.look()
	if x.d.Done || x.problem != "" || x.d.Targets[0].Cluster != "session runs player:v0.25.1.3, not v0.25.1.4 yet" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	session.Images = []string{"forgejo.romaine.life/o/player:v0.25.1.4@sha256:11"}
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}

// chess-tactics' v0.1.541 (ROLAT-6): a web-app suite repo's image is on ACR, named after
// the repo. Argo CD synced a later commit holding the merge while the app still ran the last
// release's image, which isn't the change running.
func TestAnAppRunningItsWebImageAtAnOlderReleaseWaits(t *testing.T) {
	x := newDelivery(t, "o/chess")
	x.n.Release = records.CheckRunning
	web := app("chess", "o/chess", "m1", "romainecr.azurecr.io/chess:v0.1.540@sha256:00")
	x.onCluster(web)
	x.release("o/chess", "v0.1.541", "m1", 30, false)
	x.now += 60
	x.look()
	if x.d.Done || x.problem != "" || x.d.Targets[0].Cluster != "chess runs chess:v0.1.540, not v0.1.541 yet" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
	web.Images = []string{"romainecr.azurecr.io/chess:v0.1.541@sha256:11"}
	x.look()
	if !x.d.Done || x.problem != "" {
		t.Fatalf("%+v %q", x.d, x.problem)
	}
}
