package pr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

func TestReadCILoadReadsEachOrgAndTheLine(t *testing.T) {
	var mu sync.Mutex
	var timelines []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		switch {
		case r.URL.Path == "/api/v1/user/orgs":
			if page == "1" {
				fmt.Fprint(w, `[{"username":"romaine-life"},{"username":"nelsong6"}]`)
				return
			}
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/api/v1/orgs/romaine-life/actions/runners/jobs":
			fmt.Fprint(w, `[{"id":7,"name":"pcs","status":"waiting","runs_on":["linux","nas"],"html_url":"https://forgejo.romaine.life/romaine-life/at-home-tools/actions/runs/1301/jobs/12/attempt/1"}]`)
		case r.URL.Path == "/api/v1/orgs/nelsong6/actions/runners/jobs":
			fmt.Fprint(w, `null`)
		case r.URL.Path == "/api/v1/repos/issues/search":
			if r.URL.Query().Get("labels") != "queue" || r.URL.Query().Get("type") != "pulls" {
				t.Errorf("issue search: %s", r.URL.RawQuery)
			}
			if page == "1" {
				fmt.Fprint(w, `[
					{"number":352,"title":"A","html_url":"https://f/romaine-life/at-home-tools/pulls/352","repository":{"full_name":"romaine-life/at-home-tools"},"pull_request":{"draft":false}},
					{"number":5,"title":"B","html_url":"https://f/nelsong6/at-tmux/pulls/5","repository":{"full_name":"nelsong6/at-tmux"},"pull_request":{"draft":false}},
					{"number":177,"title":"draft","html_url":"https://f/nelsong6/at-tmux/pulls/177","repository":{"full_name":"nelsong6/at-tmux"},"pull_request":{"draft":true}}]`)
				return
			}
			fmt.Fprint(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			if page == "1" {
				mu.Lock()
				timelines = append(timelines, r.URL.Path)
				mu.Unlock()
				fmt.Fprint(w, `[{"type":"label","body":"1","created_at":"2026-11-18T19:00:00-08:00","label":{"name":"queue"}},
					{"type":"label","body":"","created_at":"2026-11-18T19:05:00-08:00","label":{"name":"queue"}},
					{"type":"label","body":"1","created_at":"2026-11-18T19:10:00-08:00","label":{"name":"queue"}}]`)
				return
			}
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &forgejo.Client{Base: srv.URL + "/api/v1", Token: "t", HTTP: srv.Client()}
	held := records.CILoad{Queue: []records.QueuedPR{{URL: "https://f/nelsong6/at-tmux/pulls/5", Since: 42}}}
	l, err := ReadCILoad(c, held, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Jobs) != 1 || l.Jobs[0].Repo != "romaine-life/at-home-tools" || l.Jobs[0].Seen != 1000 || l.Observed != 1000 {
		t.Fatalf("jobs: %+v", l.Jobs)
	}
	if len(l.Queue) != 2 {
		t.Fatalf("a draft is in the line: %+v", l.Queue)
	}
	relabelled := time.Date(2026, 11, 18, 19, 10, 0, 0, time.FixedZone("PST", -8*3600)).Unix()
	for _, q := range l.Queue {
		switch q.Number {
		case 5:
			if q.Since != 42 {
				t.Fatalf("a PR already in line lost its place: %+v", q)
			}
		case 352:
			if q.Since != relabelled {
				t.Fatalf("place = %d, want the label's last addition %d", q.Since, relabelled)
			}
		}
	}
	if len(timelines) != 1 || !strings.Contains(timelines[0], "/at-home-tools/issues/352/") {
		t.Fatalf("timelines read: %v, want only the PR new to the line", timelines)
	}
}

func TestAFailedCIReadKeepsWhatWasHeld(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := &forgejo.Client{Base: srv.URL + "/api/v1", Token: "t", HTTP: srv.Client()}
	held := records.CILoad{Observed: 5, Jobs: []records.CIJob{{ID: 1, Status: "running"}}}
	l, err := ReadCILoad(c, held, time.Unix(1000, 0))
	if err == nil || l.Observed != 5 || len(l.Jobs) != 1 {
		t.Fatalf("a failed read: %+v, %v", l, err)
	}
}
