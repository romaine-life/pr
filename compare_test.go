// The Rust crate's answers side by side with the Go's (ATT-134): TestCompare runs the
// package's functions over fixed edge cases and a seeded fuzz and writes each case, with
// what Go answered, into CMP_DIR/cases.jsonl, for the Rust crate's compare test
// (rust/tests/compare.rs) to run through the crate and compare. Skipped unless CMP_DIR is
// set; README.md says how to run it.

package pr

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"forgejo.romaine.life/ordos/forgejo-api"
	"forgejo.romaine.life/ordos/strip-protocol"
	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"
)

type anyNode = yaml.Node

var yamlUnmarshal = yaml.Unmarshal

type cmpCase struct {
	Fn  string `json:"fn"`
	In  []any  `json:"in"`
	Out any    `json:"out"`
}

type cmpWriter struct {
	enc   *json.Encoder
	count map[string]int
}

func (c *cmpWriter) emit(fn string, out any, in ...any) {
	c.count[fn]++
	if err := c.enc.Encode(cmpCase{Fn: fn, In: in, Out: out}); err != nil {
		panic(err)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// pick builds a text of n pieces drawn from pieces.
func pick(r *rand.Rand, pieces []string, n int) string {
	var b strings.Builder
	for k := r.IntN(n) + 1; k > 0; k-- {
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

var (
	cmpWords = []string{"a", "b", "x", " ", "  ", "\t", "\n", "-", "_", ".", "/", ":", "#", "@", "é", "日本", "\r",
		"main", "release", "push", "v1", "0", "9", "(", ")", "'", "\"", "*", "?", "[", "]", "{", "}", ",", "~", "^", "\\",
		"$", "%", "!", "|", "<", ">", "&"}
	cmpStatuses = []string{"success", "failure", "error", "pending", "warning", "skipped", abandoned, "cancelled", "blocked", ""}
	cmpContexts = []string{"ci / build (push)", "ci / test (pull_request)", "Suite go / test (push)", forgejo.QueueContext,
		batchContext, "release / deliver (push)", "x", "", "a / b / c (push)", "docs (pull_request_target)"}
	cmpDescs = []string{"Successful in 1m11s", "Failing after 2s", "Has started running", blockedJob, "Waiting to run",
		"Successful in 1h2m3s", "in 5s", "", "Successful in 99999999999999999999s", "Has been cancelled",
		"delivered with o/lib#7's batch", "delivering with romaine-life/x@abc's batch", "not delivered: o/lib#7's batch didn't start"}
	cmpURLs = []string{"/romaine-life/x/actions/runs/12/jobs/0", "https://" + forgejo.Host + "/romaine-life/x/actions/runs/7/jobs/2",
		"https://" + forgejo.Host + "/romaine-life/x/actions/runs/007", "/" + suitesRepo + "/actions/runs/55", "https://example.com/", "",
		"https://" + forgejo.Host + "/" + suitesRepo + "/actions/runs/88/jobs/1", "/a/b/actions/runs/x"}
	cmpStamps = []string{"2026-12-05T10:00:00Z", "2026-12-05T10:00:05-08:00", "0001-01-01T00:00:00Z", "", "garbage",
		"2026-12-05T10:01:11.5Z", "1999-01-01T00:00:00Z", "2026-12-05T09:59:00Z"}
)

func cmpStatus(r *rand.Rand) forgejo.Status {
	return forgejo.Status{
		Context:     cmpContexts[r.IntN(len(cmpContexts))],
		Status:      cmpStatuses[r.IntN(len(cmpStatuses))],
		Description: cmpDescs[r.IntN(len(cmpDescs))],
		TargetURL:   cmpURLs[r.IntN(len(cmpURLs))],
		Created:     cmpStamps[r.IntN(len(cmpStamps))],
	}
}

func cmpStatusList(r *rand.Rand) []forgejo.Status {
	var out []forgejo.Status
	for k := r.IntN(6); k > 0; k-- {
		out = append(out, cmpStatus(r))
	}
	return out
}

var cmpJobNames = []string{"build", "test", "deliver", "release / deliver", "lint", "build (rust, linux)", "pcs", "a"}
var cmpJobStatuses = []string{"success", "failure", "cancelled", "skipped", "running", "waiting", "blocked"}

func cmpJob(r *rand.Rand, i int) forgejo.Job {
	j := forgejo.Job{
		ID:      int64(100 + i),
		Name:    cmpJobNames[r.IntN(len(cmpJobNames))],
		Status:  cmpJobStatuses[r.IntN(len(cmpJobStatuses))],
		HTMLURL: fmt.Sprintf("https://%s/romaine-life/x/actions/runs/%d/jobs/%d", forgejo.Host, 1+r.IntN(3), r.IntN(4)),
		TaskID:  int64(r.IntN(3)),
	}
	for k := r.IntN(3); k > 0; k-- {
		needs := []string{"build", "test", "__namespace.abc.pcs", "__namespace..build", "lint", "__namespace.h.deliver", "x.test"}
		j.Needs = append(j.Needs, needs[r.IntN(len(needs))])
	}
	for k := r.IntN(4); k > 0; k-- {
		j.Steps = append(j.Steps, forgejo.Step{Number: k, Name: "step", Status: cmpJobStatuses[r.IntN(len(cmpJobStatuses))],
			Started: cmpStamps[r.IntN(len(cmpStamps))], Stopped: cmpStamps[r.IntN(len(cmpStamps))]})
	}
	if r.IntN(3) == 0 {
		j.Outputs = map[string]string{deliveredOutput: []string{"applied", "none", "published v1.2.3", " ", "drafted v2"}[r.IntN(5)]}
	}
	return j
}

func cmpJobs(r *rand.Rand) []forgejo.Job {
	var out []forgejo.Job
	for i := r.IntN(6); i > 0; i-- {
		out = append(out, cmpJob(r, i))
	}
	return out
}

// workflowDocJSON is a decoded workflowDoc as the Rust side reads it: jobs sorted by key.
func workflowDocJSON(doc workflowDoc) any {
	type node struct {
		Kind    uint32   `json:"kind"`
		Value   string   `json:"value"`
		Items   []string `json:"items"`
		Tag     string   `json:"tag"`
		ListOut []string `json:"list"`
	}
	type job struct {
		Key   string `json:"key"`
		Name  string `json:"name"`
		If    node   `json:"if"`
		Needs node   `json:"needs"`
		Uses  string `json:"uses"`
		Cond  string `json:"cond"`
	}
	nodeOf := func(n anyNode) node {
		out := node{Kind: uint32(n.Kind), Value: n.Value, Tag: n.Tag, ListOut: strList(n)}
		for _, c := range n.Content {
			out.Items = append(out.Items, c.Value)
		}
		return out
	}
	var jobs []job
	keys := make([]string, 0, len(doc.Jobs))
	for k := range doc.Jobs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		j := doc.Jobs[k]
		jobs = append(jobs, job{Key: k, Name: j.Name, If: nodeOf(j.If), Needs: nodeOf(j.Needs), Uses: j.Uses, Cond: condition(j.If.Value)})
	}
	return map[string]any{"null": doc.Jobs == nil, "jobs": jobs}
}

func TestCompare(t *testing.T) {
	dir := os.Getenv("CMP_DIR")
	if dir == "" {
		t.Skip("CMP_DIR not set")
	}
	f, err := os.Create(filepath.Join(dir, "cases.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	defer bw.Flush()
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	c := &cmpWriter{enc: enc, count: map[string]int{}}
	r := rand.New(rand.NewPCG(134, 52))

	for i := 0; i < 1500; i++ {
		s := cmpStatus(r)
		c.emit("check_name", checkName(s.Context), s.Context)
		c.emit("took_seconds", tookSeconds(s.Description), s.Description)
		c.emit("run_number", runNumber(s), s)
		c.emit("pending_run", pendingRun(s), s)
		c.emit("page_number", pageNumber(s.TargetURL), s.TargetURL)
		c.emit("batch_run", batchRun(s), s)
		c.emit("landing", landing(s), s)
		c.emit("batch_link", batchLink(s), s)
		c.emit("workflow_of", workflowOf(s), s)
		c.emit("job_repo", jobRepo(s.TargetURL), s.TargetURL)
	}
	for i := 0; i < 1500; i++ {
		list := cmpStatusList(r)
		p, fl, n := tally(list)
		c.emit("tally", []int{p, fl, n}, list)
		c.emit("forgejo_checks", forgejoChecks(list), list)
		c.emit("release_run", releaseRun("romaine-life/x", list), list)
		ci, q := splitQueue(list)
		c.emit("split_queue", map[string]any{"ci": ci, "queue": q}, list)
		blocked := blockedRuns(list)
		var keys []int
		for k := range blocked {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var pairs [][]any
		for _, k := range keys {
			pairs = append(pairs, []any{k, blocked[k]})
		}
		c.emit("blocked_runs", pairs, list)
		c.emit("failed_runs", failedRuns("romaine-life/x", list), list)
		bs := batchStatus(list)
		c.emit("batch_status", bs, list)
		c.emit("require_settled", errText(requireSettledForgejoChecks(list)), list)
		marked, err := markAbandoned(list, func(run int) (string, error) {
			return []string{"failure", "running", "success", "cancelled", "waiting"}[run%5], nil
		})
		c.emit("mark_abandoned", map[string]any{"out": marked, "err": errText(err)}, list)
	}
	for i := 0; i < 600; i++ {
		var runs []checkRun
		for k := r.IntN(5); k > 0; k-- {
			runs = append(runs, checkRun{ID: int64(r.IntN(9)), Name: cmpJobNames[r.IntN(4)],
				Status:     []string{"completed", "in_progress", "queued", ""}[r.IntN(4)],
				Conclusion: []string{"success", "neutral", "skipped", "failure", ""}[r.IntN(5)],
				Started:    cmpStamps[r.IntN(len(cmpStamps))], Completed: cmpStamps[r.IntN(len(cmpStamps))], URL: "u"})
		}
		c.emit("github_checks", githubChecks(runs), runs)
		c.emit("newest_runs", newestRuns(runs), runs)
	}

	logPieces := []string{"2026-12-05T10:00:00.1234Z ", "\x1b[31m", "\x1b[0m", "error: boom", "Error", "fail", "failed", "FATAL",
		"panic:", "it timed out", "not found", "can't", "ok", "all good", "\r", "  ", "\n", "\n", "\n", "line", "errors", "unable",
		"cannot", "denied", "refused", "traceback", "exception", "timeout", "\xff", "é"}
	for i := 0; i < 1500; i++ {
		raw := pick(r, logPieces, 400)
		lines := logLines([]byte(raw))
		c.emit("log_lines", lines, []byte(raw))
		c.emit("error_lines", errorLines(lines), lines)
	}
	for i := 0; i < 1500; i++ {
		jobs := cmpJobs(r)
		var j forgejo.Job
		if len(jobs) > 0 {
			j = jobs[r.IntN(len(jobs))]
		} else {
			j = cmpJob(r, 0)
		}
		c.emit("called_jobs", calledJobs(j), j)
		c.emit("plain_needs", plainNeeds(j), j)
		c.emit("no_log_reason", noLogReason(j, forgejo.ErrNoLog), j)
		c.emit("with_called", withCalled(jobs[:len(jobs)/2], jobs), jobs)
		c.emit("settled", settled(jobs[len(jobs)/2:], jobs), jobs)
		c.emit("first_failures", firstFailures(jobs), jobs)
		c.emit("dependents", dependents(jobs, j), jobs, j)
		c.emit("run_link", runLink(j), j)
		c.emit("follow_verdict", errText(followVerdict(jobs)), jobs)
		idx := r.IntN(4)
		c.emit("job_at", jobAt(jobs, idx), jobs, idx)
		var tj []timedJob
		for _, l := range jobs {
			x := timedJob{Job: l}
			x.started, x.stopped = jobSpan(l)
			if unfinished(x.Status) {
				x.stopped = time.Time{}
			}
			tj = append(tj, x)
		}
		created, _ := forgejoTime(cmpStamps[r.IntN(len(cmpStamps))])
		var ready []int64
		for k := range tj {
			ready = append(ready, readyAt(tj, k, created, 0).Unix())
		}
		c.emit("ready_at", ready, jobs, created.Format(time.RFC3339Nano))
		want := []string{"", "deliver", "release / deliver"}[r.IntN(3)]
		dj, ok := deliveryJob(&records.Target{Job: want}, jobs)
		c.emit("delivery_job", map[string]any{"job": dj, "ok": ok}, jobs, want)
		sn := pick(r, []string{"build ", "(rust, linux)", "日本", "x", ", "}, 30)
		c.emit("shown_name", shownName(sn), sn)
	}
	for _, d := range []time.Duration{0, -5, time.Second / 2, 1500 * time.Millisecond, 59 * time.Second, 61 * time.Minute,
		25 * time.Hour, 2*time.Minute + 54*time.Second + 499*time.Millisecond} {
		c.emit("took", took(d), int64(d))
	}

	// Workflow files: yaml.v3's decode, the triggers, titles and pushes.
	yamlPieces := []string{"jobs:\n", "  build:\n", "  test:\n", "    name: Build\n", "    name: ${{ matrix.x }} build\n",
		"    if: always()\n", "    if: ${{ github.event_name == 'push' }}\n", "    if: >\n      a &&\n      b\n",
		"    needs: build\n", "    needs: [build, lint]\n", "    needs:\n      - build\n      - test\n", "    uses: ./.forgejo/workflows/x.yml\n",
		"    uses: o/r/.forgejo/workflows/y.yml@main\n", "on:\n", "on: push\n", "on: [push, pull_request]\n", "  push:\n",
		"    branches: [main]\n", "    branches:\n      - release\n", "    paths: [a]\n", "    tags: ['v*']\n", "  workflow_dispatch:\n",
		"name: CI\n", "name: \"Quoted\" # c\n", "# comment\n", "  pull_request:\n", "x: &a\n  y: 1\n", "  deploy: *a\n",
		"  <<: *a\n", "    name: ~\n", "    name: [x]\n", "    name: 5\n", "\t", "  : bad\n", "  build:\n", "jobs: 5\n", "jobs: [a]\n",
		"\"q\": 1\n", "    if: 'x'\n", "    name: !!binary aGk=\n", "---\n", "...\n", "  build: ~\n"}
	for i := 0; i < 3000; i++ {
		text := pick(r, yamlPieces, 12)
		var doc workflowDoc
		err := yamlUnmarshal([]byte(text), &doc)
		c.emit("workflow_doc", map[string]any{"doc": workflowDocJSON(doc), "err": errText(err)}, text)
		c.emit("workflow_title", workflowTitle(text, "ci.yml"), text)
		c.emit("triggers", triggers(text), text)
		c.emit("push_runs_on", pushRunsOn(text, "main"), text)
		c.emit("push_path_filtered", pushPathFiltered(text), text)
		c.emit("runs_on_push", runsOnPush(text), text)
		c.emit("runs_on_pr", runsOnPR(text, "main"), text)
		ev, ok := onEvents(text)
		c.emit("on_events", map[string]any{"events": ev, "ok": ok}, text)
	}
	for i := 0; i < 1000; i++ {
		raw := pick(r, []string{" ", "${{", "}}", "a", "&&", "\n", "\t", "always()", "${{ x }}"}, 8)
		c.emit("condition", condition(raw), raw)
		flow := pick(r, []string{"[", "]", "a", ",", " ", "'b'", "\"c\"", "#"}, 8)
		list, ok := flowList(flow)
		c.emit("flow_list", map[string]any{"list": list, "ok": ok}, flow)
		globs := []string{pick(r, []string{"main", "*", "**", "release/*", "v?", "!x", "[ab]"}, 2)}
		branch := pick(r, []string{"main", "release/x", "v1", "a/b", "x"}, 2)
		hit, known := matchesAny(globs, branch)
		c.emit("matches_any", []bool{hit, known}, globs, branch)
	}

	// Versions, go.mod requirements and workflow names.
	versions := []string{"v1.2.3", "v1.2", "v1", "v0.25.1.3", "v1.2.3-rc.1", "v1.2.3-0.20261130000000-abcdef123456",
		"v1.2.3+meta", "v01.2.3", "1.2.3", "v1.10.0", "v1.9.9", "", "v", "v1.2.3-", "v1.2.3-01", "v1.2.3-a.1", "v1.2.3-a.b",
		"v99999999999999999999.0.0", "abcdef1", "v0.1.135-0.20261130000000-abcdef123456", "v0.1.135"}
	for _, a := range versions {
		for _, b := range versions {
			c.emit("at_least", atLeast(a, b), a, b)
			c.emit("go_at_least", goAtLeast(a, b), a, b)
			c.emit("semver_compare", semver.Compare(a, b), a, b)
		}
		c.emit("semver_valid", semver.IsValid(a), a)
		c.emit("shown_version", shownVersion(a), a)
	}
	gomods := []string{"module forgejo.romaine.life/ordos/pr\n\ngo 1.26\n\nrequire (\n\tforgejo.romaine.life/ordos/cluster v0.1.5\n)\n",
		"module x\nrequire forgejo.romaine.life/ordos/cluster v0.1.9 // indirect\n", "module   spaced/mod  \n", "require a/b v1\n"}
	for _, g := range gomods {
		for _, m := range []string{"forgejo.romaine.life/ordos/cluster", "x", "a/b", "forgejo.romaine.life/ordos/clus"} {
			c.emit("required", required(g, m), g, m)
		}
		mod := moduleLine.FindStringSubmatch(g)
		c.emit("module_line", mod, g)
	}
	for i := 0; i < 500; i++ {
		w := pick(r, []string{"forgejo.romaine.life/ordos/cluster", "@v1", " ", "'", "\"", ",", "/x", "\n", "go-mod-path: sub\n", "a"}, 6)
		c.emit("names", names(w, "forgejo.romaine.life/ordos/cluster"), w)
		m := goModPath.FindStringSubmatch(w)
		c.emit("go_mod_path", m, w)
	}

	// Topics, checks, late.
	topics := []string{"ci-go", "ci-release", "ci-tofu", "app", "release-module", "nas", "applier-avatars.home", "applier-x",
		"ci-cluster-service", "ci-web-app", "no-take-up", "ci-docs"}
	for i := 0; i < 800; i++ {
		var ts []string
		for k := r.IntN(5); k > 0; k-- {
			ts = append(ts, topics[r.IntN(len(topics))])
		}
		e := readTopics(ts)
		c.emit("read_topics", map[string]any{"suites": e.Suites, "topics": e.Topics, "nas": e.NAS, "applier": e.Applier,
			"job": e.deliveryJob(), "pushes": e.pushes(), "publisher": e.publisher()}, ts)
	}
	for _, name := range []string{"Suite go / test", "Suite release / deliver", "Suite tofu / apply", "Suite docs / x", "other"} {
		for _, state := range []string{records.CheckSkipped, records.CheckPassed} {
			check := records.Check{Name: name, State: state}
			c.emit("main_only", MainOnly(check), check)
		}
	}
	for _, u := range []int64{-1, 0, 1, 100, 200, 199, 1000} {
		c.emit("late_after", LateAfter(u), u)
	}

	// GitHub's side.
	for i := 0; i < 1000; i++ {
		s := pick(r, []string{"a", "b", "0", "f", "-", "/", ".", ".lock", "..", "@{", "//", "~", " ", "x", "9", "é"}, 12)
		c.emit("check_sha", errText(func() error { _, err := checkSHA(s); return err }()), s)
		c.emit("check_branch", errText(checkBranch(s)), s)
		c.emit("truncate", truncate(s, 5), s)
		pat := pick(r, []string{"*", "**", "**/", "?", "a", "/", ".", "b", "(", "["}, 6)
		name := pick(r, []string{"a", "/", "b", ".", "x/y", "(", "["}, 6)
		c.emit("glob_match", globMatch(pat, name), pat, name)
	}
	for i := 0; i < 400; i++ {
		args := []string{pick(r, []string{"owner/repo", "#", "12", "https://github.com/o/r/pull/3", "https://" + forgejo.Host + "/o/r/pulls/9",
			"github.com/", "x", "/", "o/r#5", "0", "-1"}, 3), pick(r, []string{"7", "x", "", "#2"}, 1)}
		args = args[:1+r.IntN(2)]
		ref, used, err := ParseRef(args)
		c.emit("parse_ref", map[string]any{"ref": ref, "used": used, "err": errText(err)}, args)
		lt, lused, lerr := ParseLogTarget(args)
		c.emit("parse_log_target", map[string]any{"t": lt, "used": lused, "err": errText(lerr)}, args)
		txt := pick(r, []string{"https://openproject.home.romaine.life/wp/ATT-134", "ATT-1", " ", "wp/", "x", "\n", "HOMECFG-9"}, 5)
		c.emit("ticket_ids", ticketIDs(txt), txt)
	}
	wizBodies := []string{"<img alt=\"High\" /> **`Storage account public`** on resource `azurerm_storage.x` Rule ID: abc-1 <!-- WizRule-IaC-abc-123 -->",
		"&ensp;SAST Finding\n**SQL &amp; injection** (CWE-89)\n", "&ensp;Data Finding  \n**Secret in code**", "plain first line\nsecond",
		"<b>bold</b> stuff", "**`a&lt;b`**", "Rule ID:   xyz", "alt=\"informational\""}
	for i := 0; i < 600; i++ {
		body := pick(r, wizBodies, 3)
		line := r.IntN(50)
		cm := reviewComment{ID: int64(i), Body: body, Path: "main.tf", Line: &line}
		if r.IntN(3) == 0 {
			cm.Line = nil
		}
		w := parseWiz(cm)
		c.emit("parse_wiz", map[string]any{"severity": w.severity, "rule": w.rule, "resource": w.resource, "path": w.path,
			"line": w.line, "rule_id": w.ruleID}, cm)
	}
	planBodies := []string{"<!-- terraform-plan-report:infra --> **Terraform plan** `infra`\n+ add\n~ change\n- del\n(https://backstage.x/1)\n",
		"<!-- terraform-plan-report:infra --> No changes.\n", "Plan: 2 to add, 0 to change", "chatter",
		"<!-- terraform-plan-report:app --> **Terraform plan** `app`\n@@ hunk @@\n# note\n! warn\n"}
	for i := 0; i < 300; i++ {
		var conv []issueComment
		for k := r.IntN(4); k > 0; k-- {
			conv = append(conv, issueComment{Body: planBodies[r.IntN(len(planBodies))]})
		}
		var out strings.Builder
		always := r.IntN(2) == 0
		link := printPlans(&out, conv, always)
		c.emit("print_plans", map[string]any{"out": out.String(), "link": link}, conv, always)
	}
	for i := 0; i < 600; i++ {
		var pr githubPR
		pr.State = []string{"OPEN", "MERGED", "CLOSED"}[r.IntN(3)]
		pr.IsDraft = r.IntN(4) == 0
		pr.ReviewDecision = []string{"", "APPROVED", "CHANGES_REQUESTED", "REVIEW_REQUIRED"}[r.IntN(4)]
		if r.IntN(2) == 0 {
			pr.AutoMergeRequest = map[string]any{}
		}
		pr.MergedAt = cmpStamps[r.IntN(len(cmpStamps))]
		for k := r.IntN(3); k > 0; k-- {
			pr.Reviews = append(pr.Reviews, struct {
				Author user
				State  string
			}{Author: user{Login: []string{"ann", "bob"}[r.IntN(2)]}, State: []string{"APPROVED", "CHANGES_REQUESTED", "COMMENTED"}[r.IntN(3)]})
		}
		for k := r.IntN(3); k > 0; k-- {
			pr.ReviewRequests = append(pr.ReviewRequests, struct{ Login, Slug, Name string }{Slug: []string{"", "stellarus-dev/stlr-persona-lead", "@team"}[r.IntN(3)], Login: "x"})
		}
		owed := []string{}
		if r.IntN(2) == 0 {
			owed = append(owed, "platform")
		}
		gate := []string{"", "PASS", "FAIL", "?"}[r.IntN(4)]
		p, f, o, cf, ch := r.IntN(2), r.IntN(2), r.IntN(2), r.IntN(2), r.IntN(3)
		s, d := githubState(pr, p, f, o, gate, cf, ch, owed)
		c.emit("github_state", []string{s, d}, pr, p, f, o, gate, cf, ch, owed)
		c.emit("reviews_line", reviewsLine(pr.ReviewDecision, owed), pr.ReviewDecision, owed)
	}

	// Apply's runs.
	for i := 0; i < 600; i++ {
		var runs []workflowRun
		for k := r.IntN(4); k > 0; k-- {
			runs = append(runs, workflowRun{ID: int64(r.IntN(9)), WorkflowID: int64(r.IntN(3)), HTMLURL: "u",
				Status: []string{"completed", "in_progress", "queued"}[r.IntN(3)], Conclusion: []string{"success", "failure", ""}[r.IntN(3)],
				RunStarted: cmpStamps[r.IntN(len(cmpStamps))], Updated: cmpStamps[r.IntN(len(cmpStamps))]})
		}
		flows := map[int64]bool{1: true, 2: r.IntN(2) == 0}
		run := applyRun(runs, flows)
		c.emit("apply_run", run, runs, flows[2])
		st := stageOf("abc", run)
		c.emit("stage_of", map[string]any{"merge": st.merge, "release": st.release, "started": st.releaseStarted,
			"released": st.released, "run": st.releaseRun}, runs, flows[2])
	}

	// The PCs' words.
	logLinesPC := []string{"2026-12-05T10:00:00.5Z nelsonpc: Upgraded tool at from v1 to v1.2.3", "upstairspc: Installed tool at v1.2.4",
		"nelsonpc: up to date", "treadmill: checked out and not reachable", "nelsonpc wake aa:bb: SSH exit 1", "nelsonpc: error: disk full",
		"upstairspc: not reachable", "nelsonpc: romaine-life/at v1.2.3: ok", "upstairspc: romaine-life/AT v1.2.3: failed: busy",
		"treadmill: step name=\"app at\" outcome=\"v1.2.2 -> v1.2.3\"", "nelsonpc: step name=\"app at\" outcome=\"v1.2.3, unchanged\"",
		"nelsonpc wake aa:bb", "upstairspc: still not reachable", "random", "nelsonpc:   ", "upstairspc: romaine-life/at v9: failed:  "}
	for i := 0; i < 800; i++ {
		var lines []string
		for k := r.IntN(6); k > 0; k-- {
			lines = append(lines, logLinesPC[r.IntN(len(logLinesPC))])
		}
		words := deliveryWords(strings.Join(lines, "\n"), []string{"nelsonpc", "upstairspc", "treadmill"}, "at", "romaine-life/at")
		out := map[string]any{}
		for pc, w := range words {
			out[pc] = map[string]any{"version": w.version, "up_to_date": w.upToDate, "away": w.away, "failed": w.failed,
				"lines": w.lines, "answered": w.answered, "answer_tag": w.answerTag, "refused": w.refused}
		}
		c.emit("delivery_words", out, strings.Join(lines, "\n"))
	}
	for _, m := range [][]string{{"at-update", "pc", "upgraded", "tool", "at", "v2", ""}, {"at-update", "pc", "installed", "tool", "at v3", "", ""},
		{"at-update", "pc", ReportFailed, "machine", "", "", "tool at: refused"}, {"homesvc", "pc", "upgraded", "tool", "at", "v2", ""},
		{"at-update", "", "upgraded", "tool", "at", "v2", ""}, {"at-update", "pc", "upgraded", "tool", "other", "v2", ""}} {
		rep, ok := PCReportOf(m[0], m[1], m[2], m[3], m[4], m[5], m[6], 77, "at")
		c.emit("pc_report_of", map[string]any{"report": rep, "ok": ok}, m)
	}

	// Commits that hold a merge.
	for i := 0; i < 500; i++ {
		var commits []forgejo.Commit
		for k := r.IntN(6); k > 0; k-- {
			cm := forgejo.Commit{SHA: fmt.Sprint("c", k)}
			for p := r.IntN(3); p > 0; p-- {
				cm.Parents = append(cm.Parents, forgejo.Commit{SHA: []string{"m", "c1", "c2", "c3", "x"}[r.IntN(5)]})
			}
			commits = append(commits, cm)
		}
		c.emit("holders", holders(commits, "m"), commits)
	}

	counts := make([]string, 0, len(c.count))
	for fn, n := range c.count {
		counts = append(counts, fmt.Sprintf("%s %d", fn, n))
	}
	slices.Sort(counts)
	t.Logf("recorded %d functions:\n%s", len(c.count), strings.Join(counts, "\n"))
}
