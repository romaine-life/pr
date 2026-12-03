package pr

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// A pull request behind its base is brought level by merging the base in, except one into a
// fork's ours/ branch, whose commits are rebased instead: that branch takes no merge commit,
// and its CI refuses one (FORGEJO-75).
func TestUpdateBranchRebasesOntoAnOursBranch(t *testing.T) {
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+" style="+r.URL.Query().Get("style"))
	}))
	t.Cleanup(server.Close)
	c := &forgejo.Client{Base: server.URL, HTTP: server.Client()}

	for _, base := range []string{"ours/v17.0.1", "main"} {
		if err := updateBranch(c, "o/r", 3, base); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"POST /repos/o/r/pulls/3/update style=rebase", "POST /repos/o/r/pulls/3/update style=merge"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("updates %q, want %q", got, want)
	}
}
