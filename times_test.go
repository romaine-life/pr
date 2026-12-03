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

// steps is a job's steps, each running from one clock time to the next ("19:27:47").
func steps(at ...string) []forgejo.Step {
	stamp := func(s string) string { return "2026-11-29T" + s + "-08:00" }
	var out []forgejo.Step
	for i := 0; i+1 < len(at); i++ {
		out = append(out, forgejo.Step{Number: i, Name: fmt.Sprintf("step%d", i), Status: "success",
			Started: stamp(at[i]), Stopped: stamp(at[i+1])})
	}
	return out
}

// String Lab's release run 169, cut down: a matrix build, a job needing it by its
// workflow name, one needing a skipped job, and a skipped one.
func TestTimesSaysEachJobsWaitAndRun(t *testing.T) {
	scope := job(1, 0, "scope", "success")
	scope.Steps = steps("19:26:56", "19:27:10", "19:27:18")
	build := job(2, 1, "build (rust, x86_64-pc-windows-msvc)", "success")
	build.Needs = []string{"scope"}
	build.Steps = steps("19:27:47", "19:30:45", "19:31:59")
	check := job(3, 2, "check-package", "skipped")
	check.Needs, check.TaskID = []string{"build"}, 0
	finalize := job(4, 3, "finalize", "success")
	finalize.Needs = []string{"build"}
	finalize.Steps = steps("19:33:22", "19:34:18")
	deliver := job(5, 4, "deliver", "success")
	deliver.Needs = []string{"finalize", "check-package"}
	deliver.Steps = append(steps("19:37:04", "19:37:32"), forgejo.Step{Number: 1, Name: "unused", Status: "skipped"})
	c := fakeRunJobs(t, `{"id":9,"workflow_id":"release/ci.yml","status":"success","created":"2026-11-29T19:26:54-08:00","stopped":"2026-11-29T19:37:32-08:00"}`,
		deliver, scope, check, finalize, build)
	zone := time.FixedZone("PST", -8*3600)

	var out bytes.Buffer
	if err := times(c, LogTarget{Repo: "o/r", Run: 169, Job: -1}, "", zone, time.Now(), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"run 169 release/ci.yml (success): created 7:26:54 PM, over 7:37:32 PM, 10m38s",
		"scope ", "2s ", "22s",
		"1m23s", // finalize waited from the build's end, its need named without the matrix
		"2m46s", // deliver waited from finalize's end; the skipped need was ready before it
		"  skipped: check-package\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "unused") || strings.Contains(got, "so far") {
		t.Errorf("a skipped step is listed, or a finished run reads as going:\n%s", got)
	}
	// Jobs in the order they started, whatever order Forgejo lists them in.
	order := []string{"scope", "build (rust", "finalize", "deliver"}
	last := -1
	for _, name := range order {
		at := strings.Index(got, "  "+name)
		if at < last {
			t.Errorf("%s out of order in\n%s", name, got)
		}
		last = at
	}
}

