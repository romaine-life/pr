package pr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
	"forgejo.romaine.life/romaine-life/strip-store"
)

// A Forgejo PR into the default branch is merge-queue's to land and strip-owner's to
// follow to its release, so pull-request ready hands it over and never merges it (AHT-112). One
// already handed over is handed over again, which asks merge-queue to look again
// (RLAHT-3).
func TestReadyHandsAPRIntoTheDefaultBranchOver(t *testing.T) {
	store, err := stripstore.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	records.UseLocal(stripstore.NewServer(store))
	t.Cleanup(func() { records.UseLocal(nil) })
	handedBefore := Note{Host: forgejo.Host, Repo: "o/r", Number: 2, Title: "y", URL: "https://pr/2", State: "CI running"}
	store.Note(handedBefore)
	store.Hand(handedBefore)

	for _, tc := range []struct {
		name      string
		pr        forgejo.PR
		number    int
		dryRun    bool
		retitled  string
		handed    bool
		want, err string
	}{
		{name: "open", pr: forgejo.PR{State: "open", Title: "x"}, handed: true, want: "follows it to its release"},
		{name: "a draft loses its prefix first", pr: forgejo.PR{State: "open", Title: "WIP: x"}, retitled: "x", handed: true, want: "follows it to its release"},
		{name: "already handed over", pr: forgejo.PR{State: "open", Title: "y"}, number: 2, handed: true, want: "follows it to its release"},
		{name: "dry run", pr: forgejo.PR{State: "open", Title: "x"}, dryRun: true, want: "would hand it to merge-queue"},
		{name: "already merged", pr: forgejo.PR{State: "closed", Merged: true, HTMLURL: "https://pr/1"}, err: "pull-request merge https://pr/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.pr.Base.Ref = "main"
			if tc.number == 0 {
				tc.number = 1
			}
			prPath := fmt.Sprintf("/repos/o/r/pulls/%d", tc.number)
			var writes []string
			retitled := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/repos/o/r":
					json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
				case r.Method == "GET" && r.URL.Path == prPath:
					json.NewEncoder(w).Encode(tc.pr)
				case r.Method == "PATCH" && r.URL.Path == prPath:
					var body struct{ Title string }
					json.NewDecoder(r.Body).Decode(&body)
					retitled = body.Title
				default:
					writes = append(writes, r.Method+" "+r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			c := &forgejo.Client{Base: server.URL, HTTP: server.Client()}
			handed := false
			hand := func(Ref) error {
				if retitled != tc.retitled {
					t.Errorf("handed over before the WIP prefix was dropped")
				}
				handed = true
				return nil
			}
			var out bytes.Buffer
			err := readyOn(c, Ref{Host: forgejo.Host, Repo: "o/r", Number: tc.number}, ReadyOptions{AutoMerge: true, DryRun: tc.dryRun}, &out, hand)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, want an error naming %q", err, tc.err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if handed != tc.handed || retitled != tc.retitled || len(writes) > 0 {
				t.Fatalf("handed=%t retitled=%q other requests %v", handed, retitled, writes)
			}
			if !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "nothing left to run") || tc.dryRun && strings.Contains(out.String(), "lands this PR") {
				t.Fatalf("printed %q", out.String())
			}
		})
	}
}
