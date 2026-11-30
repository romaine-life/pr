package pr

import (
	"testing"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

func TestForgejoStatusesReadAsChecks(t *testing.T) {
	stamp := "2026-11-06T17:02:27-08:00"
	started, _ := time.Parse(time.RFC3339, stamp)
	got := forgejoChecks([]forgejo.Status{
		{Context: "CI / tested (pull_request)", Status: "success", Description: "Successful in 18s", TargetURL: "/o/r/actions/runs/1/jobs/0"},
		{Context: "CI / build (pull_request)", Status: "failure", Description: "Failed in 1h2m3s"},
		{Context: "CI / lint (pull_request)", Status: "warning", Description: "Successful in 1m0s"},
		{Context: "CI / run (pull_request)", Status: "pending", Description: startedJob, Created: stamp},
		{Context: "CI / next (pull_request)", Status: "pending", Description: "Waiting to run"},
		{Context: "CI / last (pull_request)", Status: "pending", Description: blockedJob},
		{Context: "CI / pcs (pull_request)", Status: "skipped", Description: "Has been skipped"},
		{Context: "CI / dead (pull_request)", Status: abandoned, Description: blockedJob},
	})
	want := []records.Check{
		{Name: "CI / tested", State: records.CheckPassed, Took: 18, URL: "https://" + forgejo.Host + "/o/r/actions/runs/1/jobs/0"},
		{Name: "CI / build", State: records.CheckFailed, Took: 3723},
		{Name: "CI / lint", State: records.CheckWarning, Took: 60},
		{Name: "CI / run", State: records.CheckRunning, Started: started.Unix()},
		{Name: "CI / next", State: records.CheckWaiting},
		{Name: "CI / last", State: records.CheckWaiting},
		{Name: "CI / pcs", State: records.CheckSkipped},
		{Name: "CI / dead", State: records.CheckNeverRan},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestGitHubRunsReadAsChecks(t *testing.T) {
	stamp := "2026-11-06T10:00:00Z"
	got := githubChecks([]checkRun{
		{Name: "a", Status: "completed", Conclusion: "success", Started: stamp, Completed: "2026-11-06T10:01:30Z"},
		{Name: "b", Status: "in_progress", Started: stamp},
		{Name: "c", Status: "queued"},
		{Name: "d", Status: "completed", Conclusion: "skipped"},
		{Name: "e", Status: "completed", Conclusion: "neutral"},
		{Name: "f", Status: "completed", Conclusion: "timed_out"},
	})
	for i, want := range []records.Check{
		{Name: "a", State: records.CheckPassed, Took: 90},
		{Name: "b", State: records.CheckRunning, Started: unix(stamp)},
		{Name: "c", State: records.CheckWaiting},
		{Name: "d", State: records.CheckSkipped},
		{Name: "e", State: records.CheckWarning},
		{Name: "f", State: records.CheckFailed},
	} {
		if got[i] != want {
			t.Errorf("%d: got %+v, want %+v", i, got[i], want)
		}
	}
}

func TestTheReleaseRunIsTheOneItWaitsOn(t *testing.T) {
	status := func(state string, run string) forgejo.Status {
		return forgejo.Status{Context: "Suite release / x (push)", Status: state, TargetURL: "/o/r/actions/runs/" + run + "/jobs/0"}
	}
	assets := forgejo.Status{Context: "Release assets/v1.2.3", Status: "success"}
	page := "https://" + forgejo.Host + "/o/r/actions/runs/"
	for _, c := range []struct {
		statuses []forgejo.Status
		want     string
	}{
		{[]forgejo.Status{assets, status("success", "7"), status("success", "8")}, page + "7"},
		{[]forgejo.Status{status("success", "7"), status("pending", "8")}, page + "8"},
		{[]forgejo.Status{status("pending", "7"), status("failure", "9"), status("pending", "8")}, page + "9"},
		{[]forgejo.Status{assets}, ""},
	} {
		if got := releaseRun("o/r", c.statuses); got != c.want {
			t.Errorf("%v: got %q, want %q", c.statuses, got, c.want)
		}
	}
}

func TestOnlyAPushSuitesSkipsAreMainOnly(t *testing.T) {
	for _, c := range []struct {
		check records.Check
		want  bool
	}{
		{records.Check{Name: "Suite release / publish", State: records.CheckSkipped}, true},
		{records.Check{Name: "Suite tofu / apply", State: records.CheckSkipped}, true},
		{records.Check{Name: "Suite release / scope", State: records.CheckPassed}, false},
		{records.Check{Name: "Suite go / check-test-windows", State: records.CheckSkipped}, false},
		{records.Check{Name: "CI / release", State: records.CheckSkipped}, false},
	} {
		if MainOnly(c.check) != c.want {
			t.Errorf("%+v: want %v", c.check, c.want)
		}
	}
}