// Each job's outputs are listed under its row, by name, as its task set them: the delivered
// output a job sets is how its delivery is read (FORGEJO-75, SO-4).
func TestTimesListsEachJobsOutputs(t *testing.T) {
	scope := job(1, 0, "scope", "success")
	scope.Steps = steps("19:26:56", "19:27:10")
	scope.Outputs = map[string]string{"suites": `["release"]`, "delivered": "none", "notes": "a\nb"}
	deliver := job(2, 1, "deliver", "success")
	deliver.Needs = []string{"scope"}
	deliver.Steps = steps("19:27:20", "19:27:40")
	deliver.Outputs = map[string]string{"delivered": "published v1.2.3"}
	check := job(3, 2, "check", "success")
	check.Needs = []string{"scope"}
	check.Steps = steps("19:27:20", "19:27:30")
	c := fakeRunJobs(t, `{"id":9,"workflow_id":"release/ci.yml","status":"success","created":"2026-11-29T19:26:54-08:00","stopped":"2026-11-29T19:27:40-08:00"}`,
		scope, deliver, check)

	var out bytes.Buffer
	if err := times(c, LogTarget{Repo: "o/r", Run: 169, Job: -1}, "", time.UTC, time.Now(), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	// After the table, in its order, each job's by name; none for a job that set none.
	want := "  scope output delivered: none\n" +
		"  scope output notes: a\\nb\n" +
		"  scope output suites: [\"release\"]\n" +
		"  deliver output delivered: published v1.2.3\n"
	if !strings.HasSuffix(got, want) {
		t.Errorf("outputs: want the output ending\n%s\ngot\n%s", want, got)
	}
	if n := strings.Count(got, " output "); n != 4 {
		t.Errorf("%d output lines, want 3 of scope's and 1 of deliver's:\n%s", n, got)
	}
}

// A run caught midway says how long it, its running job and that job's running step
// have gone so far, and how long a job ready to run has waited for a runner so far;
// a running job's finished steps don't read as its end (SES-351).
func TestTimesSaysWhereARunningRunIs(t *testing.T) {
	scope := job(1, 0, "scope", "success")
	scope.Steps = steps("20:00:30", "20:01:00")
	build := job(2, 1, "build", "running")
	build.Needs = []string{"scope"}
	build.Steps = append(steps("20:01:10", "20:02:00"),
		forgejo.Step{Number: 1, Name: "cargo build", Status: "running", Started: "2026-11-29T20:02:00-08:00"},
		forgejo.Step{Number: 2, Name: "Complete job", Status: "waiting"})
	lint := job(3, 2, "lint", "waiting")
	lint.Needs = []string{"scope"}
	deliver := job(4, 3, "deliver", "blocked")
	deliver.Needs = []string{"build"}
	c := fakeRunJobs(t, `{"id":9,"workflow_id":"rust/ci.yml","status":"running","created":"2026-11-29T20:00:00-08:00","stopped":"2026-11-29T20:02:00-08:00"}`,
		scope, build, lint, deliver)
	zone := time.FixedZone("PST", -8*3600)
	now := time.Date(2026, 11, 29, 20, 10, 0, 0, zone)

	var out bytes.Buffer
	if err := times(c, LogTarget{Repo: "o/r", Run: 172, Job: -1}, "", zone, now, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	line := func(prefix string) string {
		for _, l := range strings.Split(got, "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), prefix) {
				return strings.Join(strings.Fields(l), " ")
			}
		}
		t.Fatalf("no %q line in\n%s", prefix, got)
		return ""
	}
	for prefix, want := range map[string]string{
		"run 172":       "run 172 rust/ci.yml (running): created 8:00:00 PM, 10m0s so far,",
		"build":         "build running 10s 8m50s so far 8:01:10 PM -",
		"1 cargo build": "1 cargo build running 8m0s so far",
		"lint":          "lint waiting 9m0s so far - - -",
		"deliver":       "deliver blocked - - - -",
	} {
		if l := line(prefix); !strings.HasPrefix(l, want) {
			t.Errorf("%s: got %q, want %q", prefix, l, want)
		}
	}
}

// fakeRunJobs is a Forgejo holding one run, id 9, with these jobs.
func fakeRunJobs(t *testing.T, run string, jobs ...forgejo.Job) *forgejo.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/")
		switch {
		case path == "runs":
			fmt.Fprintf(w, `{"workflow_runs":[%s]}`, run)
		case path == "runs/9/jobs":
			writeJSON(w, jobs)
		case strings.HasPrefix(path, "jobs/"):
			for _, j := range jobs {
				if fmt.Sprint(j.ID) == strings.TrimPrefix(path, "jobs/") {
					writeJSON(w, j)
					return
				}
			}
			w.WriteHeader(404)
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(server.Close)
	return &forgejo.Client{Base: server.URL, HTTP: server.Client()}
}
