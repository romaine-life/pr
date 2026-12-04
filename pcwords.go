package pr

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// onPCs reads each home PC's word of installing t's release, records each PC's result, and
// says whether every PC has installed it or is checked out. A PC that failed holds the
// delivery, and problem tells of it: Release complete is said only once every targeted PC
// has the release (AGT-84: said while at-update had refused chrome-tab v0.1.0 on every
// PC). A PC's word is its at-update's on the activity topic, or the release run's: the
// delivery job's lines for it, which say it took the release as soon as it does, and, once
// the job ends, whether at-update ran there to the end. Only the job's latest attempt
// counts: a failure heard before it began is of an earlier one (AGT-89).
func (l Look) onPCs(n records.Note, t *records.Target) (done bool, problem string, err error) {
	pcs, away, err := l.pcs(t.Repo, t.Tag, t.Tool)
	if err != nil {
		return false, "", err
	}
	var reports []PCReport
	if l.PCReports != nil {
		// A release is made after its merge, so nothing before the merge installed it.
		if reports, err = l.PCReports(t.Tool, n.Merged); err != nil {
			return false, "", err
		}
	}
	t.PCs = nil
	for _, pc := range pcs {
		r := records.PCResult{Name: pc, Away: slices.Contains(away, pc)}
		for _, rep := range reports {
			if rep.PC != pc {
				continue
			}
			switch {
			case rep.Version != "" && atLeast(rep.Version, t.Tag):
				r = records.PCResult{Name: pc, Version: rep.Version, At: rep.At}
			case rep.Version != "":
				r.Runs = rep.Version
			case rep.At >= t.Since-installedSkew:
				// A failure before the release was published is of an older one.
				r = records.PCResult{Name: pc, Runs: r.Runs, Away: r.Away, Failed: rep.Failed, At: rep.At}
			}
		}
		t.PCs = append(t.PCs, r)
	}
	var run *deliveryRun
	if t.Delivers && slices.ContainsFunc(t.PCs, func(r records.PCResult) bool { return r.Version == "" }) {
		if run, err = l.deliveryRun(t); err != nil {
			return false, "", err
		}
	}
	if run != nil && run.held {
		// A landing's batch holds its delivery and has no run to read yet: each PC not heard
		// from is waited for, not failed and not delivered.
		run = nil
	}
	if run != nil {
		for i, r := range t.PCs {
			if r.Version == "" && r.Failed != "" && r.At < run.since {
				// A failure from before the delivery's latest attempt began is of an earlier
				// one: that attempt says what the PC did (AGT-89: at-home-tools v1.0.592's
				// first attempt's refusal, told as Install failed again while its rerun
				// installed it on all four PCs).
				t.PCs[i].Failed, t.PCs[i].At = "", 0
			}
		}
		words := deliveryWords(l.deliveryLog(run.repo, run.job.ID), pcs, t.Tool, t.Repo)
		// What ran at-update on the PCs, as a PC's failure names it.
		runs, delivery := "the release run's", "the release run's delivery"
		if run.batch != "" {
			runs, delivery = run.batch+"'s batch run's", run.batch+"'s batch delivery"
		}
		for i, r := range t.PCs {
			if r.Version != "" {
				continue
			}
			w := words[r.Name]
			switch {
			case w.version != "" && atLeast(w.version, t.Tag):
				t.PCs[i] = records.PCResult{Name: r.Name, Version: w.version}
			case w.answered && w.refused == "" && atLeast(w.answerTag, t.Tag):
				// Its at-update's answer for this release, in a request naming several (a
				// landing's batch): ok, whatever another release in the request did there.
				t.PCs[i] = records.PCResult{Name: r.Name, Version: w.answerTag}
			case !run.ended:
				// Its run there is still going, or yet to start.
			case w.away:
				t.PCs[i].Away, t.PCs[i].Failed = true, ""
			case w.refused != "":
				// This release's own failure there, not another's that failed the PC's run.
				t.PCs[i].Failed = w.refused
			case w.failed != "":
				t.PCs[i].Failed = w.failed
			case r.Away && len(w.lines) == 0:
				// Checked out and not reached: it takes the release at its next run.
			case w.upToDate, run.passed, run.job.Status == "failure" && len(w.lines) > 0:
				// at-update ran there to the end: the job prints a PC's own failure, its
				// exit or not reaching it, after every PC's output, and a job that passed
				// passed on every PC (pipeline-templates' suites/release/deliver.mjs). What
				// surrounds a PC's result, such as an older release removed, is not its
				// result (AGT-81: "failed: Removed tool ozzy-mari-extravaganza v0.1.32").
				t.PCs[i] = records.PCResult{Name: r.Name, Version: t.Tag}
			case r.Failed != "":
			case run.job.Status == "cancelled":
				t.PCs[i].Failed = delivery + " was cancelled before this PC's " + t.Installer() + " answered"
			default:
				t.PCs[i].Failed = runs + " " + t.Installer() + " failed without saying why on this PC"
			}
		}
	}
	settled, failed := true, false
	for _, r := range t.PCs {
		settled = settled && (r.Version != "" || r.Failed != "" || r.Away)
		// A PC checked out takes the release at its next catch-up, so it holds nothing.
		failed = failed || r.Failed != "" && !r.Away
	}
	if !settled {
		return false, "", nil
	}
	if failed {
		return false, installFailed(n, *t, run), nil
	}
	if l.PCReports != nil && slices.ContainsFunc(t.PCs, func(r records.PCResult) bool { return r.Version == "" && r.Runs == "" }) {
		// A PC checked out is named with the release it runs, which it installed before the
		// merge: read once, from as far back as the topic keeps.
		all, err := l.PCReports(t.Tool, 0)
		if err != nil {
			return false, "", err
		}
		for i, r := range t.PCs {
			if r.Version != "" || r.Runs != "" {
				continue
			}
			for _, rep := range all { // oldest first, so the last is what it runs
				if rep.PC == r.Name && rep.Version != "" {
					t.PCs[i].Runs = rep.Version
				}
			}
		}
	}
	return true, "", nil
}

