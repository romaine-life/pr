package pr

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

const (
	clusterUUID  = "46556cdc-6e86-4339-a710-41f138886d46"
	upstairsUUID = "96b63122-b3e0-4919-8491-6d229e7359ca"
)

// runnersForgejo holds the home's two runners as they were on 2026-11-28, cluster with the
// given status, one org's waiting and running jobs, and run 1590 of o/r with the jobs
// given. The running job's log names cluster as the runner that took it.
func runnersForgejo(t *testing.T, cluster string, jobs []forgejo.Job) *forgejo.Client {
	runners := []forgejo.Runner{
		{ID: 17, UUID: upstairsUUID, Name: "upstairspc", Status: "idle", Labels: []string{"windows", "windows-latest"}},
		{ID: 18, UUID: clusterUUID, Name: "cluster", Status: cluster, Labels: []string{"cluster", "linux", "ubuntu-latest"}},
	}
	queue := []forgejo.RunnerJob{
		{ID: 900, Name: "scope", Status: "waiting", RunsOn: []string{"ubuntu-latest"}, HTMLURL: "https://forgejo.romaine.life/o/r/actions/runs/1590/jobs/0/attempt/1"},
		{ID: 901, Name: "scope", Status: "waiting", RunsOn: []string{"ubuntu-latest"}, HTMLURL: "https://forgejo.romaine.life/o/other/actions/runs/7/jobs/0/attempt/1"},
		{ID: 902, Name: "home-sync", Status: "waiting", HTMLURL: "https://forgejo.romaine.life/o/r/actions/runs/1591/jobs/0/attempt/1"},
		{ID: 800, Name: "build", Status: "running", RunsOn: []string{"ubuntu-latest"}, HTMLURL: "https://forgejo.romaine.life/o/busy/actions/runs/3/jobs/1/attempt/1"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		switch p := r.URL.Path; {
		case p == "/user/orgs" && page == "1":
			fmt.Fprint(w, `[{"username":"o"}]`)
		case (p == "/orgs/o/actions/runners" || p == "/repos/o/r/actions/runners") && page == "1":
			writeJSON(w, runners)
		case p == "/user/orgs" || p == "/orgs/o/actions/runners" || p == "/repos/o/r/actions/runners":
			fmt.Fprint(w, `[]`)
		case p == "/orgs/o/actions/runners/jobs":
			writeJSON(w, queue)
		case p == "/repos/o/busy/actions/jobs/800/logs":
			fmt.Fprintf(w, "2026-11-28T18:56:15.4824768Z Runner %s (version:v13.2.0.0) received task 65222 of job build, triggered by event: pull_request\n", clusterUUID)
		case p == "/repos/o/r/actions/runs" && r.URL.Query().Get("run_number") == "1590":
			fmt.Fprint(w, `{"workflow_runs":[{"id":27700,"status":"waiting"}]}`)
		case p == "/repos/o/r/actions/runs/27700/jobs":
			writeJSON(w, jobs)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return &forgejo.Client{Base: server.URL, HTTP: server.Client()}
}

func runJob(id int64, index int, name, status string, runsOn []string, needs ...string) forgejo.Job {
	return forgejo.Job{ID: id, Name: name, Status: status, RunsOn: runsOn, Needs: needs,
		HTMLURL: fmt.Sprintf("https://forgejo.romaine.life/o/r/actions/runs/1590/jobs/%d/attempt/1", index)}
}

func runnersOut(t *testing.T, c *forgejo.Client, target *LogTarget, job string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runners(c, target, job, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func TestRunnersSaysEveryRunnerThatCanTakeItIsOffline(t *testing.T) {
	jobs := []forgejo.Job{
		runJob(900, 0, "scope", "waiting", []string{"ubuntu-latest"}),
		runJob(903, 1, "module", "blocked", []string{"ubuntu-latest"}, "scope"),
		runJob(904, 2, "reserve", "blocked", []string{"ubuntu-latest"}, "scope"),
	}
	c := runnersForgejo(t, "offline", jobs)
	out := runnersOut(t, c, &LogTarget{Repo: "o/r", Run: 1590, Job: -1}, "")
	wantLines(t, out,
		"== scope (waiting)\nhttps://forgejo.romaine.life/o/r/actions/runs/1590/jobs/0/attempt/1\nneeds a runner with: ubuntu-latest\n",
		"  cluster: offline, labels cluster, linux, ubuntu-latest\n",
		"every runner that can take it is offline\n",
		"1 other waiting jobs need the same runners",
		"2 more wait for the jobs they need, not a runner: module; reserve\n")
	if strings.Contains(out, "upstairspc") {
		t.Errorf("upstairspc lacks ubuntu-latest, so it isn't one that can take scope:\n%s", out)
	}
}

func TestRunnersSaysWhatABusyRunnerIsRunning(t *testing.T) {
	c := runnersForgejo(t, "active", []forgejo.Job{runJob(900, 0, "scope", "waiting", []string{"ubuntu-latest"})})
	out := runnersOut(t, c, &LogTarget{Repo: "o/r", Run: 1590, Job: 0}, "")
	wantLines(t, out,
		"  cluster: active, labels cluster, linux, ubuntu-latest\n    running build: https://forgejo.romaine.life/o/busy/actions/runs/3/jobs/1/attempt/1\n")
	if strings.Contains(out, "offline") || strings.Contains(out, "idle") {
		t.Errorf("cluster is online and busy:\n%s", out)
	}
}

func TestRunnersSaysAnIdleRunnerIsNotTheWait(t *testing.T) {
	c := runnersForgejo(t, "idle", []forgejo.Job{runJob(900, 0, "scope", "waiting", []string{"ubuntu-latest"})})
	out := runnersOut(t, c, &LogTarget{Repo: "o/r", Run: 1590, Job: -1}, "scope")
	wantLines(t, out, "cluster is idle and has those labels, so no runner is what it waits on\n")
}

func TestRunnersSaysWhatNoRunnerHas(t *testing.T) {
	c := runnersForgejo(t, "idle", []forgejo.Job{runJob(900, 0, "scope", "waiting", []string{"ubuntu-latest", "gpu"})})
	out := runnersOut(t, c, &LogTarget{Repo: "o/r", Run: 1590, Job: -1}, "")
	wantLines(t, out,
		"no runner has all of those labels, so it waits until one does:\n",
		"  upstairspc (idle) has windows, windows-latest; lacks ubuntu-latest, gpu\n",
		"  cluster (idle) has cluster, linux, ubuntu-latest; lacks gpu\n")
}

func TestRunnersSaysAJobNamingNoLabelsGoesToNoRunner(t *testing.T) {
	c := runnersForgejo(t, "idle", []forgejo.Job{runJob(900, 0, "home-sync", "waiting", nil)})
	out := runnersOut(t, c, &LogTarget{Repo: "o/r", Run: 1590, Job: -1}, "")
	wantLines(t, out, "its runs-on names no runner labels, and Forgejo gives such a job to no runner\n")
}

func TestRunnersWithNoTargetListsEveryRunner(t *testing.T) {
	c := runnersForgejo(t, "active", nil)
	out := runnersOut(t, c, nil, "")
	wantLines(t, out,
		"  upstairspc: idle, labels windows, windows-latest\n  cluster: active, labels cluster, linux, ubuntu-latest\n    running build: https://forgejo.romaine.life/o/busy/actions/runs/3/jobs/1/attempt/1\n    could take 2 waiting jobs\n",
		"no runner can take home-sync, which names no runner labels: https://forgejo.romaine.life/o/r/actions/runs/1591/jobs/0/attempt/1\n")
}
