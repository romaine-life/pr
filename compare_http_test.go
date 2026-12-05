// The commands that read Forgejo and print, side by side with the Rust crate's (ATT-134):
// TestCompareHTTP builds seeded Forgejo sites (a PR's head statuses, its runs, their jobs and
// steps, job logs, workflow files, the organization's runners and their jobs), serves each
// from a stand-in by path, runs logs (a read, one step, an attempt, a job by name, a follow),
// times, the CI queue, runners and rerun against it, and writes what each printed and
// answered, with every request and the answer it got, into CMP_DIR/http.jsonl. The Rust
// crate's compare test serves the same answers from its own stand-in and runs the same.
// Skipped unless CMP_DIR is set.

package pr

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.romaine.life/ordos/forgejo-api"
)

// cmpAnswer is one exchange with the stand-in: the request as a key (method, path with its
// query, and any Range) and the answer.
type cmpAnswer struct {
	Key    string `json:"key"`
	Status int    `json:"status"`
	Type   string `json:"type"`
	Body   string `json:"body"`
}

// cmpSite is a seeded Forgejo: answers by request.
type cmpSite struct {
	r       *rand.Rand
	repo    string
	runs    map[int]forgejo.Run
	jobs    map[int64][]forgejo.Job
	logs    map[int64]string
	noLog   map[int64]int // status a log read answers instead, 404 or 500
	status  []forgejo.Status
	files   map[string]string
	orgJobs []forgejo.RunnerJob
	runners []forgejo.Runner
	mu      sync.Mutex
	seen    []cmpAnswer
}

func (s *cmpSite) answer(method, path, rng string) (int, string, string) {
	j := func(v any) (int, string, string) {
		b, _ := json.Marshal(v)
		return 200, "application/json", string(b)
	}
	notFound := func() (int, string, string) { return 404, "application/json", `{"message":"not found"}` }
	repo := "/api/v1/repos/" + s.repo
	if m := regexp.MustCompile(`^/api/v1/(user/orgs|orgs/romaine-life/actions/runners\?visible=true&|repos/[^/]+/[^/]+/actions/runners\?visible=true&)[?]?limit=50&page=(\d+)$`).FindStringSubmatch(path); m != nil {
		if m[2] != "1" {
			return j([]any{})
		}
		switch {
		case m[1] == "user/orgs":
			return j([]map[string]string{{"username": "romaine-life"}})
		default:
			return j(s.runners)
		}
	}
	switch {
	case method == "POST" && strings.HasSuffix(path, "/rerun"):
		if strings.Contains(path, "/jobs/13") {
			return 403, "application/json", `{"message":"forbidden"}`
		}
		return 200, "application/json", `{}`
	case path == repo+"/pulls/7":
		return j(map[string]any{"number": 7, "head": map[string]string{"sha": "h1", "ref": "b"}, "base": map[string]string{"ref": "main"}})
	case path == repo+"/commits/h1/status?limit=100":
		return j(map[string]any{"statuses": s.status})
	case path == "/api/v1/orgs/romaine-life/actions/runners/jobs":
		return j(s.orgJobs)
	case strings.HasPrefix(path, repo+"/actions/variables/"):
		return notFound()
	}
	if m := regexp.MustCompile(`^` + regexp.QuoteMeta(repo) + `/actions/runs\?run_number=(\d+)&limit=1$`).FindStringSubmatch(path); m != nil {
		var n int
		fmt.Sscan(m[1], &n)
		if run, ok := s.runs[n]; ok {
			return j(map[string]any{"workflow_runs": []forgejo.Run{run}})
		}
		return j(map[string]any{"workflow_runs": []forgejo.Run{}})
	}
	if m := regexp.MustCompile(`^` + regexp.QuoteMeta(repo) + `/actions/runs/(\d+)/jobs$`).FindStringSubmatch(path); m != nil {
		var id int64
		fmt.Sscan(m[1], &id)
		return j(s.jobs[id])
	}
	if m := regexp.MustCompile(`^` + regexp.QuoteMeta(repo) + `/actions/jobs/(\d+)$`).FindStringSubmatch(path); m != nil {
		var id int64
		fmt.Sscan(m[1], &id)
		for _, list := range s.jobs {
			for _, job := range list {
				if job.ID == id {
					return j(job)
				}
			}
		}
		return notFound()
	}
	if m := regexp.MustCompile(`^` + regexp.QuoteMeta(repo) + `/actions/jobs/(\d+)/logs`).FindStringSubmatch(path); m != nil {
		var id int64
		fmt.Sscan(m[1], &id)
		if code, ok := s.noLog[id]; ok {
			if code == 404 {
				return 404, "application/json", `{"message":"file does not exist"}`
			}
			return 500, "application/json", `{"message":"internal"}`
		}
		text := s.logs[id]
		if rng != "" {
			var from int
			fmt.Sscanf(rng, "bytes=%d-", &from)
			if from >= len(text) {
				return 416, "text/plain", ""
			}
			text = text[from:]
		}
		return 200, "text/plain", text
	}
	if m := regexp.MustCompile(`^` + regexp.QuoteMeta(repo) + `/raw/(.+)\?ref=(.*)$`).FindStringSubmatch(path); m != nil {
		if f, ok := s.files[m[1]]; ok {
			return 200, "text/plain", f
		}
		return notFound()
	}
	return notFound()
}

