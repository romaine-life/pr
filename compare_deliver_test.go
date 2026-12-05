// The delivery follower side by side with the Rust crate's (ATT-134): TestCompareDeliver
// builds seeded worlds (a repo's releases, tags, statuses, runs, jobs, logs, workflow files,
// go.mod files, topics, downstream repos, comments, cluster apps and installs) that a
// scripted Forge answers from, runs three looks of Look.Advance in a row through each,
// carrying the delivery, then Rerun, RerunOpen and MergedNote, and writes each world with
// what Go answered and every write it made into CMP_DIR/deliver.jsonl, for the Rust crate's
// compare test to answer from the same world. Skipped unless CMP_DIR is set.

package pr

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/ordos/cluster"
	"forgejo.romaine.life/ordos/forgejo-api"
	"forgejo.romaine.life/ordos/strip-protocol"
)

// cmpWorld is what the scripted Forge answers from. A key joins a call's arguments with
// "|"; a missing key answers as Forgejo would for nothing there.
type cmpWorld struct {
	Releases     map[string][]forgejo.Release     `json:"releases"`
	Tags         map[string][]forgejo.Tag         `json:"tags"`
	Contains     map[string]bool                  `json:"contains"`
	After        map[string][]forgejo.Commit      `json:"after"`
	Files        map[string]string                `json:"files"`
	ReleaseFiles map[string]string                `json:"releaseFiles"`
	Repos        map[string][]forgejo.Repo        `json:"repos"`
	Topics       map[string][]string              `json:"topics"`
	Runs         map[string][]forgejo.WorkflowRun `json:"runs"`
	RunByIndex   map[string]forgejo.Run           `json:"runByIndex"`
	CommitRuns   map[string][]forgejo.Run         `json:"commitRuns"`
	Jobs         map[string][]forgejo.Job         `json:"jobs"`
	JobLogs      map[string]string                `json:"jobLogs"`
	Workflows    map[string][]string              `json:"workflows"`
	PRs          map[string]forgejo.PR            `json:"prs"`
	PRByHead     map[string]forgejo.PR            `json:"prByHead"`
	Comments     map[string][]forgejo.Comment     `json:"comments"`
	Statuses     map[string][]forgejo.Status      `json:"statuses"`
	Outdated     bool                             `json:"outdated"`
	Behind       int                              `json:"behind"`
	Refuse       map[string]string                `json:"refuse"` // a write refused, by "<call>|<args>"
	Installed    map[string]Install               `json:"installed"`
	Apps         []cluster.App                    `json:"apps"`
	ClusterErr   string                           `json:"clusterErr"`
	Reports      []ApplyReport                    `json:"reports"`
	PCReports    []PCReport                       `json:"pcReports"`
}

type cmpForge struct {
	w      *cmpWorld
	writes []string
}

func key(parts ...any) string {
	s := make([]string, len(parts))
	for i, p := range parts {
		s[i] = fmt.Sprint(p)
	}
	return strings.Join(s, "|")
}

func (f *cmpForge) write(call string, parts ...any) error {
	k := key(append([]any{call}, parts...)...)
	f.writes = append(f.writes, k)
	if why, ok := f.w.Refuse[k]; ok {
		return errors.New(why)
	}
	return nil
}

