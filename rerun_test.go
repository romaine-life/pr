package pr

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// rerunForgejo holds run 550, API id 19347, as fzt-terminal's release run was when
// its pcs job failed: home-sync needs pcs under a reusable workflow's namespace, and
// dispatch needs home-sync. It records the job ids it was asked to rerun.
func rerunForgejo(t *testing.T, jobs []forgejo.Job) (*forgejo.Client, *[]string) {
	var reran []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/")
		switch {
		case r.Method == "GET" && path == "runs" && r.URL.Query().Get("run_number") == "550":
			fmt.Fprint(w, `{"workflow_runs":[{"id":19347,"status":"failure"}]}`)
		case r.Method == "GET" && path == "runs/19347/jobs":
			writeJSON(w, jobs)
		case r.Method == "POST" && strings.HasPrefix(path, "jobs/") && strings.HasSuffix(path, "/rerun"):
			reran = append(reran, strings.Split(path, "/")[1])
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return &forgejo.Client{Base: server.URL, HTTP: server.Client()}, &reran
}

func releaseJobs() []forgejo.Job {
	at := func(id int64, index int, name, status string, needs ...string) forgejo.Job {
		return forgejo.Job{ID: id, Name: name, Status: status, Needs: needs,
			HTMLURL: fmt.Sprintf("https://forgejo.romaine.life/o/r/actions/runs/550/jobs/%d/attempt/1", index)}
	}
	return []forgejo.Job{
		at(103022, 0, "scope", "success"),
		at(103026, 3, "finalize", "success", "scope"),
		at(103051, 15, "pcs", "failure", "__namespace..finalize"),
		at(103052, 16, "prune-releases", "skipped", "pcs", "__namespace..finalize"),
		at(103050, 14, "home-sync", "failure", "__namespace.ecb59.pcs", "__namespace.ecb59.prune-releases", "finalize"),
		at(103029, 5, "dispatch", "skipped", "scope", "finalize", "home-sync"),
	}
}

func TestRerunTakesTheFirstFailureAndSaysWhatFollows(t *testing.T) {
	c, reran := rerunForgejo(t, releaseJobs())
	var out bytes.Buffer
	if err := rerun(c, LogTarget{Repo: "o/r", Run: 550, Job: -1}, "", &out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*reran, []string{"103051"}) {
		t.Errorf("reran %v, want only pcs: home-sync failed because pcs did", *reran)
	}
	for _, want := range []string{"reran pcs, with prune-releases, home-sync, dispatch after it",
		"https://forgejo.romaine.life/o/r/actions/runs/550\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestRerunTakesTheJobNamedByURLOrName(t *testing.T) {
	c, reran := rerunForgejo(t, releaseJobs())
	if err := rerun(c, LogTarget{Repo: "o/r", Run: 550, Job: 0}, "", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := rerun(c, LogTarget{Repo: "o/r", Run: 550, Job: -1}, "finalize", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*reran, []string{"103022", "103026"}) {
		t.Errorf("reran %v, want scope by its URL's place, then finalize by name", *reran)
	}
	if err := rerun(c, LogTarget{Repo: "o/r", Run: 550, Job: -1}, "nope", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "scope, finalize") {
		t.Errorf("a wrong name lists the right ones: %v", err)
	}
}

func TestRerunWithNothingFailedSaysSo(t *testing.T) {
	jobs := releaseJobs()[:2]
	c, reran := rerunForgejo(t, jobs)
	err := rerun(c, LogTarget{Repo: "o/r", Run: 550, Job: -1}, "", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "nothing failed") || len(*reran) != 0 {
		t.Errorf("%v, reran %v", err, *reran)
	}
}
