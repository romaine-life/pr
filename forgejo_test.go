package pr

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// TestParseRefReadsEveryForm is every way a subcommand names a PR, on both hosts: the
// PR's URL, or its repo (as create names one) and number (AHT-231).
func TestParseRefReadsEveryForm(t *testing.T) {
	t.Setenv(ownerEnv, "")
	gh := Ref{Repo: "romaine-life/agent-tools", Number: 236}
	fj := Ref{Repo: "romaine-life/fzt", Number: 3, Host: forgejo.Host}
	for _, tc := range []struct {
		args []string
		want Ref
		used int
	}{
		{[]string{"https://github.com/romaine-life/agent-tools/pull/236"}, gh, 1},
		{[]string{"https://github.com/romaine-life/agent-tools/pull/236/files", "--local", "x"}, gh, 1},
		{[]string{"romaine-life/agent-tools", "236"}, gh, 2},
		{[]string{"github.com/romaine-life/agent-tools", "236", "--local", "x"}, gh, 2},
		{[]string{"https://github.com/romaine-life/agent-tools", "236"}, gh, 2},
		{[]string{"https://github.com/romaine-life/agent-tools.git", "236"}, gh, 2},
		{[]string{"https://forgejo.romaine.life/romaine-life/fzt/pulls/3"}, fj, 1},
		{[]string{"https://forgejo.romaine.life/romaine-life/fzt/pulls/3/files", "--local", "x"}, fj, 1},
		{[]string{"forgejo.romaine.life/romaine-life/fzt", "3", "--local", "x"}, fj, 2},
		{[]string{"https://forgejo.romaine.life/romaine-life/fzt", "3"}, fj, 2},
		{[]string{"https://forgejo.romaine.life/romaine-life/fzt/", "3"}, fj, 2},
	} {
		got, used, err := ParseRef(tc.args)
		if err != nil || got != tc.want || used != tc.used {
			t.Errorf("%v: got %+v %d %v", tc.args, got, used, err)
		}
	}
	for _, args := range [][]string{
		{"https://forgejo.romaine.life.evil/x/y/pulls/1"},
		{"forgejo.romaine.life.evil/x/y", "1"},
		{"gitlab.com/x/y", "1"},
		{"romaine-life/agent-tools", "x"},
		{"romaine-life/agent-tools"},
		{"agent-tools", "236"},
		{},
	} {
		if got, _, err := ParseRef(args); err == nil {
			t.Errorf("%v parsed as %+v", args, got)
		}
	}
	t.Setenv(ownerEnv, "romaine-life")
	if got, used, err := ParseRef([]string{"agent-tools", "236"}); err != nil || got != gh || used != 2 {
		t.Errorf("a bare repo with %s set: got %+v %d %v", ownerEnv, got, used, err)
	}
}

func TestDraftAndTally(t *testing.T) {
	if !isDraft(&forgejo.PR{Title: "WIP: x"}) || !isDraft(&forgejo.PR{Title: "[wip] x"}) || isDraft(&forgejo.PR{Title: "x"}) {
		t.Error("draft by title prefix")
	}
	p, f, n := tally([]forgejo.Status{{Status: "pending"}, {Status: "success"}, {Status: "skipped"}, {Status: "failure"}, {Status: "error"}, {Status: "warning"}})
	if p != 1 || f != 2 || n != 1 {
		t.Errorf("tally %d %d %d", p, f, n)
	}
}

// jobStatus is a commit status as Forgejo Actions writes one for a job of run.
func jobStatus(run, status, description string) forgejo.Status {
	return forgejo.Status{Status: status, Description: description, TargetURL: "/o/r/actions/runs/" + run + "/jobs/0"}
}

