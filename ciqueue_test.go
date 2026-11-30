package pr

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// ciQueueForgejo holds org o's waiting and running jobs: o/r's run 5 with deploy waiting on
// build, which ended at 20:04; o/r's run 6 with two jobs waiting since it was created at
// 20:06; and o/other's run 7 with a Windows job waiting.
func ciQueueForgejo(t *testing.T, queue []forgejo.RunnerJob) *forgejo.Client {
	page := func(repo string, run int) string {
		return fmt.Sprintf("https://forgejo.romaine.life/%s/actions/runs/%d/jobs/0/attempt/1", repo, run)
	}
	if queue == nil {
		queue = []forgejo.RunnerJob{
			{ID: 1, Name: "deploy", Status: "waiting", RunsOn: []string{"ubuntu-latest"}, Needs: []string{"build"}, HTMLURL: page("o/r", 5)},
			{ID: 2, Name: "scope", Status: "waiting", RunsOn: []string{"ubuntu-latest"}, HTMLURL: page("o/r", 6)},
			{ID: 3, Name: "check", Status: "waiting", RunsOn: []string{"ubuntu-latest"}, HTMLURL: page("o/r", 6)},
			{ID: 4, Name: "lint", Status: "waiting", RunsOn: []string{"windows-latest"}, HTMLURL: page("o/other", 7)},
			{ID: 5, Name: "build", Status: "running", RunsOn: []string{"ubuntu-latest"}, HTMLURL: page("o/busy", 1)},
		}
	}
	build := forgejo.Job{ID: 10, Name: "build", Status: "success", TaskID: 110,
		Steps: []forgejo.Step{{Number: 0, Name: "Set up job", Status: "success",
			Started: "2026-11-29T20:01:00-08:00", Stopped: "2026-11-29T20:04:00-08:00"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		number := r.URL.Query().Get("run_number")
		switch p := r.URL.Path; {
		case p == "/user/orgs" && r.URL.Query().Get("page") == "1":
			fmt.Fprint(w, `[{"username":"o"}]`)
		case p == "/user/orgs":
			fmt.Fprint(w, `[]`)
		case p == "/orgs/o/actions/runners/jobs":
			writeJSON(w, queue)
		case p == "/repos/o/r/actions/runs" && number == "5":
			fmt.Fprint(w, `{"workflow_runs":[{"id":50,"workflow_id":"release/ci.yml","status":"running","created":"2026-11-29T20:00:00-08:00","title":"Fix the thing (#3)","prettyref":"main","trigger_event":"push"}]}`)
		case p == "/repos/o/r/actions/runs" && number == "6":
			fmt.Fprint(w, `{"workflow_runs":[{"id":60,"workflow_id":"default/ci.yml","status":"waiting","created":"2026-11-29T20:06:00-08:00","title":"Take the newest fzt","prettyref":"#12","trigger_event":"pull_request"}]}`)
		case p == "/repos/o/other/actions/runs" && number == "7":
			fmt.Fprint(w, `{"workflow_runs":[{"id":70,"workflow_id":"go/ci.yml","status":"waiting","created":"2026-11-29T20:08:30-08:00","title":"Suite Go dependencies","prettyref":"main","trigger_event":"workflow_dispatch"}]}`)
		case p == "/repos/o/r/actions/runs/50/jobs":
			writeJSON(w, []forgejo.Job{{ID: 10, Name: "build", Status: "success", TaskID: 110},
				{ID: 1, Name: "deploy", Status: "waiting", Needs: []string{"build"}}})
		case p == "/repos/o/r/actions/jobs/10":
			writeJSON(w, build)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return &forgejo.Client{Base: server.URL, HTTP: server.Client()}
}

func TestCIQueueSaysWhoseJobsWaitAndHowLong(t *testing.T) {
	zone := time.FixedZone("PST", -8*3600)
	now := time.Date(2026, 11, 29, 20, 10, 0, 0, zone)
	var out bytes.Buffer
	if err := ciQueue(ciQueueForgejo(t, nil), zone, now, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	flat := strings.Join(strings.Fields(got), " ")
	for _, want := range []string{
		"4 jobs waiting for a runner, in 3 runs of 2 repos; 1 running",
		"3 need ubuntu-latest 1 need windows-latest",
		"o/r: 3 waiting",
		`run 5 release/ci.yml (push on main): "Fix the thing (#3)", created 8:00:00 PM, https://forgejo.romaine.life/o/r/actions/runs/5`,
		"deploy waited 6m0s needs ubuntu-latest", // from build's end, not the run's creation
		`run 6 default/ci.yml (pull_request on #12): "Take the newest fzt"`,
		"scope waited 4m0s needs ubuntu-latest",
		"check waited 4m0s needs ubuntu-latest",
		"o/other: 1 waiting",
		`run 7 go/ci.yml (workflow_dispatch on main): "Suite Go dependencies"`,
		"lint waited 1m30s needs windows-latest",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	// The repo with the most waiting first, and in it the run waiting longest.
	if i, j, k := strings.Index(got, "o/r:"), strings.Index(got, "run 5 "), strings.Index(got, "run 6 "); !(i < j && j < k && k < strings.Index(got, "o/other:")) {
		t.Errorf("out of order:\n%s", got)
	}
}

func TestCIQueueWithNothingWaiting(t *testing.T) {
	var out bytes.Buffer
	queue := []forgejo.RunnerJob{{ID: 5, Name: "build", Status: "running", HTMLURL: "https://forgejo.romaine.life/o/busy/actions/runs/1/jobs/0/attempt/1"}}
	if err := ciQueue(ciQueueForgejo(t, queue), time.UTC, time.Now(), &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "no job is waiting for a runner; 1 running\n" {
		t.Errorf("got %q", got)
	}
}