// installFailed is what the session hears of PCs that didn't take t's release: each with
// why, and the run whose delivery job said so: the release run's own, or its landing's
// batch run in pipeline-templates, which delivered every app of the landing. The delivery
// waits on for the release on each: the job run again, or the PC's next at-update run.
func installFailed(n records.Note, t records.Target, run *deliveryRun) string {
	x := records.NewNotice("Install failed", n.Title, n.URL).
		Row("release", path.Base(t.Repo)+" "+records.Link(t.Tag, t.ReleaseURL))
	// Each PC that didn't take it, by name; why, in at-update's words, is the Claude rows'
	// (SO-12).
	var why [][2]string
	for _, r := range t.PCs {
		if r.Failed != "" && !r.Away {
			x.Row(r.Name, "didn't take it")
			why = append(why, r.Failure()...)
		}
	}
	page, again := "", "for a fault outside the release, such as a PC that was off"
	if run != nil {
		page = runPage(run.repo, run.number)
		name := records.Link(fmt.Sprintf("run %d", run.number), page) + ", job " + run.job.Name
		if run.batch != "" {
			name = path.Base(suitesRepo) + " " + name + ", " + run.batch + "'s batch"
			again += "; it asks each PC for every release of the batch again"
		}
		x.Row("run", name)
	}
	x.Text("waiting for", t.Tool+" "+t.Tag+" or later on each PC above")
	for _, w := range why {
		x.Claude(w[0], w[1])
	}
	if page != "" {
		x.Claude("log", records.Code("pull-request logs "+page+" --job "+run.job.Name)).
			Claude("rerun", records.Code("pull-request rerun "+page+" --job "+run.job.Name)+", "+again)
	}
	return x.Claude("fix", "a new PR, for a fault in the release, such as its at-app.json").String()
}

// toolOf is what at-update installs repo's release at tag as, where this PC hasn't
// installed it: the app its manifest names after the repo, else its only app, else the
// repo's name.
func (l Look) toolOf(repo, tag string) string {
	name := path.Base(repo)
	data, err := l.Forge.File(repo, tag, manifestFile)
	if err != nil {
		return name
	}
	var m struct {
		Apps map[string]json.RawMessage `json:"apps"`
	}
	if json.Unmarshal(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}), &m) != nil {
		return name
	}
	if _, ok := m.Apps[name]; ok || len(m.Apps) != 1 {
		return name
	}
	for app := range m.Apps {
		name = app
	}
	return name
}