func TestMarkAbandoned(t *testing.T) {
	const running, waiting = "Has started running", "Waiting to run"
	failed, passed := jobStatus("7", "failure", "Failing after 3s"), jobStatus("7", "success", "Successful in 3s")
	blocked := jobStatus("7", "pending", blockedJob)
	for _, tc := range []struct {
		name     string
		statuses []forgejo.Status
		state    string
		want     []string
		asked    int
	}{
		{"a failed run with only blocked jobs left", []forgejo.Status{failed, blocked, blocked}, "failure", []string{"failure", abandoned, abandoned}, 0},
		{"Forgejo 17 reading a failed run as blocked", []forgejo.Status{passed, failed, blocked}, "blocked", []string{"success", "failure", abandoned}, 0},
		{"a failure in another run", []forgejo.Status{jobStatus("8", "failure", "Failing after 3s"), blocked}, "blocked", []string{"failure", "pending"}, 1},
		{"a run whose job finished but whose status didn't", []forgejo.Status{blocked}, "failure", []string{abandoned}, 1},
		{"a cancelled run", []forgejo.Status{blocked}, "cancelled", []string{abandoned}, 1},
		{"a failed run with a job still running", []forgejo.Status{failed, blocked, jobStatus("7", "pending", running)}, "failure", []string{"failure", "pending", "pending"}, 0},
		{"the running job listed first", []forgejo.Status{jobStatus("7", "pending", running), blocked}, "failure", []string{"pending", "pending"}, 0},
		{"a failed run with a job waiting for a runner", []forgejo.Status{failed, blocked, jobStatus("7", "pending", waiting)}, "failure", []string{"failure", "pending", "pending"}, 0},
		{"a healthy run between jobs", []forgejo.Status{passed, blocked}, "blocked", []string{"success", "pending"}, 1},
		{"a passed run whose last status is late", []forgejo.Status{passed, blocked}, "success", []string{"success", "pending"}, 1},
		{"a run Forgejo doesn't list", []forgejo.Status{blocked}, "", []string{"pending"}, 1},
		{"a status from outside Actions", []forgejo.Status{failed, {Status: "pending", Description: blockedJob, TargetURL: "https://ci.example/1"}}, "failure", []string{"failure", "pending"}, 0},
		{"one run over and another live", []forgejo.Status{blocked, jobStatus("8", "pending", running)}, "failure", []string{abandoned, "pending"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := 0
			got, err := markAbandoned(slices.Clone(tc.statuses), func(run int) (string, error) {
				asked++
				if run != 7 {
					t.Errorf("asked about run %d", run)
				}
				return tc.state, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			var states []string
			for _, s := range got {
				states = append(states, s.Status)
			}
			if !slices.Equal(states, tc.want) || asked != tc.asked {
				t.Fatalf("got %v, asked %d", states, asked)
			}
		})
	}
}

func TestMarkAbandonedReportsAFailedRead(t *testing.T) {
	boom := errors.New("forgejo is down")
	_, err := markAbandoned([]forgejo.Status{jobStatus("7", "pending", blockedJob)}, func(int) (string, error) { return "", boom })
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestAbandonedStatusesFailTheReadAndRefuseReady(t *testing.T) {
	statuses := []forgejo.Status{{Status: "success"}, {Status: abandoned}}
	if p, f, _ := tally(statuses); p != 0 || f != 1 {
		t.Fatalf("tally %d pending %d failing", p, f)
	}
	if requireSettledForgejoChecks(statuses) == nil {
		t.Fatal("an abandoned job was allowed to merge")
	}
}

func TestReadyRejectsANewHeadsPendingOrAbsentChecks(t *testing.T) {
	for _, statuses := range [][]forgejo.Status{nil, {{Status: "pending"}}, {{Status: "success"}, {Status: "pending"}}, {{Status: "failure"}}} {
		if requireSettledForgejoChecks(statuses) == nil {
			t.Fatal("unverified head was allowed to merge")
		}
	}
	if err := requireSettledForgejoChecks([]forgejo.Status{{Status: "success"}, {Status: "warning"}}); err != nil {
		t.Fatal(err)
	}
}

// mergeServer answers each merge with the next of replies, then with the last.
func mergeServer(t *testing.T, replies ...int) (*forgejo.Client, *int) {
	t.Helper()
	calls := new(int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := replies[min(*calls, len(replies)-1)]
		*calls++
		w.WriteHeader(code)
		if code == 405 {
			json.NewEncoder(w).Encode(map[string]string{"message": "Please try again later"})
		}
	}))
	t.Cleanup(server.Close)
	return &forgejo.Client{Base: server.URL, HTTP: server.Client()}, calls
}

func TestLandWaitsOutTheRecheckAfterTheBaseMoved(t *testing.T) {
	landEvery = 0
	c, calls := mergeServer(t, 405, 405, 200)
	if err := Land(c, Ref{Repo: "o/r", Number: 1}, "head"); err != nil || *calls != 3 {
		t.Fatalf("got %v after %d calls", err, *calls)
	}
}

func TestLandGivesUpOnAConflictAndSaysSo(t *testing.T) {
	landEvery = 0
	c, calls := mergeServer(t, 405)
	err := Land(c, Ref{Repo: "o/r", Number: 1}, "head")
	if !errors.Is(err, forgejo.ErrTryLater) || *calls != landTries {
		t.Fatalf("got %v after %d calls", err, *calls)
	}
}

func TestLandDoesNotRepeatARefusalThatWontPass(t *testing.T) {
	landEvery = 0
	c, calls := mergeServer(t, 409)
	if err := Land(c, Ref{Repo: "o/r", Number: 1}, "moved-head"); err == nil || *calls != 1 {
		t.Fatalf("got %v after %d calls", err, *calls)
	}
}

func TestLandOrMergedReportsWhatARefusedPRBecame(t *testing.T) {
	const reason = "Not all required status checks successful"
	for _, tc := range []struct {
		name      string
		pr        forgejo.PR
		elsewhere bool
	}{
		{"merged by something else", forgejo.PR{State: "closed", Merged: true}, true},
		{"still open", forgejo.PR{State: "open"}, false},
		{"closed without merging", forgejo.PR{State: "closed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					w.WriteHeader(405)
					json.NewEncoder(w).Encode(map[string]string{"message": reason})
					return
				}
				json.NewEncoder(w).Encode(tc.pr)
			}))
			defer server.Close()
			c := &forgejo.Client{Base: server.URL, HTTP: server.Client()}
			elsewhere, err := landOrMerged(c, Ref{Repo: "o/r", Number: 1}, "head")
			if elsewhere != tc.elsewhere || (err == nil) != tc.elsewhere {
				t.Fatalf("got %t %v", elsewhere, err)
			}
			if err != nil && !strings.Contains(err.Error(), reason) {
				t.Fatalf("the refusal lost Forgejo's reason: %v", err)
			}
		})
	}
}

// Only pull-request merge's ForceLand merges past required checks; pull-request ready's Land never does.
func TestOnlyForceLandForcesTheMerge(t *testing.T) {
	var forced []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		forced = append(forced, body["force_merge"])
	}))
	t.Cleanup(server.Close)
	c := &forgejo.Client{Base: server.URL, HTTP: server.Client()}
	if err := Land(c, Ref{Repo: "o/r", Number: 1}, "head"); err != nil {
		t.Fatal(err)
	}
	if err := ForceLand(c, Ref{Repo: "o/r", Number: 1}, "head"); err != nil {
		t.Fatal(err)
	}
	if len(forced) != 2 || forced[0] != false || forced[1] != true {
		t.Fatalf("force_merge sent: %v", forced)
	}
}
