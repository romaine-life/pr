package pr

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
	"forgejo.romaine.life/romaine-life/strip-store"
)

// queueForgejo is one PR, #1 on o/r, as merge-queue leaves it: its labels, the statuses
// on its head and its timeline. Every write is listed in writes.
type queueForgejo struct {
	mu       sync.Mutex
	pr       forgejo.PR
	labels   []forgejo.Label // the repo's
	statuses []forgejo.Status
	timeline []forgejo.TimelineEvent
	writes   []string
}

func (g *queueForgejo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	page := r.URL.Query().Get("page")
	switch {
	case r.Method == "GET" && r.URL.Path == "/repos/o/r":
		json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
	case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/1":
		json.NewEncoder(w).Encode(g.pr)
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/status"):
		json.NewEncoder(w).Encode(map[string]any{"statuses": g.statuses})
	case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues/1/timeline":
		if page == "1" {
			json.NewEncoder(w).Encode(g.timeline)
		} else {
			w.Write([]byte("[]"))
		}
	case r.Method == "GET" && r.URL.Path == "/repos/o/r/labels":
		if page == "1" {
			json.NewEncoder(w).Encode(g.labels)
		} else {
			w.Write([]byte("[]"))
		}
	case r.Method == "POST" && r.URL.Path == "/repos/o/r/labels":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		g.writes = append(g.writes, fmt.Sprintf("create %s %s %q", body["name"], body["color"], body["description"]))
		json.NewEncoder(w).Encode(forgejo.Label{ID: 9, Name: body["name"]})
	case r.Method == "POST" && r.URL.Path == "/repos/o/r/issues/1/labels":
		var body struct{ Labels []int64 }
		json.NewDecoder(r.Body).Decode(&body)
		g.writes = append(g.writes, fmt.Sprintf("add %v", body.Labels))
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/1/labels/"):
		g.writes = append(g.writes, "remove "+strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/1/labels/"))
	default:
		g.writes = append(g.writes, r.Method+" "+r.URL.Path)
		w.WriteHeader(500)
	}
}

func openPR() forgejo.PR {
	var p forgejo.PR
	p.Number, p.State, p.Title, p.HTMLURL, p.Created = 1, "open", "x", "https://pr/1", "2026-11-14T10:00:00Z"
	p.Head.SHA, p.Base.Ref = "abcdef1234", "main"
	return p
}

var queued = forgejo.Label{ID: 5, Name: forgejo.QueueLabel}

// added is the queue label's addition at a time.
func added(at string) forgejo.TimelineEvent {
	return forgejo.TimelineEvent{Type: "label", Body: "1", Created: at, Label: &queued}
}

func queueStatus(state, description, at string) forgejo.Status {
	return forgejo.Status{Context: forgejo.QueueContext, Status: state, Description: description, Created: at}
}

// A PR handed over on Forgejo is put in merge-queue by its label, which the repo gets if
// it has none. One already in line keeps its place; one merge-queue stopped is taken out
// and put back, which asks merge-queue to look at it again (RLAHT-3).
func TestHandPutsAPRInMergeQueue(t *testing.T) {
	t.Setenv("TMUX_PANE", "")
	ci := forgejo.Status{Context: "ci / test", Status: "failure", Created: "2026-11-14T10:05:00Z"}
	for _, tc := range []struct {
		name   string
		change func(g *queueForgejo)
		writes []string
		err    string
	}{
		{name: "a repo with no queue label gets one", writes: []string{`create queue #bfbfbf "merge-queue lands this pull request (RLMQ-1)"`, "add [9]"}},
		{name: "a repo with the label", change: func(g *queueForgejo) { g.labels = []forgejo.Label{{ID: 3, Name: "bug"}, queued} }, writes: []string{"add [5]"}},
		{name: "in line keeps its place", change: func(g *queueForgejo) {
			g.pr.Labels = []forgejo.Label{queued}
			g.timeline = []forgejo.TimelineEvent{added("2026-11-14T10:01:00Z")}
			g.statuses = []forgejo.Status{queueStatus("pending", "2nd in line", "2026-11-14T10:02:00Z")}
		}},
		{name: "stopped is put back", change: func(g *queueForgejo) {
			g.pr.Labels = []forgejo.Label{queued}
			g.timeline = []forgejo.TimelineEvent{added("2026-11-14T10:01:00Z")}
			g.statuses = []forgejo.Status{ci, queueStatus("failure", "Forgejo refused the merge: protected", "2026-11-14T10:06:00Z")}
		}, writes: []string{"remove 5", "add [5]"}},
		{name: "a failure from before the label was last added is already looked at again", change: func(g *queueForgejo) {
			g.pr.Labels = []forgejo.Label{queued}
			g.timeline = []forgejo.TimelineEvent{added("2026-11-14T10:01:00Z"), added("2026-11-14T10:09:00Z")}
			g.statuses = []forgejo.Status{queueStatus("failure", "conflicts with main", "2026-11-14T10:06:00Z")}
		}},
		{name: "a draft", change: func(g *queueForgejo) { g.pr.Title = "WIP: x" }, err: "a draft isn't landed"},
		{name: "stacked", change: func(g *queueForgejo) { g.pr.Base.Ref = "other" }, err: "stacked on other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := stripstore.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			server := stripstore.NewServer(store)
			server.Listening = func() bool { return true }
			records.UseLocal(server)
			t.Cleanup(func() { records.UseLocal(nil) })
			g := &queueForgejo{pr: openPR()}
			if tc.change != nil {
				tc.change(g)
			}
			httpServer := httptest.NewServer(g)
			defer httpServer.Close()
			c := &forgejo.Client{Base: httpServer.URL, HTTP: httpServer.Client()}
			ref := Ref{Host: forgejo.Host, Repo: "o/r", Number: 1}
			err = handOn(c, ref)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, want an error naming %q", err, tc.err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(g.writes, tc.writes) {
				t.Fatalf("wrote %q, want %q", g.writes, tc.writes)
			}
			if landing := store.Landing(Note{Host: ref.Host, Repo: ref.Repo, Number: ref.Number}); landing != (tc.err == "") {
				t.Fatalf("strip-owner follows it: %t", landing)
			}
		})
	}
}