// deliveryRun is the run that delivers a release to the PCs: its repo and number, its
// delivery job, whether that job has ended and passed, and since, when the job's latest
// attempt began. A rerun of the job, or of its run, is a new attempt of the same job, whose
// log is the one Forgejo answers for it. For a release a landing's batch delivers, batch is
// the landing, and held says the batch has no run to read yet: the PCs are waited for.
type deliveryRun struct {
	repo          string
	number        int
	job           forgejo.Job
	ended, passed bool
	since         int64
	batch         string
	held          bool
}

// A landing's batch (MQ-11): a library change that lands releases every app using it, and
// merge-queue holds each app release's delivery with its `merge-queue / delivery` status on
// the app's commit (merge-queue's batch.go): pending "delivered with <landing>'s batch",
// linking the landing's PR, while the release runs end at their complete drafts and skip
// their deliver jobs (pipeline-templates' release/batch.mjs); then pending "delivering with
// <landing>'s batch", linking the one run of pipeline-templates' .forgejo/workflows/deliver.yml
// that publishes every draft and asks each PC for them all in one request (release/deliver.mjs
// batch); then success or failure, linking that run, once it ends. A release whose commit
// carries none is delivered by its own run, as before.
const batchContext = "merge-queue / delivery"

var (
	// batchRunPage is a batch run's page, as the status links it.
	batchRunPage = regexp.MustCompile(`/` + regexp.QuoteMeta(suitesRepo) + `/actions/runs/(\d+)(/|$)`)
	// batchNamed is the landing a status's description names, by merge-queue's ID for it
	// (<owner/repo>#<PR>, or <owner/repo>@<commit>): "delivered with o/lib#7's batch",
	// "delivering with …", "o/lib#7's batch delivery ended failure; …", "not delivered:
	// o/lib#7's batch didn't start (…); …".
	batchNamed = regexp.MustCompile(`(\S+)'s batch\b`)
	// answerLine is a PC's at-update's answer for each release of a request naming several:
	// "<owner/repo> <tag>: ok" or "<owner/repo> <tag>: failed: <why>" (at-update's task.Print).
	answerLine = regexp.MustCompile(`^([\w.-]+/[\w.-]+) (\S+): (ok|failed: (.*))$`)
)

// batchStatus is merge-queue's delivery status among a commit's statuses, nil for none.
func batchStatus(statuses []forgejo.Status) *forgejo.Status {
	for i := range statuses {
		if statuses[i].Context == batchContext {
			return &statuses[i]
		}
	}
	return nil
}

// batchRun is the number of the batch run a delivery status links, 0 while it links none.
func batchRun(s forgejo.Status) int {
	m := batchRunPage.FindStringSubmatch(s.TargetURL)
	if m == nil {
		return 0
	}
	number, _ := strconv.Atoi(m[1])
	return number
}

// landing is the landing whose batch a delivery status names, "a landing" where its words
// name none.
func landing(s forgejo.Status) string {
	if m := batchNamed.FindStringSubmatch(s.Description); m != nil {
		return m[1]
	}
	return "a landing"
}

// batchLink is a landing's batch as a notice names it, linked to what its status links: the
// batch run, or the landing's PR.
func batchLink(s forgejo.Status) string {
	text := landing(s) + "'s batch"
	if s.TargetURL == "" {
		return text
	}
	return records.Link(text, s.TargetURL)
}

// notBegun is the start of an attempt not begun: every failure heard so far is of an
// earlier attempt.
const notBegun = math.MaxInt64