func (f *cmpForge) Releases(repo string) ([]forgejo.Release, error) { return f.w.Releases[repo], nil }
func (f *cmpForge) Tags(repo string) ([]forgejo.Tag, error)         { return f.w.Tags[repo], nil }
func (f *cmpForge) Contains(repo, ref, sha string) (bool, error) {
	return f.w.Contains[key(repo, ref, sha)], nil
}
func (f *cmpForge) After(repo, ref, sha string) ([]forgejo.Commit, error) {
	return f.w.After[key(repo, ref, sha)], nil
}
func (f *cmpForge) File(repo, ref, path string) ([]byte, error) {
	if s, ok := f.w.Files[key(repo, ref, path)]; ok {
		return []byte(s), nil
	}
	return nil, forgejo.ErrNotFound
}
func (f *cmpForge) ReleaseFile(repo, tag, name string) ([]byte, error) {
	if s, ok := f.w.ReleaseFiles[key(repo, tag, name)]; ok {
		return []byte(s), nil
	}
	return nil, forgejo.ErrNotFound
}
func (f *cmpForge) Repos(owner string) ([]forgejo.Repo, error) {
	if r, ok := f.w.Repos[owner]; ok {
		return r, nil
	}
	return nil, forgejo.ErrNotFound
}
func (f *cmpForge) Topics(repo string) ([]string, error) {
	if t, ok := f.w.Topics[repo]; ok {
		return t, nil
	}
	return nil, forgejo.ErrNotFound
}
func (f *cmpForge) DefaultBranch(repo string) (string, error) { return "main", nil }
func (f *cmpForge) Dispatch(repo, workflow, ref string) error {
	return f.write("dispatch", repo, workflow, ref)
}
func (f *cmpForge) Runs(repo, workflow string, since time.Time) ([]forgejo.WorkflowRun, error) {
	var out []forgejo.WorkflowRun
	for _, r := range f.w.Runs[key(repo, workflow)] {
		if at, err := time.Parse(time.RFC3339, r.Created); err == nil && !at.Before(since) {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *cmpForge) Run(repo string, index int) (forgejo.Run, error) {
	return f.w.RunByIndex[key(repo, index)], nil
}
func (f *cmpForge) CommitRuns(repo, sha string) ([]forgejo.Run, error) {
	return f.w.CommitRuns[key(repo, sha)], nil
}
func (f *cmpForge) Jobs(repo string, runID int64) ([]forgejo.Job, error) {
	return f.w.Jobs[key(repo, runID)], nil
}
func (f *cmpForge) Job(repo string, id int64) (*forgejo.Job, error) {
	for _, list := range f.w.Jobs {
		for _, j := range list {
			if j.ID == id {
				return &j, nil
			}
		}
	}
	return &forgejo.Job{ID: id}, nil
}
func (f *cmpForge) JobLog(repo string, id, offset int64) ([]byte, error) {
	if s, ok := f.w.JobLogs[key(repo, id)]; ok {
		return []byte(s), nil
	}
	return nil, forgejo.ErrNoLog
}
func (f *cmpForge) Rerun(repo string, id int64) error  { return f.write("rerun", repo, id) }
func (f *cmpForge) Cancel(repo string, id int64) error { return f.write("cancel", repo, id) }
func (f *cmpForge) Workflows(repo, ref string) ([]string, error) {
	if w, ok := f.w.Workflows[key(repo, ref)]; ok {
		return w, nil
	}
	return nil, forgejo.ErrNotFound
}
func (f *cmpForge) PRByHead(repo, head string) (*forgejo.PR, error) {
	if p, ok := f.w.PRByHead[key(repo, head)]; ok {
		return &p, nil
	}
	return nil, nil
}
func (f *cmpForge) PR(repo string, n int) (*forgejo.PR, error) {
	if p, ok := f.w.PRs[key(repo, n)]; ok {
		return &p, nil
	}
	return nil, forgejo.ErrNotFound
}
func (f *cmpForge) Comments(repo string, n int) ([]forgejo.Comment, error) {
	return f.w.Comments[key(repo, n)], nil
}
func (f *cmpForge) Statuses(repo, sha string) ([]forgejo.Status, error) {
	return f.w.Statuses[key(repo, sha)], nil
}
func (f *cmpForge) BlocksOutdated(repo, branch string) (bool, error) { return f.w.Outdated, nil }
func (f *cmpForge) Behind(repo, base, head string) (int, error)      { return f.w.Behind, nil }
func (f *cmpForge) UpdateBranch(repo string, n int) error            { return f.write("update", repo, n) }

const (
	cmpRepo   = "romaine-life/app"
	cmpModule = "forgejo.romaine.life/romaine-life/app"
	cmpT0     = int64(1796000000) // the merge
)

func cmpStamp(at int64) string { return time.Unix(at, 0).UTC().Format(time.RFC3339) }

var cmpWorkflowTexts = []string{
	"name: Release\non:\n  workflow_dispatch:\njobs:\n  r:\n    runs-on: x\n",
	"on:\n  push:\n    branches: [main]\n  workflow_dispatch:\njobs:\n  r:\n    runs-on: x\n",
	"on:\n  push:\n    paths: [src/**]\n  workflow_dispatch:\n",
	"on: push\njobs:\n  ci:\n    runs-on: x\n",
	"on:\n  pull_request:\n",
	"on:\n  push:\n    tags: ['v*']\n",
}

// cmpWorldOf builds a world around a merged PR of cmpRepo.
func cmpWorldOf(r *rand.Rand) (cmpWorld, records.Note) {
	w := cmpWorld{Releases: map[string][]forgejo.Release{}, Tags: map[string][]forgejo.Tag{}, Contains: map[string]bool{},
		After: map[string][]forgejo.Commit{}, Files: map[string]string{}, ReleaseFiles: map[string]string{},
		Repos: map[string][]forgejo.Repo{}, Topics: map[string][]string{}, Runs: map[string][]forgejo.WorkflowRun{},
		RunByIndex: map[string]forgejo.Run{}, CommitRuns: map[string][]forgejo.Run{}, Jobs: map[string][]forgejo.Job{},
		JobLogs: map[string]string{}, Workflows: map[string][]string{}, PRs: map[string]forgejo.PR{},
		PRByHead: map[string]forgejo.PR{}, Comments: map[string][]forgejo.Comment{}, Statuses: map[string][]forgejo.Status{},
		Refuse: map[string]string{}}
	one := func(xs ...string) string { return xs[r.IntN(len(xs))] }
	coin := func(n int) bool { return r.IntN(n) == 0 }
	n := records.Note{Host: forgejo.Host, Repo: cmpRepo, Number: 5, Title: "the change", URL: "https://" + forgejo.Host + "/" + cmpRepo + "/pulls/5",
		State: "merged", Merge: "m1", Merged: cmpT0, Release: one("", records.CheckPassed, records.CheckFailed, records.CheckRunning),
		Released: cmpT0 + int64(r.IntN(900))}
	if coin(15) {
		n.Merge = ""
	}
	if coin(10) {
		n.Host = ""
	}
	// The repo's own topics, workflows and releases.
	if !coin(5) {
		var ts []string
		for _, t := range []string{"ci-go", "ci-release", "app", "release-module", "nas", "applier-avatars.home", "ci-tofu", "ci-docs"} {
			if coin(3) {
				ts = append(ts, t)
			}
		}
		w.Topics[cmpRepo] = ts
	}
	if !coin(4) {
		var names []string
		for _, name := range []string{"release.yml", "ci.yml", "docs.yml"} {
			if coin(2) {
				names = append(names, name)
				w.Files[key(cmpRepo, "main", workflowDir+name)] = cmpWorkflowTexts[r.IntN(len(cmpWorkflowTexts))]
			}
		}
		w.Workflows[key(cmpRepo, "main")] = names
	}
	tags := []string{"v1.0.0", "v1.0.1", "v1.1.0"}
	for i := r.IntN(3); i > 0; i-- {
		tag := tags[r.IntN(len(tags))]
		commit := one("m1", "c1", "c2", "")
		rel := forgejo.Release{Tag: tag, Commit: commit, Draft: coin(4), Created: cmpStamp(cmpT0 + int64(r.IntN(1200)) - 300),
			HTMLURL: "https://" + forgejo.Host + "/" + cmpRepo + "/releases/tag/" + tag}
		w.Releases[cmpRepo] = append(w.Releases[cmpRepo], rel)
		w.Tags[cmpRepo] = append(w.Tags[cmpRepo], forgejo.Tag{Name: tag, Commit: struct {
			SHA string `json:"sha"`
		}{SHA: one(commit, "c3")}})
		w.Contains[key(cmpRepo, commit, "m1")] = coin(2)
		if coin(2) {
			w.Files[key(cmpRepo, tag, "go.mod")] = "module " + cmpModule + "\n"
		}
		if coin(3) {
			w.ReleaseFiles[key(cmpRepo, tag, "image.txt")] = one("forgejo.romaine.life/romaine-life/app:v0.9.0\n", "x\n")
		}
		if coin(2) {
			w.Files[key(cmpRepo, tag, "at-app.json")] = one(`{"apps":{"app":{"targets":["nelsonpc"]}}}`, `{"apps":{"other":{}}}`, `{bad`, "\ufeff{\"apps\":{}}")
		}
	}
	// The merge commit's statuses, runs and jobs.
	for i := r.IntN(4); i > 0; i-- {
		number := 1 + r.IntN(3)
		w.Statuses[key(cmpRepo, "m1")] = append(w.Statuses[key(cmpRepo, "m1")], forgejo.Status{
			Context: one("release / build (push)", "ci / test (push)", "Suite release / deliver (push)", batchContext),
			Status:  one("success", "failure", "pending", "skipped", "warning"), Description: one(blockedJob, "Successful in 1m2s", "Failing after 1s"),
			TargetURL: fmt.Sprintf("/%s/actions/runs/%d/jobs/%d", cmpRepo, number, r.IntN(2)), Created: cmpStamp(cmpT0 + 10)})
	}
	for number := 1; number <= 3; number++ {
		run := forgejo.Run{ID: int64(500 + number), Index: number, Workflow: one("release.yml", "ci.yml", "release/ci.yml", defaultSuitePush),
			Status: one("success", "failure", "cancelled", "running", "waiting"), CommitSHA: "m1", Event: one("push", "workflow_dispatch"),
			HTMLURL: fmt.Sprintf("https://%s/%s/actions/runs/%d", forgejo.Host, cmpRepo, number), Started: cmpStamp(cmpT0 + 20), Stopped: cmpStamp(cmpT0 + 200)}
		w.RunByIndex[key(cmpRepo, number)] = run
		if coin(2) {
			w.CommitRuns[key(cmpRepo, one("m1", "c1", "c2"))] = append(w.CommitRuns[key(cmpRepo, "m1")], run)
		}
		var jobs []forgejo.Job
		for j := r.IntN(3); j > 0; j-- {
			job := forgejo.Job{ID: int64(900 + 10*number + j), Name: one("build", "deliver", "release / deliver", "test"),
				Status: one("success", "failure", "cancelled", "skipped", "waiting", "running"), TaskID: int64(r.IntN(2)),
				HTMLURL: fmt.Sprintf("https://%s/%s/actions/runs/%d/jobs/%d", forgejo.Host, cmpRepo, number, j)}
			if coin(2) {
				job.Outputs = map[string]string{deliveredOutput: one("applied", "none", "published v1.0.1", "drafted v1.0.1")}
			}
			if coin(2) {
				job.Steps = []forgejo.Step{{Number: 1, Name: "Set up job", Status: "success", Started: cmpStamp(cmpT0 + 30), Stopped: cmpStamp(cmpT0 + 40)}}
			}
			if coin(2) {
				w.JobLogs[key(cmpRepo, job.ID)] = one("nelsonpc: Upgraded tool app from v1.0.0 to v1.0.1\nupstairspc: up to date\n",
					"nelsonpc: not reachable\n", "upstairspc: error: busy\nupstairspc wake aa: SSH exit 2\n")
			}
			jobs = append(jobs, job)
		}
		w.Jobs[key(cmpRepo, run.ID)] = jobs
	}
	w.After[key(cmpRepo, "main", "m1")] = []forgejo.Commit{{SHA: "c2", Parents: []forgejo.Commit{{SHA: "c1"}}}, {SHA: "c1", Parents: []forgejo.Commit{{SHA: one("m1", "x")}}}}
	// Runs strip-owner started.
	for _, wf := range []string{"release.yml", "dispatch.yml", "release/ci.yml"} {
		for i := r.IntN(2); i > 0; i-- {
			w.Runs[key(cmpRepo, wf)] = append(w.Runs[key(cmpRepo, wf)], forgejo.WorkflowRun{ID: int64(700 + r.IntN(5)),
				Workflow: wf, Status: one("success", "failure", "cancelled", "running"), Created: cmpStamp(cmpT0 + int64(r.IntN(3000))),
				HTMLURL: fmt.Sprintf("https://%s/%s/actions/runs/%d", forgejo.Host, cmpRepo, 40+r.IntN(5))})
		}
	}
	// Downstream repos taking the module up.
	var repos []forgejo.Repo
	for _, down := range []string{"romaine-life/down", "romaine-life/off"} {
		if coin(2) {
			continue
		}
		topics := []string{}
		if down == "romaine-life/down" {
			topics = append(topics, "ci-go")
			if coin(4) {
				topics = append(topics, "no-take-up")
			}
		}
		repos = append(repos, forgejo.Repo{FullName: down, Topics: topics})
		w.Topics[down] = topics
		w.Files[key(down, "main", "go.mod")] = "module x/" + down + "\nrequire " + cmpModule + " " + one("v1.0.0", "v1.0.1", "v1.2.0") + "\n"
		if down == "romaine-life/off" {
			w.Files[key(down, "main", workflowDir+bumpWorkflow)] = one("with:\n  go-mod-path: sub\n  module: "+cmpModule+"\n", "x: "+cmpModule+"/more\n")
			w.Files[key(down, "main", "sub/go.mod")] = w.Files[key(down, "main", "go.mod")]
			w.Files[key(down, "main", workflowDir+releaseWorkflow)] = cmpWorkflowTexts[r.IntN(2)]
		}
		w.Releases[down] = []forgejo.Release{{Tag: "v3.0.0", Commit: "d1", Created: cmpStamp(cmpT0 + 100), HTMLURL: "u"}}
		w.Files[key(down, "v3.0.0", "go.mod")] = w.Files[key(down, "main", "go.mod")]
	}
	if repos != nil {
		w.Repos["romaine-life"] = repos
	}
	// merge-queue's word, the PR itself and a take-up PR.
	if coin(3) {
		w.Comments[key(cmpRepo, 5)] = []forgejo.Comment{{User: struct {
			Login string `json:"login"`
		}{Login: "merge-queue"}, Body: one(noBumpSaid+" Nothing compiles it.",
			"merge-queue couldn't write romaine-life/down's dependency bump for this change, so it doesn't take it yet: go: conflict")}}
	}
	pr := forgejo.PR{Number: 5, Title: n.Title, HTMLURL: n.URL, State: one("closed", "open"), Merged: coin(2),
		MergedAt: cmpStamp(cmpT0), MergeCommitSHA: one("m1", ""), Body: one("See https://openproject.home.romaine.life/wp/ATT-134", "none")}
	pr.Head.SHA = "h1"
	w.PRs[key(cmpRepo, 5)] = pr
	w.Statuses[key(cmpRepo, "h1")] = w.Statuses[key(cmpRepo, "m1")]
	for id := 700; id < 705; id++ {
		w.PRByHead[key("romaine-life/off", fmt.Sprintf("deps/%d", id))] = forgejo.PR{Number: 9, Title: "deps", HTMLURL: "https://x/9",
			State: one("open", "closed"), Mergeable: coin(2), Created: cmpStamp(cmpT0)}
	}
	w.Outdated, w.Behind = coin(2), r.IntN(2)
	// The PCs, the cluster and the appliers.
	w.Files[key(homeRepo, "main", homeState)] = `{"machines":{"nelsonpc":{},"upstairspc":{"forgejoRunner":{}}}}`
	if coin(3) {
		w.Files[key(suitesRepo, "main", checkedOut)] = `["upstairspc"]`
	}
	if coin(2) {
		w.Installed = map[string]Install{cmpRepo: {Tool: "app", Repo: cmpRepo, Tag: one("v1.0.0", "v1.0.1", "v1.1.0")}}
	}
	if coin(2) {
		w.Apps = []cluster.App{{Name: "app", Sources: []cluster.Source{{Repo: cmpRepo, Revision: one("m1", "c1", "c2")}},
			Sync: one("Synced", "OutOfSync"), Health: one("Healthy", "Degraded", "Progressing"), Operation: one("Succeeded", "Failed"),
			OperationRevision: one("m1", "c0"), Images: []string{one("forgejo.romaine.life/romaine-life/app:v1.0.1", "romainecr.azurecr.io/app:abcdef1")}}}
	} else if coin(3) {
		w.ClusterErr = "argo isn't answering"
	}
	if coin(2) {
		w.Reports = []ApplyReport{{Action: one(ReportApplied, ReportFailed, "planned"), Reason: "boom\nmore", To: one("m1", "c1", "c0"), At: cmpT0 + 50}}
	}
	if coin(2) {
		w.PCReports = []PCReport{{PC: "nelsonpc", Version: one("v1.0.1", "v0.9"), At: cmpT0 + 60}, {PC: "upstairspc", Failed: "disk", At: cmpT0 + 70}}
	}
	if coin(5) {
		w.Refuse[key("dispatch", cmpRepo, "release.yml", "main")] = "Forgejo refused"
	}
	return w, n
}

// cmpLook is a Look over the world at now.
func cmpLook(w *cmpWorld, f *cmpForge, now int64) Look {
	l := Look{Forge: f, Usual: func(repo, stage string) int64 { return int64(len(repo) + len(stage)) },
		Now: func() time.Time { return time.Unix(now, 0) }}
	if w.Installed != nil {
		l.Installed = func() (map[string]Install, error) { return w.Installed, nil }
	}
	if w.Apps != nil || w.ClusterErr != "" {
		l.Cluster = func() ([]cluster.App, error) {
			if w.ClusterErr != "" {
				return nil, errors.New(w.ClusterErr)
			}
			return w.Apps, nil
		}
	}
	if w.Reports != nil {
		l.Reports = func(source, repo string, since int64) ([]ApplyReport, error) { return w.Reports, nil }
	}
	if w.PCReports != nil {
		l.PCReports = func(tool string, since int64) ([]PCReport, error) { return w.PCReports, nil }
	}
	return l
}

type cmpLookOut struct {
	// Written when the look answered: the next look changes the targets it shares.
	Delivery json.RawMessage  `json:"delivery"`
	Problem  string           `json:"problem"`
	Times    []records.Timing `json:"times"`
	Err      string           `json:"err"`
	Writes   []string         `json:"writes"`
}

func TestCompareDeliver(t *testing.T) {
	dir := os.Getenv("CMP_DIR")
	if dir == "" {
		t.Skip("CMP_DIR not set")
	}
	f, err := os.Create(filepath.Join(dir, "deliver.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	defer bw.Flush()
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	r := rand.New(rand.NewPCG(134, 2189))
	for i := 0; i < 600; i++ {
		w, n := cmpWorldOf(r)
		var d records.Delivery
		var looks []cmpLookOut
		for _, now := range []int64{cmpT0 + 300, cmpT0 + 900, cmpT0 + 4000} {
			fg := &cmpForge{w: &w}
			l := cmpLook(&w, fg, now)
			out, problem, times, err := l.Advance(n, d)
			written, merr := json.Marshal(out)
			if merr != nil {
				t.Fatal(merr)
			}
			looks = append(looks, cmpLookOut{Delivery: written, Problem: problem, Times: times, Err: errText(err), Writes: fg.writes})
			// The next look starts from its own copy, as strip-owner reads it back from the strip.
			d = records.Delivery{}
			if err := json.Unmarshal(written, &d); err != nil {
				t.Fatal(err)
			}
		}
		fg := &cmpForge{w: &w}
		why := []string{"", "a runner died"}[r.IntN(2)]
		var first records.Delivery
		if err := json.Unmarshal(looks[0].Delivery, &first); err != nil {
			t.Fatal(err)
		}
		rd, ran, rerr := cmpLook(&w, fg, cmpT0+5000).Rerun(n, first, why)
		rerun := map[string]any{"delivery": rd, "ran": ran, "err": errText(rerr), "writes": fg.writes}
		fo := &cmpForge{w: &w}
		oran, oerr := cmpLook(&w, fo, cmpT0+5000).RerunOpen(n, why)
		open := map[string]any{"ran": oran, "err": errText(oerr), "writes": fo.writes}
		mn, merged, merr := cmpLook(&w, &cmpForge{w: &w}, cmpT0).MergedNote(records.Note{Repo: cmpRepo, Number: 5})
		mergedNote := map[string]any{"note": mn, "merged": merged, "err": errText(merr)}
		ticket, terr := cmpLook(&w, &cmpForge{w: &w}, cmpT0).Ticket(n)
		if err := enc.Encode(map[string]any{"world": w, "note": n, "why": why, "looks": looks, "rerun": rerun, "open": open,
			"mergedNote": mergedNote, "ticket": map[string]any{"ticket": ticket, "err": errText(terr)}}); err != nil {
			t.Fatal(err)
		}
	}
}
