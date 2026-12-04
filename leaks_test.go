package pr

import (
	"strings"
	"testing"

	records "forgejo.romaine.life/romaine-life/strip-protocol"
)

// noLeaks fails t where text's post, what Nelson reads, holds text written for programs: a
// commit's hash, another program's error, a command (records.Leaks, SO-12). Every notice
// and delivered post these tests make passes through it.
func noLeaks(t *testing.T, text string) {
	t.Helper()
	if leaks := records.Leaks(text); leaks != nil {
		t.Errorf("the post holds %q, written for programs:\n%s", leaks, text)
	}
}

// Each notice that passes on what another program said, or names a commit, keeps it in
// the part only Claude reads (SO-12): a cluster that can't sync, with Argo CD's message
// and a real hash.
func TestANoticesPostHoldsOnlyItsOwnWords(t *testing.T) {
	x := newDelivery(t, "o/infra")
	x.n.Merge = "4f2a9c1e0b7d55aa4f2a9c1e0b7d55aa4f2a9c1e"
	a := app("gateway", "o/infra", x.n.Merge, "")
	a.Sync, a.Operation, a.OperationMessage = "OutOfSync", "Failed", "Post \"https://k8s/api\": dial tcp 10.0.0.5:443: connection refused"
	a.OperationRevision = x.n.Merge
	x.onCluster(a)
	x.look()
	if x.problem == "" {
		t.Fatalf("nothing told: %+v", x.d)
	}
	post, claude, _ := strings.Cut(x.problem, records.ForClaude)
	for _, want := range []string{"| Argo CD said | Post \"https://k8s/api\": dial tcp 10.0.0.5:443: connection refused |", "| commit | 4f2a9c1 |"} {
		if !strings.Contains(claude, want) {
			t.Errorf("%q lacks %q", claude, want)
		}
	}
	if strings.Contains(post, "dial tcp") || strings.Contains(post, "4f2a9c1") {
		t.Errorf("the post holds what isn't its own: %q", post)
	}
}