// deliveryRun is the release run of t's release: the newest run on the commit its tag
// names whose delivery job ran or is to run, nil while there is none. The runs are read
// from Forgejo's runs list as well as the commit's statuses, as a dispatched run leaves no
// status (releaserun.go), and a delivery job cancelled before it ran, because a newer run
// replaced its run, delivered nothing: phone run 52's, read as every PC failing "without
// saying why" while run 53 at the same commit upgraded all four to v0.1.8 (AGT-81).
func (l Look) deliveryRun(t *records.Target) (*deliveryRun, error) {
	tags, err := l.Forge.Tags(t.Repo)
	if err != nil {
		return nil, err
	}
	sha := ""
	for _, tag := range tags {
		if tag.Name == t.Tag {
			sha = tag.Commit.SHA
		}
	}
	if sha == "" {
		return nil, nil
	}
	statuses, err := l.Forge.Statuses(t.Repo, sha)
	if err != nil {
		return nil, err
	}
	runs, err := l.commitRuns(t.Repo, sha, statuses)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if run.ID == 0 {
			continue
		}
		jobs, err := l.Forge.Jobs(t.Repo, run.ID)
		if err != nil {
			return nil, err
		}
		job, ok := deliveryJob(t, jobs)
		if !ok || job.Status == "cancelled" && job.TaskID == 0 {
			continue
		}
		over := job.Status == "success" || job.Status == "failure" || job.Status == "cancelled"
		since, err := l.attemptStart(t.Repo, job, over)
		if err != nil {
			return nil, err
		}
		return &deliveryRun{repo: t.Repo, number: run.Index, job: job, ended: over, passed: job.Status == "success", since: since}, nil
	}
	if s := batchStatus(statuses); s != nil {
		return l.batchDelivery(*s)
	}
	return nil, nil
}

// batchDelivery is the run of the landing's batch that delivers a release whose own run
// skipped its deliver job, as its merge-queue delivery status says: held while the status
// links no batch run, or the run's deliver job is yet to be listed; that job, followed as a
// release run's own, once it is. A status that ended with no job to read ends it as it says;
// one that ended linking no batch run delivered nothing here (the release delivers itself).
func (l Look) batchDelivery(s forgejo.Status) (*deliveryRun, error) {
	held := &deliveryRun{repo: suitesRepo, batch: landing(s), held: true}
	number := batchRun(s)
	if number == 0 {
		if s.Status != "pending" {
			return nil, nil
		}
		return held, nil
	}
	held.number = number
	run, err := l.Forge.Run(suitesRepo, number)
	if err != nil {
		return nil, err
	}
	var job forgejo.Job
	found := false
	if run.ID != 0 {
		jobs, err := l.Forge.Jobs(suitesRepo, run.ID)
		if err != nil {
			return nil, err
		}
		job, found = deliveryJob(&records.Target{Job: records.JobDeliver}, jobs)
	}
	if !found {
		if s.Status == "pending" {
			return held, nil
		}
		return &deliveryRun{repo: suitesRepo, number: number, batch: held.batch, job: forgejo.Job{Name: records.JobDeliver, Status: s.Status},
			ended: true, passed: s.Status == "success"}, nil
	}
	over := job.Status == "success" || job.Status == "failure" || job.Status == "cancelled"
	since, err := l.attemptStart(suitesRepo, job, over)
	if err != nil {
		return nil, err
	}
	return &deliveryRun{repo: suitesRepo, number: number, batch: held.batch, job: job, ended: over, passed: job.Status == "success", since: since}, nil
}

// attemptStart is when job's latest attempt began, as its first step's start: Forgejo
// answers a job's steps from its latest attempt, and a rerun clears them until a runner
// takes it, so a job that is yet to run or has no step started has not begun (notBegun).
// An ended job with no step known (its run cancelled) is taken as begun before anything
// was heard.
func (l Look) attemptStart(repo string, job forgejo.Job, over bool) (int64, error) {
	if job.Status == "waiting" || job.Status == "blocked" {
		return notBegun, nil
	}
	full, err := l.Forge.Job(repo, job.ID)
	if err != nil {
		return 0, err
	}
	var since int64
	for _, s := range full.Steps {
		if at, ok := forgejoTime(s.Started); ok && (since == 0 || at.Unix() < since) {
			since = at.Unix()
		}
	}
	if since == 0 && !over {
		return notBegun, nil
	}
	return since, nil
}

// deliveryLog is a delivery job's log, "" where it can't be read or hasn't begun.
func (l Look) deliveryLog(repo string, job int64) string {
	raw, err := l.Forge.JobLog(repo, job, 0)
	if err != nil {
		return ""
	}
	return string(raw)
}