func (s *cmpSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	key := r.Method + " " + r.URL.RequestURI() + " " + r.Header.Get("Range")
	code, typ, body := s.answer(r.Method, r.URL.RequestURI(), r.Header.Get("Range"))
	s.mu.Lock()
	s.seen = append(s.seen, cmpAnswer{Key: key, Status: code, Type: typ, Body: body})
	s.mu.Unlock()
	w.Header().Set("Content-Type", typ)
	w.WriteHeader(code)
	io.WriteString(w, body)
}

var cmpLogText = []string{"2026-12-05T10:00:00.1Z Set up job\n", "\x1b[31merror: boom\x1b[0m\n", "ok\n", "line\n", "Runner 0123abcd-0123-4567-89ab-0123456789ab (version:v1) received task\n",
	"failed to fetch\n", "unchanged\n", "  indented\r\n", "partial"}

func cmpSiteOf(r *rand.Rand) *cmpSite {
	one := func(xs ...string) string { return xs[r.IntN(len(xs))] }
	s := &cmpSite{r: r, repo: "romaine-life/x", runs: map[int]forgejo.Run{}, jobs: map[int64][]forgejo.Job{}, logs: map[int64]string{},
		noLog: map[int64]int{}, files: map[string]string{}}
	jobID := int64(10)
	for n := 1; n <= 3; n++ {
		if r.IntN(5) == 0 {
			continue
		}
		run := forgejo.Run{ID: int64(500 + n), Index: n, Workflow: one("ci.yml", "release/ci.yml", ""), Status: one("success", "failure", "running", "waiting"),
			Created: one("2026-12-05T10:00:00Z", "", "2026-12-05T09:00:00-08:00"), Stopped: one("2026-12-05T10:20:00Z", ""), Title: one("", "the change", "q\"uote"),
			Ref: one("", "main"), Trigger: one("", "push", "pull_request"), CommitSHA: "h1",
			HTMLURL: fmt.Sprintf("https://%s/%s/actions/runs/%d", forgejo.Host, s.repo, n)}
		s.runs[n] = run
		var jobs []forgejo.Job
		for k := r.IntN(4); k > 0; k-- {
			jobID++
			job := forgejo.Job{ID: jobID, Name: one("build", "test", "deliver", "build (rust, linux)", "lint"),
				Status: one("success", "failure", "skipped", "running", "waiting", "blocked", "cancelled"), TaskID: int64(r.IntN(3)),
				HTMLURL: fmt.Sprintf("https://%s/%s/actions/runs/%d/jobs/%d", forgejo.Host, s.repo, n, len(jobs)),
				RunsOn:  [][]string{nil, {"ubuntu-latest"}, {"windows", "self-hosted"}}[r.IntN(3)]}
			for q := r.IntN(2); q > 0; q-- {
				job.Needs = append(job.Needs, one("build", "__namespace.h.lint", "test"))
			}
			for q := r.IntN(4); q > 0; q-- {
				job.Steps = append(job.Steps, forgejo.Step{Number: q, Name: one("Set up job", "Run tests", "Complete job"),
					Status: one("success", "failure", "skipped", "running"), Started: one("2026-12-05T10:01:00Z", "", "2026-12-05T10:02:30Z"),
					Stopped: one("2026-12-05T10:05:00Z", "")})
			}
			if r.IntN(3) == 0 {
				job.Outputs = map[string]string{"delivered": one("published v1.2.3", "none\nmore")}
			}
			switch r.IntN(5) {
			case 0:
				s.noLog[job.ID] = 404
			case 1:
				s.noLog[job.ID] = 500
			default:
				var b strings.Builder
				for q := r.IntN(60); q > 0; q-- {
					b.WriteString(cmpLogText[r.IntN(len(cmpLogText))])
				}
				s.logs[job.ID] = b.String()
			}
			jobs = append(jobs, job)
		}
		s.jobs[run.ID] = jobs
		if run.Workflow == "ci.yml" && r.IntN(2) == 0 {
			s.files[".forgejo/workflows/ci.yml"] = one("jobs:\n  build:\n    if: github.ref == 'main'\n  deliver:\n    needs: [build]\n", "jobs: [x]\n")
		}
		for k := r.IntN(4); k > 0; k-- {
			s.status = append(s.status, forgejo.Status{Context: one("ci / build (push)", "ci / test (push)", "ci / deliver (push)"),
				Status: one("success", "failure", "pending", "skipped", "warning"), Description: one("Successful in 1m", blockedJob, "Failing after 2s"),
				TargetURL: fmt.Sprintf("/%s/actions/runs/%d/jobs/%d", s.repo, n, r.IntN(3))})
		}
	}
	for k := r.IntN(4); k > 0; k-- {
		n := 1 + r.IntN(3)
		s.orgJobs = append(s.orgJobs, forgejo.RunnerJob{ID: int64(20 + k), Name: one("build", "deliver", "lint"), Status: one("waiting", "running", "success"),
			RunsOn: [][]string{nil, {"ubuntu-latest"}, {"windows"}}[r.IntN(3)], Needs: [][]string{nil, {"build"}}[r.IntN(2)],
			HTMLURL: fmt.Sprintf("https://%s/%s/actions/runs/%d/jobs/%d", forgejo.Host, s.repo, n, r.IntN(3))})
	}
	for k := r.IntN(3); k > 0; k-- {
		s.runners = append(s.runners, forgejo.Runner{ID: int64(k), UUID: "0123abcd-0123-4567-89ab-0123456789ab", Name: fmt.Sprint("runner", k),
			Status: one("idle", "active", "offline"), Labels: [][]string{{"ubuntu-latest"}, {"windows", "self-hosted"}, nil}[r.IntN(3)]})
	}
	return s
}