// What merge-queue says stopped a PR is its session's problem while it counts: written
// since the queue label was last added, on the head it names.
func TestMergeQueuesFailureIsTheProblem(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(g *queueForgejo)
		want   string
	}{
		{name: "in line", change: func(g *queueForgejo) {
			g.timeline = []forgejo.TimelineEvent{added("2026-11-14T10:01:00Z")}
			g.statuses = []forgejo.Status{queueStatus("pending", "1st in line, waiting for CI", "2026-11-14T10:02:00Z")}
		}},
		{name: "stopped", change: func(g *queueForgejo) {
			g.timeline = []forgejo.TimelineEvent{added("2026-11-14T10:01:00Z")}
			g.statuses = []forgejo.Status{{Context: "ci / test", Status: "failure"}, queueStatus("failure", "CI failed: ci / test", "2026-11-14T10:06:00Z")}
		}, want: "**Merge stopped**\n\n| | |\n|---|---|\n| PR | [x](https://pr/1) |\n| waiting for | CI passing on a newer push, or the PR handed over again after a fix made outside it |\n\n<!-- for-claude -->\n\n| | |\n|---|---|\n| commit | abcdef1 |\n| merge-queue said | CI failed: ci / test |"},
		{name: "stopped in the second the label was added", change: func(g *queueForgejo) {
			g.timeline = []forgejo.TimelineEvent{added("2026-11-14T10:01:00Z")}
			g.statuses = []forgejo.Status{queueStatus("failure", "conflicts with main", "2026-11-14T10:01:00Z")}
		}, want: "conflicts with main"},
		{name: "stopped with no label event read, placed by the PR's opening", change: func(g *queueForgejo) {
			g.statuses = []forgejo.Status{queueStatus("failure", "conflicts with main", "2026-11-14T10:06:00Z")}
		}, want: "conflicts with main"},
		{name: "handed over again since", change: func(g *queueForgejo) {
			g.timeline = []forgejo.TimelineEvent{added("2026-11-14T10:01:00Z"), {Type: "label", Created: "2026-11-14T10:07:00Z", Label: &queued}, added("2026-11-14T10:07:00Z")}
			g.statuses = []forgejo.Status{queueStatus("failure", "Forgejo refused the merge: protected", "2026-11-14T10:06:00Z")}
		}},
		{name: "landed", change: func(g *queueForgejo) {
			g.pr.State, g.pr.Merged = "closed", true
			g.statuses = []forgejo.Status{queueStatus("success", "landed on main", "2026-11-14T10:06:00Z")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &queueForgejo{pr: openPR()}
			g.pr.Labels = []forgejo.Label{queued}
			tc.change(g)
			server := httptest.NewServer(g)
			defer server.Close()
			c := &forgejo.Client{Base: server.URL, HTTP: server.Client()}
			problem, head, err := QueueProblem(c, Ref{Host: forgejo.Host, Repo: "o/r", Number: 1})
			if err != nil {
				t.Fatal(err)
			}
			noLeaks(t, problem)
			if tc.want == "" && (problem != "" || head != "") || !strings.Contains(problem, tc.want) {
				t.Fatalf("problem %q on %q", problem, head)
			}
			if tc.want != "" && head != "abcdef1234" {
				t.Fatalf("found on %q", head)
			}
			if len(g.writes) > 0 {
				t.Fatalf("a look wrote %q", g.writes)
			}
		})
	}
}

// merge-queue's own status is where the PR is in line, never one of its checks.
func TestMergeQueuesStatusIsNotCI(t *testing.T) {
	ci, own := splitQueue([]forgejo.Status{{Context: "ci / test", Status: "success"}, queueStatus("pending", "2nd in line", "")})
	if len(ci) != 1 || ci[0].Context != "ci / test" || own == nil || own.Description != "2nd in line" {
		t.Fatalf("ci %v, merge-queue %v", ci, own)
	}
	if pending, failing, _ := tally(ci); pending != 0 || failing != 0 {
		t.Fatalf("pending %d failing %d", pending, failing)
	}
}

// AGT-83: a session handing a PR over is told a clean landing closes the work package
// without waking it, and how to choose to continue; a shell, with no session, isn't.
func TestHandingOverSaysWhatLandingDoes(t *testing.T) {
	var out strings.Builder
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	sayHandedOff(&out)
	if out.Len() != 0 {
		t.Fatalf("a shell was told %q", out.String())
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s")
	sayHandedOff(&out)
	for _, want := range []string{"doesn't wake it", "closes it once none of its PRs is in flight", "notes on the work package now", "end quietly", "`strip-owner continue`"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("%q lacks %q", out.String(), want)
		}
	}
}