// pcWord is what a delivery job's log says of one PC: the release of the tool its
// at-update says it took (an upgrade, an install, or its step's outcome, unchanged or not),
// its "up to date", the job's own word of not reaching it (failed, or away where it is
// checked out), and every line printed for it. Asked for several releases in one request
// (a landing's batch), its at-update ends with an answer for each: answered says it named
// the repo's release, at answerTag, ok, or refused, why it failed there.
type pcWord struct {
	version   string
	upToDate  bool
	away      bool
	failed    string
	lines     []string
	answered  bool
	answerTag string
	refused   string
}

// The lines of a PC's at-update that a delivery job prints (at-update's run/run.go and
// task/follow.go, a change worded by at-home-tools' feed.Event.Sentence): an upgrade, an
// install, and its step's outcome in its progress log.
var (
	upgradedLine = regexp.MustCompile(`^Upgraded tool (\S+) from \S+ to (\S+)`)
	installLine  = regexp.MustCompile(`^Installed tool (\S+) (\S+)`)
	stepLine     = regexp.MustCompile(`\bstep name="app ([^"]+)" outcome="([^"]*)"`)
)

// deliveryWords reads a delivery job's log for each of pcs, whose lines it prefixes with
// the PC's name, and its wake with "<pc> wake <mac>: " (pipeline-templates'
// suites/release/deliver.mjs), for tool, the app repo releases. A batch's job asks each PC
// for every release in one request, and what fails one app there fails the PC's run, so
// the PC's answer for repo's release is its result there, not the run's exit.
func deliveryWords(log string, pcs []string, tool, repo string) map[string]pcWord {
	words := map[string]pcWord{}
	errs := map[string]string{}
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimRight(line, "\r")
		// Forgejo stamps each line with the time it was printed.
		if stamp, rest, ok := strings.Cut(line, " "); ok {
			if _, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
				line = rest
			}
		}
		for _, pc := range pcs {
			text, ok := strings.CutPrefix(line, pc+": ")
			wake := false
			if !ok {
				if rest, isWake := strings.CutPrefix(line, pc+" wake "); isWake {
					_, text, ok = strings.Cut(rest, ": ")
					wake = true
				}
			}
			if text = strings.TrimSpace(text); !ok || text == "" {
				continue
			}
			w := words[pc]
			w.lines = append(w.lines, text)
			switch {
			case strings.HasPrefix(text, "checked out and not reachable"):
				w.away = true
			case gaveUp(text), wake && strings.HasPrefix(text, "SSH exit "):
				w.failed = text
			case text == "up to date":
				w.upToDate = true
			case strings.HasPrefix(text, "error: ") && errs[pc] == "":
				errs[pc] = strings.TrimPrefix(text, "error: ")
			}
			if m := answerLine.FindStringSubmatch(text); m != nil && strings.EqualFold(m[1], repo) {
				w.answered, w.answerTag, w.refused = true, m[2], ""
				if m[3] != "ok" {
					w.refused = cmp.Or(strings.TrimSpace(m[4]), "at-update said it failed, without why")
				}
			}
			if v := tookRelease(text, tool); v != "" {
				w.version = v
			}
			words[pc] = w
		}
	}
	for pc, w := range words {
		// The PC's own error says why, where the job's word is only its exit.
		if strings.HasPrefix(w.failed, "SSH exit ") && errs[pc] != "" {
			w.failed = errs[pc]
			words[pc] = w
		}
	}
	return words
}

// tookRelease is the release of tool a line of a PC's at-update says it took, "" for none.
func tookRelease(text, tool string) string {
	if m := upgradedLine.FindStringSubmatch(text); m != nil && m[1] == tool {
		return m[2]
	}
	if m := installLine.FindStringSubmatch(text); m != nil && m[1] == tool {
		return m[2]
	}
	if m := stepLine.FindStringSubmatch(text); m != nil && m[1] == tool {
		if _, to, ok := strings.Cut(m[2], " -> "); ok {
			return to
		}
		if tag, ok := strings.CutSuffix(m[2], ", unchanged"); ok {
			return tag
		}
	}
	return ""
}

// gaveUp says a line the release run's delivery job printed for a PC is its own word of
// not running the installer to the end there (pipeline-templates' release suite): the PC
// wasn't reachable, or its SSH session exited non-zero.
func gaveUp(line string) bool {
	return strings.HasPrefix(line, "SSH exit ") || strings.HasPrefix(line, "not reachable") || strings.HasPrefix(line, "still not reachable")
}
