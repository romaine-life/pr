package pr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// A real failed step, run 291 of at-home-tools, as Forgejo stores it, stamps, color
// codes and Windows line ends included.
const run291Step6 = "2026-11-05T07:05:04.7583777Z \x1b[31;1m.: \x1b[0mD:\\profiles\\pwsh\\profile.ps1:5\x1b[0m\r\n" +
	"2026-11-05T07:05:21.0520476Z --- FAIL: TestDeviceTokenGitReadLive (11.34s)\n" +
	"2026-11-05T07:05:21.0520476Z     checkout_windows_test.go:156: device Git credential creation failed\n" +
	"2026-11-05T07:05:21.0520476Z FAIL\n" +
	"2026-11-05T07:05:21.1390247Z ⚙️ [runner]: RUN exit status 1\n"

func TestLogLinesRemoveStampsAndColor(t *testing.T) {
	got := logLines([]byte(run291Step6))
	want := []string{
		`.: D:\profiles\pwsh\profile.ps1:5`,
		"--- FAIL: TestDeviceTokenGitReadLive (11.34s)",
		"    checkout_windows_test.go:156: device Git credential creation failed",
		"FAIL",
		"⚙️ [runner]: RUN exit status 1",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestErrorLines(t *testing.T) {
	short := []string{"a", "b"}
	if got := errorLines(short); !slices.Equal(got, short) {
		t.Errorf("a short step prints whole: %q", got)
	}
	var long []string
	for i := range 300 {
		long = append(long, fmt.Sprintf("ok %d", i))
	}
	long[100] = "--- FAIL: TestThing (0.00s)"
	long[101] = "    x_test.go:9: the words that say why"
	got := errorLines(long)
	for _, want := range []string{"--- FAIL: TestThing (0.00s)", "    x_test.go:9: the words that say why", "ok 299"} {
		if !slices.Contains(got, want) {
			t.Errorf("lost %q from %q", want, got)
		}
	}
	if !slices.Contains(got, "... 100 lines not shown") || len(got) > 30 {
		t.Errorf("not condensed: %q", got)
	}
	var noisy []string
	for i := range 500 {
		noisy = append(noisy, fmt.Sprintf("error %d", i))
	}
	got = errorLines(noisy)
	if got[len(got)-1] != "error 499" || len(got) > failureLimit+1 {
		t.Errorf("a noisy log keeps its end, bounded: %d lines, ending %q", len(got), got[len(got)-1])
	}
}

func TestParseLogTarget(t *testing.T) {
	base := "https://forgejo.romaine.life/romaine-life/at-home-tools"
	for _, tc := range []struct {
		arg      string
		run, job int
	}{
		{base + "/actions/runs/291", 291, -1},
		{base + "/actions/runs/291/jobs/1", 291, 1},
		{base + "/actions/runs/291/jobs/1/attempt/2", 291, 1},
	} {
		got, used, err := ParseLogTarget([]string{tc.arg, "--follow"})
		if err != nil || used != 1 || got.Repo != "romaine-life/at-home-tools" || got.Run != tc.run || got.Job != tc.job {
			t.Errorf("%s: %+v %d %v", tc.arg, got, used, err)
		}
	}
	got, used, err := ParseLogTarget([]string{base + "/pulls/7"})
	if err != nil || used != 1 || got.PR.Number != 7 || got.Job != -1 {
		t.Errorf("a PR: %+v %d %v", got, used, err)
	}
	for _, args := range [][]string{
		{"romaine-life/at-home-tools", "7", "--job", "x"},
		{"forgejo.romaine.life/romaine-life/at-home-tools", "7"},
	} {
		got, used, err = ParseLogTarget(args)
		if err != nil || used != 2 || got.Repo != "romaine-life/at-home-tools" || got.PR.Number != 7 || !got.PR.onForgejo() {
			t.Errorf("%q: %+v %d %v", args, got, used, err)
		}
	}
	for _, args := range [][]string{
		{"https://github.com/o/r/pull/7"},
		{"github.com/o/r", "7"},
	} {
		if _, _, err := ParseLogTarget(args); err == nil || !strings.Contains(err.Error(), "gh run view") {
			t.Errorf("%q, on GitHub: %v", args, err)
		}
	}
}

// fakeRun is a Forgejo holding one run, number 291, with API id 1977. Log serves a job's
// log, and is called once per read, so a test can grow it between reads.
type fakeRun struct {
	mu   sync.Mutex
	jobs []forgejo.Job
	log  func(id int64, step string) (status int, body string)
}

func (f *fakeRun) client(t *testing.T) *forgejo.Client {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		const repo = "/repos/o/r/actions/"
		path := strings.TrimPrefix(r.URL.Path, repo)
		switch {
		case path == "runs":
			fmt.Fprint(w, `{"workflow_runs":[{"id":1977,"status":"failure"}]}`)
		case path == "runs/1977/jobs":
			writeJSON(w, f.jobs)
		case strings.HasPrefix(path, "jobs/") && strings.HasSuffix(path, "/logs"):
			id, _ := strconv.ParseInt(strings.Split(path, "/")[1], 10, 64)
			status, body := f.log(id, r.URL.Query().Get("step"))
			offset := 0
			if v, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok {
				offset, _ = strconv.Atoi(strings.TrimSuffix(v, "-"))
				status = 206
			}
			if offset > len(body) || (offset == len(body) && offset > 0) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.WriteHeader(status)
			fmt.Fprint(w, body[offset:])
		case strings.HasPrefix(path, "jobs/"):
			id, _ := strconv.ParseInt(strings.TrimPrefix(path, "jobs/"), 10, 64)
			for _, j := range f.jobs {
				if j.ID == id {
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

func writeJSON(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	w.Write(b)
}

func job(id int64, index int, name, status string) forgejo.Job {
	return forgejo.Job{ID: id, Name: name, Status: status, TaskID: id + 100,
		HTMLURL: fmt.Sprintf("https://x/o/r/actions/runs/291/jobs/%d/attempt/1", index)}
}

func failure(index int) forgejo.Status {
	return forgejo.Status{Context: fmt.Sprintf("CI / job%d", index), Status: "failure",
		TargetURL: fmt.Sprintf("/o/r/actions/runs/291/jobs/%d", index)}
}

func TestWriteFailuresSaysWhyForEveryFailingCheck(t *testing.T) {
	build := job(1, 0, "build", "failure")
	build.Steps = []forgejo.Step{{Number: 0, Name: "Set up job", Status: "success"}, {Number: 6, Name: "Verify", Status: "failure"}, {Number: 7, Name: "Stamp", Status: "skipped"}}
	// What Forgejo answers for a job that stopped in 0 s on a failed need.
	blocked := job(2, 1, "home-sync", "failure")
	blocked.Needs = []string{"build"}
	blocked.Steps = []forgejo.Step{{Number: 0, Name: "Set up job", Status: "failure"}}
	noSteps := job(3, 2, "cancelled-job", "cancelled")
	expired := job(4, 3, "old", "failure")
	expired.Steps = []forgejo.Step{{Number: 2, Name: "Test", Status: "failure"}}
	f := &fakeRun{jobs: []forgejo.Job{build, blocked, noSteps, expired}, log: func(id int64, step string) (int, string) {
		switch {
		case id == 1 && step == "6":
			return 200, run291Step6
		case id == 2:
			return 500, `{"message":"open logs for task 4357: dbfs open \"actions_log/\": file does not exist"}`
		case id == 3 && step == "":
			return 200, "2026-11-05T07:05:21.0Z the last it said\n"
		case id == 4:
			return 404, `{"message":"logs have expired"}`
		}
		return 500, `{"message":"wrong read"}`
	}}
	var out bytes.Buffer
	statuses := []forgejo.Status{
		failure(0), failure(1), failure(2), failure(3),
		{Context: "scan", Status: "error", Description: "3 findings", TargetURL: "https://scanner/1"},
		{Context: "fine", Status: "success"},
		{Context: "waiting", Status: "pending"},
	}
	writeFailures(f.client(t), "o/r", statuses, &out)
	got := out.String()
	for _, want := range []string{
		"step 6, Verify:",
		"--- FAIL: TestDeviceTokenGitReadLive (11.34s)",
		"device Git credential creation failed",
		"never ran, so it has no log: it needs build",
		"no step failed; the end of its log:\n    the last it said",
		"no log: logs have expired",
		"3 findings https://scanner/1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, leaked := range []string{"file does not exist", "fine", "waiting", "2026-11-05T"} {
		if strings.Contains(got, leaked) {
			t.Errorf("should not print %q:\n%s", leaked, got)
		}
	}
}

func TestWriteFailuresPrintsNothingWhenAllIsWell(t *testing.T) {
	var out bytes.Buffer
	writeFailures(nil, "o/r", []forgejo.Status{{Status: "success"}, {Status: "skipped"}, {Status: "pending"}, {Status: "warning"}}, &out)
	if out.Len() != 0 {
		t.Errorf("got %q", out.String())
	}
}

func TestWriteFailuresReportsAFailedReadAndGoesOn(t *testing.T) {
	f := &fakeRun{jobs: []forgejo.Job{job(1, 0, "build", "failure")}}
	f.log = func(int64, string) (int, string) { return 502, `{"message":"bad gateway"}` }
	var out bytes.Buffer
	writeFailures(f.client(t), "o/r", []forgejo.Status{failure(0), {Context: "other", Status: "failure", Description: "said so"}}, &out)
	for _, want := range []string{"reading its log failed: ", "bad gateway", "said so"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}

// A follow prints each line once, in order, holds a line back until it is whole, and
// carries on across the job's end.
func TestFollowPrintsEachLineOnce(t *testing.T) {
	old := followEvery
	followEvery = time.Millisecond
	defer func() { followEvery = old }()
	const stamp = "2026-11-05T17:04:17.8Z "
	reads := []string{
		"",
		stamp + "one\n" + stamp + "tw",
		stamp + "one\n" + stamp + "two\n",
		stamp + "one\n" + stamp + "two\n",
		stamp + "one\n" + stamp + "two\n" + stamp + "three\n",
	}
	f := &fakeRun{jobs: []forgejo.Job{job(1, 0, "first", "running")}}
	read := 0
	f.log = func(int64, string) (int, string) {
		body := reads[min(read, len(reads)-1)]
		read++
		if read >= len(reads) {
			f.jobs[0].Status = "failure"
		}
		if body == "" {
			return 404, `{"message":"job has not been executed yet"}`
		}
		return 200, body
	}
	var out bytes.Buffer
	err := logs(f.client(t), LogTarget{Repo: "o/r", Run: 291, Job: -1}, LogOptions{Step: -1, Follow: true, Timeout: time.Minute}, &out)
	if !errors.Is(err, ErrNotGreen) {
		t.Errorf("a failed job is not green: %v", err)
	}
	if out.String() != "one\ntwo\nthree\n" {
		t.Errorf("got %q", out.String())
	}
}

func TestFollowPrefixesLinesWhenSeveralJobsRun(t *testing.T) {
	old := followEvery
	followEvery = time.Millisecond
	defer func() { followEvery = old }()
	f := &fakeRun{jobs: []forgejo.Job{job(1, 0, "a", "success"), job(2, 1, "b", "skipped")}}
	f.log = func(id int64, _ string) (int, string) {
		if id == 1 {
			return 200, "hello\n"
		}
		return 404, `{"message":"job has not been executed yet"}`
	}
	var out bytes.Buffer
	err := logs(f.client(t), LogTarget{Repo: "o/r", Run: 291, Job: -1}, LogOptions{Step: -1, Follow: true, Timeout: time.Minute}, &out)
	if err != nil || out.String() != "[a] hello\n" {
		t.Errorf("%v %q", err, out.String())
	}
}

func TestSettled(t *testing.T) {
	running, done, failed, blocked := job(1, 0, "r", "running"), job(2, 1, "d", "success"), job(3, 2, "f", "failure"), job(4, 3, "b", "blocked")
	for _, tc := range []struct {
		name        string
		picked, all []forgejo.Job
		want        bool
	}{
		{"finished", []forgejo.Job{done}, []forgejo.Job{done}, true},
		{"running", []forgejo.Job{done, running}, []forgejo.Job{done, running}, false},
		{"waiting on its need", []forgejo.Job{blocked}, []forgejo.Job{blocked, running}, false},
		{"its need failed", []forgejo.Job{blocked}, []forgejo.Job{blocked, failed}, true},
	} {
		if settled(tc.picked, tc.all) != tc.want {
			t.Errorf("%s", tc.name)
		}
	}
}

func TestReadPicksWhatIsRunningOrFailed(t *testing.T) {
	jobs := []forgejo.Job{job(1, 0, "ok", "success"), job(2, 1, "bad", "failure"), job(3, 2, "now", "running")}
	got, err := chosen(jobs, LogTarget{Job: -1}, LogOptions{})
	if err != nil || len(got) != 2 || got[0].Name != "bad" || got[1].Name != "now" {
		t.Errorf("%+v %v", got, err)
	}
	got, err = chosen(jobs[:1], LogTarget{Job: -1}, LogOptions{})
	if err != nil || len(got) != 1 {
		t.Errorf("nothing running or failed reads them all: %+v %v", got, err)
	}
	got, err = chosen(jobs, LogTarget{Job: 1}, LogOptions{})
	if err != nil || len(got) != 1 || got[0].Name != "bad" {
		t.Errorf("by a job URL: %+v %v", got, err)
	}
	if _, err = chosen(jobs, LogTarget{Job: -1}, LogOptions{Job: "nope"}); err == nil || !strings.Contains(err.Error(), "ok, bad, now") {
		t.Errorf("a wrong name lists the right ones: %v", err)
	}
}

// sharedWorkflowRun is how Forgejo lists a job that calls a shared workflow, as run 3072
// of at-home-tools had it: the caller names the workflow's jobs in its needs, and they
// name the caller's needs.
func sharedWorkflowRun() []forgejo.Job {
	const ns = "__namespace.ecb592288197591bf1bac779e775c582606ef2ab8420a01d0722ac0157886cba."
	finalize := job(1, 0, "finalize", "success")
	caller := job(2, 1, "home-sync", "success")
	caller.Needs = []string{ns + "pcs", ns + "prune-releases", "finalize"}
	caller.Steps = []forgejo.Step{{Number: 0, Name: "Set up job", Status: "success"}, {Number: 1, Name: "Complete job", Status: "success"}}
	pcs := job(3, 2, "pcs", "success")
	pcs.Needs = []string{"__namespace..finalize"}
	prune := job(4, 3, "prune-releases", "success")
	prune.Needs = []string{"pcs", "__namespace..finalize"}
	return []forgejo.Job{finalize, caller, pcs, prune}
}

const storageError = `{"message":"open logs for task 63678: dbfs open \"actions_log/\": file does not exist"}`

func TestReadingASharedWorkflowCallerSaysWhereItsLogIs(t *testing.T) {
	f := &fakeRun{jobs: sharedWorkflowRun(), log: func(id int64, step string) (int, string) {
		switch id {
		case 2:
			return 500, storageError
		case 3:
			return 200, "2026-11-28T10:16:00.0Z synced 4 PCs\n"
		case 4:
			return 200, "2026-11-28T10:17:00.0Z pruned 2 releases\n"
		}
		return 500, `{"message":"wrong read"}`
	}}
	var out bytes.Buffer
	if err := logs(f.client(t), LogTarget{Repo: "o/r", Run: 291, Job: -1}, LogOptions{Job: "home-sync", Step: -1}, &out); err != nil {
		t.Fatal(err)
	}
	want := "== home-sync (success)\n" +
		"no log of its own: it calls a shared workflow, whose jobs pcs, prune-releases ran its steps and hold its log\n" +
		"== pcs (success)\nsynced 4 PCs\n" +
		"== prune-releases (success)\npruned 2 releases\n"
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestAMissingLogNeverShowsForgejosStorageError(t *testing.T) {
	jobs := sharedWorkflowRun()
	lost := job(5, 4, "lost", "success")
	lost.Steps = []forgejo.Step{{Number: 0, Name: "Set up job", Status: "success"}}
	skipped := job(6, 5, "later", "skipped")
	skipped.Needs = []string{"lost"}
	jobs = append(jobs, lost, skipped)
	f := &fakeRun{jobs: jobs, log: func(id int64, step string) (int, string) {
		if id == 6 {
			return 404, `{"message":"job has not been executed yet"}`
		}
		return 500, storageError
	}}
	c := f.client(t)
	for _, tc := range []struct {
		job  string
		says string
	}{
		{"home-sync", "it calls a shared workflow, whose jobs pcs, prune-releases"},
		{"lost", "no log: Forgejo never stored one for it"},
		// A skipped job's answer is about its condition (skipReason), not that it has no
		// log; this run has no workflow file to read it from.
		{"later", "== later (skipped)\nskipped by its workflow; reading the condition failed"},
	} {
		var out bytes.Buffer
		if err := logs(c, LogTarget{Repo: "o/r", Run: 291, Job: -1}, LogOptions{Job: tc.job, Step: 0}, &out); err != nil {
			t.Fatalf("%s: %v", tc.job, err)
		}
		if got := out.String(); !strings.Contains(got, tc.says) || strings.Contains(got, "dbfs") || strings.Contains(got, "__namespace") {
			t.Errorf("%s: %s", tc.job, got)
		}
	}
	// A failing caller in a pull request's checks says the same.
	caller := jobs[1]
	caller.Status = "failure"
	f.jobs[1] = caller
	var out bytes.Buffer
	writeFailures(c, "o/r", []forgejo.Status{failure(1)}, &out)
	if got := out.String(); !strings.Contains(got, "whose jobs pcs, prune-releases") || strings.Contains(got, "__namespace") {
		t.Errorf("a failing caller: %s", got)
	}
}

func TestNeverRanNamesNeedsAsTheWorkflowDoes(t *testing.T) {
	j := job(1, 0, "prune-releases", "failure")
	j.Needs = []string{"pcs", "__namespace..finalize"}
	if got := noLogReason(j, forgejo.ErrNoLog); got != "never ran, so it has no log: it needs pcs, finalize" {
		t.Errorf("got %q", got)
	}
}
