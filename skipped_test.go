package pr

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// suiteBefore is the release suite as it stood when run 291 was made; suiteAfter, a
// later change the run never read.
const suiteBefore = `jobs:
  scope:
    runs-on: ubuntu-latest
  module:
    needs: scope
    if: >-
      github.event_name != 'pull_request'
      && needs.scope.outputs.module == 'true'
  check-build:
    name: check-build (${{ matrix.toolchain }})
    needs: [scope]
    if: ${{ github.event_name == 'pull_request' }}
  check-package:
    needs: [scope, check-build]
    if: needs.scope.outputs.build == 'true'
  reused-checks:
    needs: [scope, check-build]
    if: always() && github.event_name == 'pull_request'
  home-sync:
    uses: romaine-life/pipeline-templates/.forgejo/workflows/home-sync.yml@main
`

const suiteAfter = `jobs:
  module:
    if: a later condition
`

const homeSync = `jobs:
  prune-releases:
    if: inputs.release-tag
`

// fakeSuites is a Forgejo holding o/r's run 291, made at 10:00 from the release suite, and
// pipeline-templates' history around it. own is o/r's own checks.yml at the run's commit,
// for a run made from it.
type fakeSuites struct {
	jobs     []forgejo.Job
	workflow string
	own      string
}

func (f *fakeSuites) client(t *testing.T) *forgejo.Client {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch path := r.URL.Path; {
		case path == "/repos/o/r/actions/runs" && q.Get("run_number") == "291":
			fmt.Fprintf(w, `{"workflow_runs":[{"id":1977,"workflow_id":%q,"commit_sha":"%s","created":"2026-11-28T10:00:00-08:00"}]}`, f.workflow, strings.Repeat("c", 40))
		case path == "/repos/o/r/actions/runs/1977/jobs":
			writeJSON(w, f.jobs)
		case path == "/repos/o/r/actions/jobs/1/logs":
			fmt.Fprintln(w, "scope's log")
		case path == "/repos/o/r/actions/variables/CI_SUITES_REF":
			w.WriteHeader(404)
		case path == "/repos/romaine-life/pipeline-templates/commits" && q.Get("sha") == "main":
			switch q.Get("path") {
			case "suites/release/ci.yml":
				fmt.Fprint(w, `[{"sha":"after","commit":{"committer":{"date":"2026-11-28T10:20:00-08:00"}}},
					{"sha":"before","commit":{"committer":{"date":"2026-11-28T09:00:00-08:00"}}}]`)
			case ".forgejo/workflows/home-sync.yml":
				fmt.Fprint(w, `[{"sha":"hs","commit":{"committer":{"date":"2026-11-27T09:00:00-08:00"}}}]`)
			default:
				w.WriteHeader(404)
			}
		case path == "/repos/romaine-life/pipeline-templates/raw/suites/release/ci.yml":
			switch q.Get("ref") {
			case "before":
				fmt.Fprint(w, suiteBefore)
			case "after":
				fmt.Fprint(w, suiteAfter)
			default:
				w.WriteHeader(404)
			}
		case path == "/repos/romaine-life/pipeline-templates/raw/.forgejo/workflows/home-sync.yml" && q.Get("ref") == "hs":
			fmt.Fprint(w, homeSync)
		case path == "/repos/o/r/raw/.forgejo/workflows/checks.yml" && q.Get("ref") == strings.Repeat("c", 40) && f.own != "":
			fmt.Fprint(w, f.own)
		case strings.HasPrefix(path, "/repos/o/r/raw/"):
			w.WriteHeader(404)
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(server.Close)
	return &forgejo.Client{Base: server.URL, HTTP: server.Client()}
}

// A skipped job has no log, so a read says what skipped it: its condition from the
// workflow the run was made from, or a need that didn't pass when the condition doesn't
// look at needs' results itself.
func TestReadSaysWhyAJobWasSkipped(t *testing.T) {
	f := &fakeSuites{workflow: "release/ci.yml", jobs: []forgejo.Job{
		job(1, 0, "scope", "success"),
		job(2, 1, "module", "skipped"),
		job(3, 2, "check-build (go) (go, false)", "skipped"),
		job(4, 3, "check-package", "skipped"),
		job(5, 4, "reused-checks", "skipped"),
		job(6, 5, "prune-releases", "skipped"),
	}}
	var out bytes.Buffer
	if err := logs(f.client(t), LogTarget{Repo: "o/r", Run: 291, Job: -1}, LogOptions{Step: -1}, &out); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"== module (skipped)\nskipped: its condition was false: if: github.event_name != 'pull_request' && needs.scope.outputs.module == 'true'\n",
		"== check-build (go) (go, false) (skipped)\nskipped: its condition was false: if: github.event_name == 'pull_request'\n",
		"== check-package (skipped)\nskipped: it needs check-build, which was skipped\n",
		"== reused-checks (skipped)\nskipped: its condition was false: if: always() && github.event_name == 'pull_request'\n",
		"== prune-releases (skipped)\nskipped: its condition was false: if: inputs.release-tag\n",
	}
	for _, w := range want {
		if !strings.Contains(out.String(), w) {
			t.Errorf("missing %q in:\n%s", w, out.String())
		}
	}
	if strings.Contains(out.String(), "a later condition") || strings.Contains(out.String(), "not been executed") {
		t.Errorf("read the suite as it is now, or asked Forgejo for a log:\n%s", out.String())
	}
}

// A run made from the repository's own workflow reads it at the run's commit.
func TestReadSaysWhyAJobOfTheRepositorysOwnWorkflowWasSkipped(t *testing.T) {
	f := &fakeSuites{workflow: "checks.yml", own: "jobs:\n  check-race:\n    if: needs.scope.outputs.go == 'true'\n",
		jobs: []forgejo.Job{job(1, 0, "check-race", "skipped")}}
	var out bytes.Buffer
	if err := logs(f.client(t), LogTarget{Repo: "o/r", Run: 291, Job: -1}, LogOptions{Step: -1}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "== check-race (skipped)\nskipped: its condition was false: if: needs.scope.outputs.go == 'true'\n" {
		t.Errorf("got %q", got)
	}
}

// A condition that can't be read is said in its place, and the read goes on.
func TestReadSaysWhenASkippedJobsConditionCantBeRead(t *testing.T) {
	f := &fakeSuites{workflow: "checks.yml", jobs: []forgejo.Job{job(1, 0, "gone", "skipped")}}
	var out bytes.Buffer
	if err := logs(f.client(t), LogTarget{Repo: "o/r", Run: 291, Job: -1}, LogOptions{Step: -1}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "== gone (skipped)\nskipped by its workflow; reading the condition failed: o/r has no workflow checks.yml") {
		t.Errorf("got %q", got)
	}
}