type cmpCall struct {
	Fn  string `json:"fn"`
	Arg any    `json:"arg"`
	Out string `json:"out"`
	Err string `json:"err"`
}

func TestCompareHTTP(t *testing.T) {
	dir := os.Getenv("CMP_DIR")
	if dir == "" {
		t.Skip("CMP_DIR not set")
	}
	f, err := os.Create(filepath.Join(dir, "http.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	defer bw.Flush()
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	followEvery = 0
	r := rand.New(rand.NewPCG(134, 80))
	now := time.Date(2026, 12, 5, 10, 30, 0, 0, time.UTC)
	for i := 0; i < 200; i++ {
		s := cmpSiteOf(r)
		srv := httptest.NewServer(s)
		c := &forgejo.Client{Base: srv.URL + "/api/v1", Token: "t", HTTP: srv.Client()}
		var calls []cmpCall
		run := func(fn string, arg any, f func(w io.Writer) error) {
			var b strings.Builder
			err := f(&b)
			calls = append(calls, cmpCall{Fn: fn, Arg: arg, Out: b.String(), Err: errText(err)})
		}
		pr := LogTarget{PR: Ref{Repo: s.repo, Number: 7, Host: forgejo.Host}, Repo: s.repo, Job: -1}
		one := LogTarget{Repo: s.repo, Run: 1 + r.IntN(3), Job: r.IntN(3) - 1}
		targets := []LogTarget{pr, one}
		for k, tg := range targets {
			for _, opt := range []LogOptions{{Step: -1}, {Step: 1}, {Step: -1, Attempt: 1}, {Job: "build", Step: -1}, {Step: -1, Follow: true}} {
				run("logs", []any{k, opt.Job, opt.Step, opt.Attempt, opt.Follow}, func(w io.Writer) error { return logs(c, tg, opt, w) })
			}
			for _, job := range []string{"", "test"} {
				run("times", []any{k, job}, func(w io.Writer) error { return times(c, tg, job, time.UTC, now, w) })
				run("runners", []any{k, job}, func(w io.Writer) error { return runners(c, &tg, job, w) })
				run("rerun", []any{k, job}, func(w io.Writer) error { return rerun(c, tg, job, w) })
			}
		}
		run("runners_all", nil, func(w io.Writer) error { return runners(c, nil, "", w) })
		run("ci_queue", nil, func(w io.Writer) error { return ciQueue(c, time.UTC, now, w) })
		var b strings.Builder
		writeFailures(c, s.repo, s.status, &b)
		calls = append(calls, cmpCall{Fn: "write_failures", Out: b.String()})
		srv.Close()
		answers := map[string]cmpAnswer{}
		var writes []string
		for _, a := range s.seen {
			answers[a.Key] = a
			if !strings.HasPrefix(a.Key, "GET ") {
				writes = append(writes, a.Key)
			}
		}
		targetsJSON := []any{map[string]any{"repo": pr.Repo, "number": 7, "host": forgejo.Host, "run": 0, "job": -1},
			map[string]any{"repo": one.Repo, "run": one.Run, "job": one.Job}}
		if err := enc.Encode(map[string]any{"answers": answers, "writes": writes, "calls": calls, "targets": targetsJSON,
			"statuses": s.status}); err != nil {
			t.Fatal(err)
		}
	}
}
