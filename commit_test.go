package pr

import (
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

const menuSHA = "7520489aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// A commit handed over (an at menu edit) is delivered when the run on it passes, and its
// post names the commit and its steps, not a PR (AGT-55).
func TestACommitHandedOverIsDeliveredByTheRunOnIt(t *testing.T) {
	x := newDelivery(t, "romaine-life/at")
	x.n = records.Note{Host: forgejo.Host, Repo: "romaine-life/at", Title: "Update menu to v66", URL: "https://" + forgejo.Host + "/romaine-life/at/commit/" + menuSHA,
		State: "merged", Head: menuSHA, Merge: menuSHA, Merged: merged, ReleaseRun: "https://run/1760"}
	x.f.files["romaine-life/at@main:.forgejo/workflows/home-sync.yml"] = "on:\n  push:\n    branches: [main]\njobs: {}\n"
	x.n.Release = records.CheckRunning
	x.look()
	if x.d.Done {
		t.Fatalf("delivered while the run on the commit runs: %+v", x.d)
	}
	x.n.Release = records.CheckPassed
	x.f.statuses[menuSHA] = []forgejo.Status{runStatus("home-sync / pcs (push)", "success", 1760)}
	x.look()
	if !x.d.Done || x.problem != "" || len(x.f.dispatched) != 0 {
		t.Fatalf("%+v %q %q", x.d, x.problem, x.f.dispatched)
	}
	post := x.post()
	for _, want := range []string{"| main CI | at [passed](https://run/1760) |", "| commit | [Update menu to v66](https://" + forgejo.Host + "/romaine-life/at/commit/" + menuSHA + ") |", "| committed |"} {
		if !strings.Contains(post, want) {
			t.Errorf("post lacks %q:\n%s", want, post)
		}
	}
	if strings.Contains(post, "| PR |") || strings.Contains(post, "| merged |") || strings.Contains(post, "| ticket |") {
		t.Errorf("post names a PR:\n%s", post)
	}
}

func TestACommitIsReadFromItsPage(t *testing.T) {
	url := "https://" + forgejo.Host + "/romaine-life/at/commit/" + menuSHA
	n, ok := ParseCommit([]string{url, "--reason", "x"})
	if !ok || !n.Commit() || n.Repo != "romaine-life/at" || n.Merge != menuSHA || n.Key() != forgejo.Host+"/romaine-life/at@"+menuSHA {
		t.Fatalf("%+v %v", n, ok)
	}
	if _, ok := ParseCommit([]string{"https://" + forgejo.Host + "/romaine-life/at/pulls/3"}); ok {
		t.Fatal("a PR's page read as a commit")
	}
}
