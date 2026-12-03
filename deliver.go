package pr

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/cluster"
	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
	"golang.org/x/mod/semver"
)

// A merged PR is delivered when every repo it has to reach has a published release
// carrying it and, where at-update installs that repo here, has installed it: its own
// repo's release that holds the merge commit, then each repo whose dependency bump
// names a module released on the way, bumped to it and released (AHT-69), and then run
// by every Argo CD app on the home cluster built from it (AGENT-234), and applied by
// whatever applies it where it runs, as its topics on Forgejo say: homesvc on the NAS for
// the nas topic (AHT-177), or another service by its activity source, applier-avatars.home
// for avatar-pack's avatars/home (AVATARS-6). A repo whose
// merge runs all pass without releasing it, and with no release to start, doesn't
// release: it is reached when they pass (AHT-71), as is one whose release run passes
// without releasing it (AGT-20). Whatever an
// agent used to start by hand, strip-owner starts: a release workflow that only runs
// when dispatched, and the dependency bump of each downstream repo off pipeline-templates'
// suites. Both are safe to start twice: a release workflow reuses a tag already at its
// branch's head, and a bump with nothing to bump changes nothing. A downstream repo on the
// suites gets its bump from merge-queue, which writes it onto its main once the release it
// takes is tagged (MQ-8), so strip-owner starts nothing for it and waits for its main.

// Forge is what following a delivery reads and starts on Forgejo.
type Forge interface {
	Releases(repo string) ([]forgejo.Release, error)
	Tags(repo string) ([]forgejo.Tag, error)
	Contains(repo, ref, sha string) (bool, error)
	After(repo, ref, sha string) ([]forgejo.Commit, error)
	File(repo, ref, path string) ([]byte, error)
	ReleaseFile(repo, tag, name string) ([]byte, error)
	// Repos is an owner's repos that aren't archived, each with its topics.
	Repos(owner string) ([]forgejo.Repo, error)
	// Topics is a repo's topics; ErrNotFound when Forgejo has no such repo.
	Topics(repo string) ([]string, error)
	DefaultBranch(repo string) (string, error)
	Dispatch(repo, workflow, ref string) error
	Runs(repo, workflow string, since time.Time) ([]forgejo.WorkflowRun, error)
	Run(repo string, index int) (forgejo.Run, error)
	// CommitRuns is every run on a commit, newest first, a dispatched one included.
	CommitRuns(repo, sha string) ([]forgejo.Run, error)
	Jobs(repo string, runID int64) ([]forgejo.Job, error)
	// Job is one job with its latest attempt's steps.
	Job(repo string, id int64) (*forgejo.Job, error)
	JobLog(repo string, id, offset int64) ([]byte, error)
	Rerun(repo string, id int64) error
	Cancel(repo string, id int64) error
	Workflows(repo, ref string) ([]string, error)
	PRByHead(repo, head string) (*forgejo.PR, error)
	PR(repo string, n int) (*forgejo.PR, error)
	// Comments is a PR's conversation comments, oldest first.
	Comments(repo string, n int) ([]forgejo.Comment, error)
	Statuses(repo, sha string) ([]forgejo.Status, error)
	BlocksOutdated(repo, branch string) (bool, error)
	Behind(repo, base, head string) (int, error)
	UpdateBranch(repo string, n int) error
}

// Upstream is what following a delivery reads on GitHub, where a module a Forgejo repo
// takes up can live (agent-tools, which at-home-tools builds).
type Upstream interface {
	File(repo, ref, path string) ([]byte, error)
	Contains(repo, ref, sha string) (bool, error)
	// Body is a PR's description.
	Body(repo string, number int) (string, error)
}

// Install is an app at-update installs here from a repo, and its installed tag.
type Install struct {
	Tool string `json:"tool"`
	Repo string `json:"repo"`
	Tag  string `json:"tag"`
}

// Look is what one look at a delivery needs.
type Look struct {
	Forge Forge
	// Installed lists what at-update installed here, by repo; none where it doesn't run.
	Installed func() (map[string]Install, error)
	Usual     func(repo, stage string) int64
	Now       func() time.Time
	// Cluster is every Argo CD app on the home cluster, or why strip-owner can't say; nil
	// where there is no cluster to wait for.
	Cluster func() ([]cluster.App, error)
	// Reports is an applier's reports, by its activity source, of applying repo since a
	// moment (Unix seconds), oldest first, or why strip-owner can't read them; nil where
	// there is no applier to wait for (AHT-177, AVATARS-6).
	Reports func(source, repo string, since int64) ([]ApplyReport, error)
	// GitHub reads a GitHub PR's own repo, for AdvanceGitHub.
	GitHub Upstream
	// PCReports is at-update's word of an app from every home PC since a moment (Unix
	// seconds, 0 for as far back as is kept), oldest first, which the install step waits
	// on (pcs.go); nil where only this PC's install is waited for.
	PCReports func(tool string, since int64) ([]PCReport, error)
}

// Workflows strip-owner starts.
const (
	releaseWorkflow = "release.yml"
	bumpWorkflow    = "dispatch.yml"
	workflowDir     = ".forgejo/workflows/"
	// A repo on pipeline-templates' suites (PIPT-12) keeps no workflows of its own: its
	// ci-<suite> topics name its suites, and Forgejo runs them from there as
	// <suite>/<file>. It takes up the modules its go.mod requires by merge-queue's bump on
	// its main (MQ-8), which strip-owner starts nothing for.
	suitesRepo = "romaine-life/pipeline-templates"
	// oldSuiteBump is the Go suite's take-up workflow, which strip-owner started before
	// merge-queue wrote the bumps: a target still recorded as following one is waited for
	// on its main like any other on the suites.
	oldSuiteBump = "go/dependencies.yml"
	// defaultSuitePush is the default suite's run on a push, which holds the home PCs'
	// home-sync run for a repo with the home-sync-push topic (PIPT-85).
	defaultSuitePush = "default/ci.yml"
)

// Topics a repo carries on Forgejo that strip-owner reads (PIPT-78): the repo's own
// state, which the repos' list sets, never the list itself.
const (
	// suiteTopic prefixes a suite the repo is on: ci-go is the go suite.
	suiteTopic = "ci-"
	// nasTopic says homesvc on the NAS pulls the repo's main and applies it (AHT-177).
	nasTopic = "nas"
	// applierTopic prefixes another service that applies the repo and reports so, by
	// its activity source with the slash a dot, as topics can't hold one:
	// applier-avatars.home is avatars/home (AVATARS-6).
	applierTopic = "applier-"
)

// repoTopics is what a repo's topics say: its suites, its other topics, and what applies
// it where it runs.
type repoTopics struct {
	Suites  []string
	Topics  []string
	NAS     bool
	Applier string
}

// readTopics sorts a repo's topics into what they say.
func readTopics(topics []string) repoTopics {
	var e repoTopics
	for _, t := range topics {
		if suite, ok := strings.CutPrefix(t, suiteTopic); ok {
			e.Suites = append(e.Suites, suite)
			continue
		}
		e.Topics = append(e.Topics, t)
		if t == nasTopic {
			e.NAS = true
		} else if source, ok := strings.CutPrefix(t, applierTopic); ok {
			if service, where, ok := strings.Cut(source, "."); ok && e.Applier == "" {
				e.Applier = service + "/" + where
			}
		}
	}
	return e
}

// deliveryJob is the job of the repo's release run that delivers it to the home PCs, ""
// where the run delivers to none: on the release suite, which a module's release doesn't
// run, the app topic's deliver, defined in the suite itself, where each PC's at-update
// installs it (pipeline-templates' suites/topics.mjs and suites/release/plan.mjs, AHT-231).
func (e repoTopics) deliveryJob() string {
	if !slices.Contains(e.Suites, "release") || slices.Contains(e.Topics, "release-module") || !slices.Contains(e.Topics, "app") {
		return ""
	}
	return records.JobDeliver
}

// suites is what repo's topics say, and whether it is on the suites: has a ci- topic.
// A repo Forgejo doesn't have is on none.
func (l Look) suites(repo string) (repoTopics, bool, error) {
	topics, err := l.Forge.Topics(repo)
	if errors.Is(err, forgejo.ErrNotFound) {
		return repoTopics{}, false, nil
	}
	if err != nil {
		return repoTopics{}, false, err
	}
	e := readTopics(topics)
	return e, len(e.Suites) > 0, nil
}

// pushSuites are the suites that run on a push of the default branch: the ones that
// publish, apply or release. The rest check pull requests only.
var pushSuites = []string{"release", "cluster-service", "web-app", "tofu", "docs"}

// pushes says whether any of a repo's suites is one of pushSuites.
func (e repoTopics) pushes() bool {
	for _, suite := range e.Suites {
		if slices.Contains(pushSuites, suite) {
			return true
		}
	}
	return false
}

// MainOnly says a check is a skipped job of one of pushSuites: a PR's own commits skip
// what those suites publish, apply or release, which runs on the merge commit instead.
func MainOnly(c records.Check) bool {
	if c.State != records.CheckSkipped {
		return false
	}
	for _, suite := range pushSuites {
		if strings.HasPrefix(c.Name, "Suite "+suite+" / ") {
			return true
		}
	}
	return false
}

// publisher is the suite workflow that releases a repo on the suites on a push of its
// default branch, "" where none does.
func (e repoTopics) publisher() string {
	for _, suite := range []string{"release", "cluster-service", "web-app"} {
		if slices.Contains(e.Suites, suite) {
			return suite + "/ci.yml"
		}
	}
	return ""
}

// LateAfter is how long past its usual time a step may take before the strip shows it
// late. A run that never ends sends nothing, so only time can tell (AGENT-226).
func LateAfter(usual int64) int64 {
	if usual <= 0 {
		return int64((30 * time.Minute).Seconds())
	}
	return max(3*usual, int64((10 * time.Minute).Seconds()))
}

// Advance takes one look at a merged PR's delivery and moves it on: it records what
// has arrived, starts what nobody else will, and says what, if anything, the session
// has to hear. Times are the steps that finished, for "usual".
func (l Look) Advance(n records.Note, d records.Delivery) (records.Delivery, string, []records.Timing, error) {
	now := l.Now().Unix()
	if len(d.Targets) == 0 {
		d.Targets = []records.Target{{Repo: n.Repo, Since: max(n.Merged, 1)}}
	}
	installed := map[string]Install{}
	if l.Installed != nil {
		var err error
		if installed, err = l.Installed(); err != nil {
			return d, "", nil, err
		}
	}
	var problems []string
	var times []records.Timing
	// finish records a target's step as finished now: in its steps, which the delivered
	// post lists, and, where it took time of ours, in the times "usual" is read from.
	finish := func(t *records.Target, stage string, timed bool) {
		took := int64(0)
		if timed && now > t.Since {
			took = now - t.Since
			times = append(times, records.Timing{Repo: t.Repo, Name: stage, Source: n.Key() + " " + t.Tag, Seconds: took, At: now})
		}
		t.Steps = append(t.Steps, records.StepDone{Stage: stage, At: now, Took: took})
		t.Since = now
	}
	for i := 0; i < len(d.Targets); i++ {
		t := d.Targets[i]
		if t.Done {
			continue
		}
		if none, err := l.noTakeUp(n, d.Targets, t); err != nil {
			return d, "", nil, err
		} else if none {
			d.Targets = slices.Delete(d.Targets, i, i+1)
			i--
			continue
		}
		if !t.Released {
			e, listed, err := l.suites(t.Repo)
			if err != nil {
				return d, "", nil, err
			}
			t.Job = ""
			if listed {
				t.Job = e.deliveryJob()
			}
			t.Delivers = t.Job != ""
			// A downstream repo on the suites takes the module up by merge-queue's bump on
			// its main (MQ-8), which its step's words say; set on each look, so a target
			// kept before the field says it too.
			t.QueueBumps = listed && t.Needs != ""
			problem, err := l.release(n, &t, now)
			if err != nil {
				return d, "", nil, err
			}
			if problem != "" {
				problems = append(problems, records.WithClaude(problem, t.Facts()...))
			}
			if t.Released {
				// A downstream repo off the suites that already carried it took no time of
				// ours. One on the suites waits for merge-queue's bump, which comes after the
				// release that listed it, so its wait to a release is the step's; settled on
				// the look that listed it, it took none. A run that released nothing, or a
				// take-up nothing released, gives no release time.
				_, stage := d.Targets[i].Step()
				finish(&t, stage, (t.Needs == "" || t.Started > 0 || listed && t.Tag != "") && t.Unreleased == "")
			}
		}
		if t.Released && !t.Followed {
			more, err := l.downstream(t, d.Targets, now)
			if err != nil {
				return d, "", nil, err
			}
			d.Targets = append(d.Targets, more...)
			t.Followed = true
		}
		if t.Released && t.Followed && !t.Deployed {
			problem, err := l.deployed(n, &t)
			if err != nil {
				return d, "", nil, err
			}
			if problem != "" {
				problems = append(problems, records.WithClaude(problem, t.Facts()...))
			}
			if t.Deployed && len(t.Apps) > 0 {
				finish(&t, records.StageCluster, true)
			}
		}
		if t.Released && t.Followed && t.Deployed && !t.Applied {
			problem, err := l.onApplier(n, &t)
			if err != nil {
				return d, "", nil, err
			}
			if problem != "" {
				problems = append(problems, records.WithClaude(problem, t.Facts()...))
			}
			if t.Applied && t.Applier != "" {
				finish(&t, records.StageApply, true)
			}
		}
		if t.Released && t.Followed && t.Deployed && t.Applied {
			// A release its run delivers to the PCs is waited for on them whether or not
			// this PC has the app yet: a first release, or one this PC never installed,
			// isn't delivered by publishing it (chrome-tab v0.1.0 and browser-test v0.1.0,
			// told complete while at-update refused them on every PC, AGT-84).
			if in, ok := installed[t.Repo]; (ok || t.Delivers) && t.Tag != "" {
				if t.Tool = in.Tool; t.Tool == "" {
					t.Tool = l.toolOf(t.Repo, t.Tag)
				}
				done := ok && atLeast(in.Tag, t.Tag)
				if l.PCReports != nil || t.Delivers {
					var problem string
					var err error
					if done, problem, err = l.onPCs(n, &t); err != nil {
						return d, "", nil, err
					}
					if problem != "" {
						problems = append(problems, records.WithClaude(problem, t.Facts()...))
					}
				}
				if done {
					finish(&t, records.StageInstall, true)
					t.Done = true
				}
			} else {
				t.Done = true
			}
		}
		d.Targets[i] = t
	}
	d.Done = true
	for i := range d.Targets {
		t := &d.Targets[i]
		t.Late = 0
		if t.Done {
			continue
		}
		d.Done = false
		_, stage := t.Step()
		// A late step is the strip's to show, never a wake: its session could only check
		// on a step strip-owner is already following, and hears of it only if it then
		// fails (AGT-83). Late keeps the limit it passed, not the time so far, so a step
		// that stays late changes nothing on later looks (AHT-71).
		if limit := LateAfter(l.Usual(t.Repo, stage)); now-t.Since > limit {
			t.Late = limit
		}
	}
	if d.Done {
		d.Ticket = l.ticket(n)
		return d, "", times, nil
	}
	// Each problem is a post of its own.
	return d, strings.Join(problems, "\n\n"), times, nil
}

// workPackage is an OpenProject work package's address, as owner-guard has a PR's
// description link it (HOMECFG-46).
var workPackage = regexp.MustCompile(`https://openproject\.home\.romaine\.life/wp/[A-Z][A-Z0-9]*-[0-9]+`)

// ticket is the work package a PR's description links, on Forgejo or GitHub, which the
// delivered post names (ATC-155); "" for a description linking none, or one that can't
// be read, which only leaves it out of the post.
func (l Look) ticket(n records.Note) string {
	t, err := l.Ticket(n)
	if err != nil {
		Log.Warn("work package read failed", "pr", n.Key(), "err", err)
		return ""
	}
	return t
}

// Ticket is the work package a PR's description links, "" for none, or why its
// description couldn't be read: strip-owner closes a work package only once none of the
// PRs in flight links it (AGT-83), so a PR it can't read isn't taken as linking none.
func (l Look) Ticket(n records.Note) (string, error) {
	if n.Commit() {
		// A commit has no description to link one.
		return "", nil
	}
	body, err := "", error(nil)
	switch {
	case n.Host == forgejo.Host && l.Forge != nil:
		var p *forgejo.PR
		if p, err = l.Forge.PR(n.Repo, n.Number); p != nil {
			body = p.Body
		}
	case n.Host == "" && l.GitHub != nil:
		body, err = l.GitHub.Body(n.Repo, n.Number)
	default:
		return "", fmt.Errorf("no sign-in to read %s", n.Key())
	}
	if err != nil {
		return "", err
	}
	return workPackage.FindString(body), nil
}

// release looks for the release that carries the change into t's repo, and starts it
// where nothing else will.
func (l Look) release(n records.Note, t *records.Target, now int64) (string, error) {
	module, version := "", ""
	if t.Needs != "" {
		module, version, _ = strings.Cut(t.Needs, " ")
	}
	releases, err := l.Forge.Releases(t.Repo)
	if err != nil {
		return "", err
	}
	if module == "" {
		found, err := l.holding(t.Repo, n.Merge, n.Merged, releases)
		if err != nil || found != nil {
			if found != nil {
				t.Tag, t.ReleaseURL, t.Released = found.Tag, found.HTMLURL, !found.Draft
				if found.Draft {
					return l.draftRelease(n, *t, *found)
				}
			}
			return "", err
		}
	} else if len(releases) > 0 {
		newest := releases[0]
		carries, err := l.carries(t.Repo, newest.Tag, t.ModPath, module, version)
		if err != nil || carries {
			if carries {
				t.Tag, t.ReleaseURL, t.Released = newest.Tag, newest.HTMLURL, !newest.Draft
				if newest.Draft {
					return l.draftRelease(n, *t, newest)
				}
			}
			return "", err
		}
	}
	branch, err := l.Forge.DefaultBranch(t.Repo)
	if err != nil {
		return "", err
	}
	if t.Run == oldSuiteBump {
		// Started before merge-queue wrote the bumps: its take-up PR, once merged, put the
		// module on main as merge-queue's bump does, and main is what is waited for now.
		t.Started, t.Run, t.Retried, t.Retook, t.Updated = 0, "", "", "", ""
	}
	if t.Started > 0 {
		return l.started(n, t, branch, module, version, now)
	}
	release := n.Release
	if module == "" && release == records.CheckFailed {
		statuses, err := l.mergeStatuses(n.Repo, n.Merge)
		if err != nil {
			return "", err
		}
		// A failed or cancelled run is carried only by a run of its workflow that did its
		// work: a newer run on the merge commit, or a later commit's run that delivered,
		// or, for a workflow that only checks, ran and passed the jobs that failed (carried,
		// SO-4). A run cancelled because a newer one replaced it failed nothing: strip-owner
		// follows the newer one, telling only of its failure (at-home-tools run 3990,
		// replaced by 3999; phone run 52, by 53 at the same commit; AGT-81).
		held, _, failed, err := l.carried(n.Repo, branch, n.Merge, statuses)
		if err != nil {
			return "", err
		}
		switch {
		case held != "":
		case len(failed) > 0:
			return l.releaseFailed(n, *t, branch, failed), nil
		default:
			// Still going, or nothing has replaced a cancelled run yet: still followed, and
			// late once it takes too long.
			return "", nil
		}
		// What holds it stands in for the failed run, as if that had passed now.
		t.Held, t.Since, release = held, now, records.CheckPassed
	}
	// A repo on the suites whose suites run nothing on a push, and that keeps no workflow
	// of its own that does, has nothing to release: its merge is the delivery, and no run
	// will come to say so.
	if module == "" {
		if e, listed, err := l.suites(t.Repo); err != nil {
			return "", err
		} else if listed && !e.pushes() {
			if _, own, err := l.pushWorkflow(t.Repo, branch); err != nil {
				return "", err
			} else if !own {
				// Nothing ran, so the time from the merge to this look is no step's: it
				// counts toward no usual time, and the next step is timed from now.
				t.Released, t.Followed, t.Since = true, true, now
				return "", nil
			}
		}
	}
	start := ""
	switch {
	case module != "":
		_, listed, err := l.suites(t.Repo)
		if err != nil {
			return "", err
		}
		onMain, err := l.carries(t.Repo, branch, t.ModPath, module, version)
		if err != nil {
			return "", err
		}
		if listed {
			// A repo on the suites takes the module up by merge-queue's bump, one commit
			// on its main (MQ-8), or before that by a take-up PR landing there: either way
			// main's go.mod requiring it is the take-up, read on each look, which a push to
			// main brings. It then settles as a take-up off the suites does once merged.
			if onMain {
				return l.tookUp(n, t, branch, "", now)
			}
			return l.bumpRefused(n, *t, branch, module, version)
		}
		start = bumpWorkflow
		if onMain {
			// The bump is in; only its release is missing.
			start = releaseWorkflow
		} else if copied, missing, err := l.copied(module, version); err != nil || !copied {
			if missing != "" {
				return records.NewNotice("Forgejo copy missing", n.Title, n.URL).
					Text("repo", missing+", not on Forgejo").
					Text("version", short(version)).
					Row("waiting for", "a Forgejo copy of "+records.Code(missing)+", which the take-up reads from").
					String(), err
			}
			return "", err
		}
	default:
		handRun, err := l.handRun(t.Repo, branch)
		if err != nil {
			return "", err
		}
		switch {
		case handRun:
			start = releaseWorkflow
		case release == records.CheckPassed:
			// Every run the merge started passed and none released it, and no release
			// waits to be started: the repo doesn't release, so its main CI passing is
			// the delivery. A release someone once made by hand doesn't change that
			// (openbao, AHT-71). Every run, though: a workflow of its own that runs on the
			// push and has no job on the merge commit yet is a run Forgejo holds back,
			// so passing is the suites' alone until it shows (AGT-57).
			if t.Held == "" && n.Merge != "" {
				unseen, err := l.unseenPushRun(t.Repo, branch, n.Merge)
				if err != nil || unseen != "" {
					return "", err
				}
				// What the runs said they delivered, which the delivered post says rather
				// than a bare "passed": an apply, or nothing in the change to deliver (SO-4).
				if t.Delivered, t.DeliveredRun, err = l.mainDelivered(t.Repo, n.Merge); err != nil {
					return "", err
				}
			}
			t.Released, t.Followed = true, true
			return "", nil
		case release == "" && n.Merge != "":
			// Its merge commit got no run in the time one starts. Where a push runs
			// a workflow, the runner dropped it (at-tmux, TMUX-114), and that
			// workflow, started again on the branch, runs as the push would have.
			// Where nothing runs on a push, the merge is the delivery.
			workflow, pushes, err := l.pushWorkflow(t.Repo, branch)
			if err != nil {
				return "", err
			}
			if !pushes {
				// As above: nothing ran, so the wait was no step's.
				t.Released, t.Followed, t.Since = true, true, now
				return "", nil
			}
			start = workflow
		}
	}
	if start == "" {
		return "", nil
	}
	if err := l.Forge.Dispatch(t.Repo, start, branch); err != nil {
		return couldntStart(n, t.Repo, start, err), nil
	}
	t.Started, t.Run = now, start
	return "", nil
}

// draftRelease is what a release still a draft waits on: its run publishing it, or, when
// that run failed, the failure, which no event will move on from. A release workflow makes
// its release a draft and publishes it last, so a failed one leaves the draft for good
// (fzt-picker v0.1.148, whose release run failed when Forgejo stalled on 2026-11-18,
// FORGEJO-56): told nothing, the delivery counted as if releasing.
func (l Look) draftRelease(n records.Note, t records.Target, r forgejo.Release) (string, error) {
	if r.Commit == "" {
		return "", nil
	}
	statuses, err := l.mergeStatuses(t.Repo, r.Commit)
	if err != nil {
		return "", err
	}
	if pending, _, _ := tally(statuses); pending > 0 {
		return "", nil
	}
	// The run publishing it can be one a workflow_dispatch started, which leaves no status
	// on the commit, and a run a newer one replaced is no failure (phone v0.1.8: a draft
	// while run 53 published it, told as "failed run 52", AGT-81).
	runs, err := l.Forge.CommitRuns(t.Repo, r.Commit)
	if err != nil {
		return "", err
	}
	for i := range runs {
		if runs[i].Index == 0 {
			runs[i].Index = pageNumber(runs[i].HTMLURL)
		}
	}
	failed := failedRuns(t.Repo, statuses)
	dead := func(number int) bool {
		return slices.ContainsFunc(failed, func(f failedRun) bool { return f.Number == number && f.Dead })
	}
	for _, run := range runs {
		switch {
		case run.Status == "cancelled" || dead(run.Index):
		case !run.Over():
			return "", nil
		case run.Status == "failure" && !slices.ContainsFunc(failed, func(f failedRun) bool { return f.Number == run.Index }):
			failed = append(failed, failedRun{Number: run.Index, URL: runPage(t.Repo, run.Index)})
		}
	}
	var kept []failedRun
	for _, f := range failed {
		state, err := l.runState(t.Repo, f.Number, runs)
		if err != nil {
			return "", err
		}
		if f.Dead || state.Status != "cancelled" {
			kept = append(kept, f)
		}
	}
	failed = kept
	if len(failed) == 0 {
		return batchUnpublished(n, t, r, statuses), nil
	}
	slices.SortFunc(failed, func(a, b failedRun) int { return a.Number - b.Number })
	x := records.NewNotice("Release unpublished", n.Title, n.URL).
		Row("release", path.Base(t.Repo)+" "+records.Link(r.Tag, r.HTMLURL)+", still a draft").
		Text("commit", short(r.Commit)).
		Row("failed", runLinks(failed)).
		Row("waiting for", "a published release holding the change").
		Claude("log", records.Code("pull-request logs "+failed[0].URL))
	if t.Repo == n.Repo && r.Commit == n.Merge {
		// strip-owner reruns the failed runs on the PR's own merge commit (Rerun).
		x.Claude("rerun", rerunCommand(n)+", for a fault outside the change, such as Forgejo's or a runner's")
	} else {
		x.Claude("rerun", "the failed run, run again on Forgejo, for a fault outside the change, such as Forgejo's or a runner's")
	}
	return x.String(), nil
}

// batchUnpublished is what a complete draft whose runs all passed waits on where a landing's
// batch was to publish it: nothing while merge-queue's delivery status holds it, pending (a
// complete draft held is waiting, not failed: draftRelease returns before this while any
// status is pending); and where that status failed, the batch's word, since its run won't
// publish the draft now (Forgejo refused the batch's run, or it failed) and no event will
// move it on. Without the status, nothing, as before.
func batchUnpublished(n records.Note, t records.Target, r forgejo.Release, statuses []forgejo.Status) string {
	s := batchStatus(statuses)
	if s == nil || s.Status == "pending" || s.Status == "success" {
		return ""
	}
	x := records.NewNotice("Release unpublished", n.Title, n.URL).
		Row("release", path.Base(t.Repo)+" "+records.Link(r.Tag, r.HTMLURL)+", still a draft").
		Text("commit", short(r.Commit)).
		Row("batch", batchLink(*s)).
		Text("merge-queue", s.Description).
		Row("waiting for", "a published release holding the change")
	if number := batchRun(*s); number != 0 {
		x.Claude("log", records.Code("pull-request logs "+runPage(suitesRepo, number)+" --job "+records.JobDeliver))
	}
	return x.Claude("rerun", "its release run, run again on Forgejo, which publishes and delivers it itself now that merge-queue no longer holds it, for a fault outside the change").
		String()
}

// runLinks names failed runs by number, each linked to its page.
func runLinks(runs []failedRun) string {
	var links []string
	for _, r := range runs {
		links = append(links, records.Link(fmt.Sprintf("run %d", r.Number), r.URL))
	}
	return strings.Join(links, ", ")
}

// ownRun is a notice of a run strip-owner started for t that ended some way it can't
// carry on from; how says what happened.
func ownRun(n records.Note, t *records.Target, how string) *records.Notice {
	return records.NewNotice("Run "+how, n.Title, n.URL).
		Row("run", path.Base(t.Repo)+" "+records.Code(t.Run)+", started by strip-owner")
}

// couldntStart is a notice that strip-owner couldn't start repo's workflow.
func couldntStart(n records.Note, repo, workflow string, err error) string {
	return records.NewNotice("Couldn't start run", n.Title, n.URL).
		Row("run", path.Base(repo)+" "+records.Code(workflow)).
		Text("Forgejo", err.Error()).
		String()
}

// rerunCommand is the command a session runs to have strip-owner rerun n's release,
// for a fault outside the change (AHT-139).
func rerunCommand(n records.Note) string {
	return records.Code("strip-owner rerun " + n.URL + ` --reason "<what failed>"`)
}

// releaseFailed is what the session hears of a failed run on the merge commit. A failure
// outside the change leaves nothing for a new PR to fix, and an empty one can't land, as
// Forgejo's squash of it has nothing to commit, so strip-owner reruns it when the session
// says so (AHT-139). A failure read from before that rerun is the rerun's to settle.
func (l Look) releaseFailed(n records.Note, t records.Target, branch string, failed []failedRun) string {
	if t.Reran > 0 && n.Released < t.Reran {
		return ""
	}
	head := "Release failed"
	if t.Reran > 0 {
		head = "Release failed again"
	}
	x := records.NewNotice(head, n.Title, n.URL).
		Text("commit", short(n.Merge)).
		Row("failed", runLinks(failed))
	if t.Reran > 0 {
		x.Text("reran for", t.RerunWhy)
	}
	x.Row("waiting for", "a release holding the change, or a run on "+records.Code(branch)+" passing at a commit holding it")
	if len(failed) > 0 {
		x.Claude("log", records.Code("pull-request logs "+failed[0].URL))
	}
	return x.Claude("rerun", rerunCommand(n)+", for a fault outside the change, such as a runner's").
		Claude("fix", "a new PR, for a fault in the change").
		String()
}

// unseenPushRun names a workflow of repo's own that a push to branch runs and that has
// no job on sha yet, "" for none. Forgejo writes a run's statuses only once its jobs
// leave the queue, so a run waiting on its concurrency group (home-sync's, behind the
// merge before it) is missing, not passed: the merge's other runs passing then said
// nothing of whether the PCs had the change (AGT-57, shell-config-profile-home 602,
// delivered while its home-sync run waited and then was cancelled). A workflow with a
// paths filter may rightly not run, so it isn't waited for. The default suite's push run is
// waited for the same way, by the run itself: its pcs job starts the home PCs' home-sync for
// a repo with the home-sync-push topic and waits behind the one before it (pipeline-templates
// PIPT-85), so a repo with no workflows of its own isn't delivered while it waits.
func (l Look) unseenPushRun(repo, branch, sha string) (string, error) {
	runs, err := l.Forge.CommitRuns(repo, sha)
	if err != nil {
		return "", err
	}
	for _, run := range runs {
		if run.Workflow == defaultSuitePush && run.Event == "push" && !run.Over() {
			return run.Workflow, nil
		}
	}
	names, err := l.Forge.Workflows(repo, branch)
	if errors.Is(err, forgejo.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var statuses []forgejo.Status
	read := false
	for _, name := range names {
		data, err := l.Forge.File(repo, branch, workflowDir+name)
		if err != nil {
			return "", err
		}
		text := strings.ReplaceAll(string(data), "\r", "")
		if !pushRunsOn(text, branch) || pushPathFiltered(text) {
			continue
		}
		if !read {
			if statuses, err = l.Forge.Statuses(repo, sha); err != nil {
				return "", err
			}
			read = true
		}
		shown := workflowTitle(text, name)
		if !slices.ContainsFunc(statuses, func(s forgejo.Status) bool {
			w := workflowOf(s)
			return w == shown || w == name || w == strings.TrimSuffix(strings.TrimSuffix(name, ".yml"), ".yaml")
		}) {
			return name, nil
		}
	}
	return "", nil
}

// pushPathFiltered says whether a workflow's push trigger has a paths filter.
func pushPathFiltered(workflow string) bool {
	events, ok := onEvents(workflow)
	if !ok {
		return false
	}
	filters := events["push"]
	_, paths := filters["paths"]
	_, ignore := filters["paths-ignore"]
	return paths || ignore
}

// workflowTitle is the name Forgejo gives a workflow's statuses: its top-level name:, or
// else its file's name.
func workflowTitle(workflow, file string) string {
	for _, line := range strings.Split(workflow, "\n") {
		if key, rest, ok := strings.Cut(line, ":"); ok && indent(line) == 0 && unquote(key) == "name" {
			if i := strings.Index(rest, " #"); i >= 0 {
				rest = rest[:i]
			}
			if title := unquote(rest); title != "" {
				return title
			}
		}
	}
	return file
}

// mergeStatuses is the statuses on a merge commit, with the runs a killed runner left
// blocked for good marked abandoned (markAbandoned).
func (l Look) mergeStatuses(repo, sha string) ([]forgejo.Status, error) {
	statuses, err := l.Forge.Statuses(repo, sha)
	if err != nil {
		return nil, err
	}
	return markAbandoned(statuses, func(run int) (string, error) {
		r, err := l.Forge.Run(repo, run)
		return r.Status, err
	})
}

// failedRun is a run on a commit with a failed job, and whether a killed runner left it
// with jobs blocked for good (markAbandoned).
type failedRun struct {
	Number int
	URL    string
	Dead   bool
}

// failedRuns lists the runs the statuses name with a failed job, by number.
func failedRuns(repo string, statuses []forgejo.Status) []failedRun {
	var runs []failedRun
	for _, s := range statuses {
		number := runNumber(s)
		if _, failing, _ := tally([]forgejo.Status{s}); number == 0 || failing == 0 {
			continue
		}
		i := slices.IndexFunc(runs, func(r failedRun) bool { return r.Number == number })
		if i < 0 {
			runs = append(runs, failedRun{Number: number, URL: runPage(repo, number)})
			i = len(runs) - 1
		}
		runs[i].Dead = runs[i].Dead || s.Status == abandoned
	}
	slices.SortFunc(runs, func(a, b failedRun) int { return a.Number - b.Number })
	return runs
}

func runPage(repo string, number int) string {
	return fmt.Sprintf("https://%s/%s/actions/runs/%d", forgejo.Host, repo, number)
}

// workflowOf is the workflow a run's status belongs to: Forgejo names each job's status
// "<workflow> / <job> (<event>)".
func workflowOf(s forgejo.Status) string {
	workflow, _, _ := strings.Cut(s.Context, " / ")
	return workflow
}

// holders lists, oldest first, the commits that hold sha among those a branch gained
// after it, which come newest first.
func holders(commits []forgejo.Commit, sha string) []string {
	parents := map[string][]string{}
	for _, c := range commits {
		for _, p := range c.Parents {
			parents[c.SHA] = append(parents[c.SHA], p.SHA)
		}
	}
	holds := map[string]bool{sha: true}
	var hold func(c string) bool
	hold = func(c string) bool {
		if h, seen := holds[c]; seen {
			return h
		}
		holds[c] = false
		for _, p := range parents[c] {
			if hold(p) {
				holds[c] = true
				break
			}
		}
		return holds[c]
	}
	var out []string
	for i := len(commits) - 1; i >= 0; i-- {
		if hold(commits[i].SHA) {
			out = append(out, commits[i].SHA)
		}
	}
	return out
}

// Rerun runs a merged PR's failed release again, on the session's word that it failed
// outside the change, which it gives as why. A run that failed on the merge commit is
// what decides, not what strip-owner recorded since: a later run that passed without
// the failed job's work (a skipped release job) carries nothing (AGT-23). Where the
// default branch hasn't moved past the merge commit, each failed run runs all its jobs
// again there, as its push did (rerunFailed). Where it has, the failed run's workflow
// starts afresh on the default branch, which holds the merge, so nothing old is replayed
// against today's shared actions. The delivery is then followed from scratch, from now.
// It names what it started, and records it even when a later one fails to start.
func (l Look) Rerun(n records.Note, d records.Delivery, why string) (records.Delivery, []string, error) {
	if len(d.Targets) == 0 {
		d.Targets = []records.Target{{Repo: n.Repo, Since: max(n.Merged, 1)}}
	}
	t := &d.Targets[0]
	switch {
	case n.Host != forgejo.Host:
		return d, nil, errors.New("strip-owner reruns only a Forgejo PR's release")
	case strings.TrimSpace(why) == "":
		return d, nil, errors.New("say why it failed outside the change")
	case n.Merge == "":
		return d, nil, errors.New("it has no merge commit: nothing to rerun")
	case t.Released && t.Tag != "":
		return d, nil, fmt.Errorf("%s's release %s already holds the change", path.Base(n.Repo), t.Tag)
	case t.Reran > 0 && n.Released < t.Reran:
		return d, nil, errors.New("strip-owner already reran it, and the rerun hasn't finished")
	}
	branch, err := l.Forge.DefaultBranch(n.Repo)
	if err != nil {
		return d, nil, err
	}
	statuses, err := l.mergeStatuses(n.Repo, n.Merge)
	if err != nil {
		return d, nil, err
	}
	failed := failedRuns(n.Repo, statuses)
	if len(failed) == 0 {
		return l.startUnreleased(n, d, t, branch, statuses, why)
	}
	// Whether the branch has moved past the merge commit decides how, as above; not
	// whether a later run carried the change, which a rerun is asked for despite.
	after, err := l.Forge.After(n.Repo, branch, n.Merge)
	if err != nil {
		return d, nil, err
	}
	var ran []string
	if len(holders(after, n.Merge)) == 0 {
		ran, err = l.rerunFailed(n.Repo, statuses)
	} else {
		ran, err = l.startFailedOn(n.Repo, branch, failed)
	}
	if len(ran) > 0 {
		*t = records.Target{Repo: n.Repo}
		d.Done = false
	}
	l.reran(t, ran, why)
	if err == nil && len(ran) == 0 {
		err = fmt.Errorf("the failed runs on its merge commit %s haven't finished: nothing to rerun yet", short(n.Merge))
	}
	return d, ran, err
}

// startUnreleased starts the repo's release workflow on branch for a merged PR whose
// runs all passed and released nothing of it: a push the suites judged unchanged, which a
// release started by hand releases anyway, so a published release that is unusable can be
// replaced (at's v0.1.10 and v0.1.11, signed without their tag, PIPT-37). The run is
// followed as one strip-owner started.
func (l Look) startUnreleased(n records.Note, d records.Delivery, t *records.Target, branch string, statuses []forgejo.Status, why string) (records.Delivery, []string, error) {
	if pending, _, _ := tally(statuses); len(statuses) == 0 || pending > 0 {
		return d, nil, fmt.Errorf("no failed run on its merge commit %s to rerun", short(n.Merge))
	}
	workflow, _, err := l.pushWorkflow(n.Repo, branch)
	if err != nil {
		return d, nil, err
	}
	if workflow == "" {
		return d, nil, fmt.Errorf("%s has no release workflow to start", path.Base(n.Repo))
	}
	if err := l.Forge.Dispatch(n.Repo, workflow, branch); err != nil {
		return d, nil, fmt.Errorf("starting %s on %s: %w", workflow, branch, err)
	}
	ran := []string{workflow + " on " + branch}
	*t = records.Target{Repo: n.Repo, Started: l.Now().Unix(), Run: workflow}
	d.Done = false
	l.reran(t, ran, why)
	return d, ran, nil
}

// startFailedOn starts each failed run's workflow afresh on branch, once per workflow.
func (l Look) startFailedOn(repo, branch string, failed []failedRun) ([]string, error) {
	var ran []string
	started := map[string]bool{}
	for _, r := range failed {
		run, err := l.Forge.Run(repo, r.Number)
		if err != nil {
			return ran, err
		}
		if run.Workflow == "" {
			return ran, fmt.Errorf("%s names no workflow to start again", r.URL)
		}
		if started[run.Workflow] {
			continue
		}
		if err := l.Forge.Dispatch(repo, run.Workflow, branch); err != nil {
			return ran, fmt.Errorf("starting %s on %s: %w", run.Workflow, branch, err)
		}
		started[run.Workflow] = true
		ran = append(ran, run.Workflow+" on "+branch)
	}
	return ran, nil
}

// MergedNote reads a PR strip-owner isn't following: merged, it comes back filled in as
// a merged note, so its release can be rerun and followed (AGT-23).
func (l Look) MergedNote(n records.Note) (records.Note, bool, error) {
	p, err := l.Forge.PR(n.Repo, n.Number)
	if err != nil {
		return n, false, err
	}
	if !p.Merged || p.MergeCommitSHA == "" {
		return n, false, nil
	}
	n.State, n.Merge, n.URL, n.Title = "merged", p.MergeCommitSHA, p.HTMLURL, p.Title
	if at, err := time.Parse(time.RFC3339, p.MergedAt); err == nil {
		n.Merged = at.Unix()
	}
	return n, true, nil
}

// RerunOpen runs an open PR's failed CI again on its head commit, on the session's word
// that it failed outside the change, which it gives as why (AHT-154). Any open Forgejo PR
// can be rerun, followed or not: a take-up, a pin PR. Its runs' events reach whoever
// waits on it, as its push's did.
func (l Look) RerunOpen(n records.Note, why string) ([]string, error) {
	switch {
	case n.Host != forgejo.Host:
		return nil, errors.New("strip-owner reruns only a Forgejo PR's runs")
	case strings.TrimSpace(why) == "":
		return nil, errors.New("say why it failed outside the change")
	}
	p, err := l.Forge.PR(n.Repo, n.Number)
	if err != nil {
		return nil, err
	}
	switch {
	case p.Merged:
		return nil, errors.New("it is merged, and strip-owner reruns the release only of a merged PR handed over to it")
	case p.State != "open":
		return nil, errors.New("it is closed: nothing to rerun")
	}
	statuses, err := l.mergeStatuses(n.Repo, p.Head.SHA)
	if err != nil {
		return nil, err
	}
	ran, err := l.rerunFailed(n.Repo, statuses)
	if err == nil && len(ran) == 0 {
		err = fmt.Errorf("no failed run on its head %s to rerun", short(p.Head.SHA))
	}
	return ran, err
}

// rerunFailed runs every failed run the statuses name again, all its jobs on the same
// commit. One a killed runner left with jobs blocked for good hasn't finished, and
// Forgejo reruns only a finished run, so it is cancelled first. It names the runs it
// started again, those before a failure included.
func (l Look) rerunFailed(repo string, statuses []forgejo.Status) ([]string, error) {
	var ran []string
	for _, r := range failedRuns(repo, statuses) {
		run, err := l.Forge.Run(repo, r.Number)
		if err == nil && run.Status != "failure" && run.Status != "cancelled" {
			if !r.Dead {
				continue
			}
			err = l.Forge.Cancel(repo, run.ID)
		}
		if err == nil {
			err = l.Forge.Rerun(repo, run.ID)
		}
		if err != nil {
			return ran, fmt.Errorf("rerunning %s: %w", r.URL, err)
		}
		ran = append(ran, r.URL)
	}
	return ran, nil
}

func (l Look) reran(t *records.Target, ran []string, why string) {
	if len(ran) > 0 {
		now := l.Now().Unix()
		t.Reran, t.RerunWhy, t.Since = now, why, now
	}
}

// deployed looks at what the home cluster runs from t's repo. Every Argo CD app built
// from it has to have synced a commit holding the change, be Synced and Healthy, and run
// the repo's own images at the releases they were built at or later. A sync of the change
// that failed, or an app broken at it, is the session's to hear; anything else is waited
// for.
func (l Look) deployed(n records.Note, t *records.Target) (string, error) {
	if l.Cluster == nil {
		t.Deployed = true
		return "", nil
	}
	apps, err := l.Cluster()
	if err != nil {
		t.Cluster = err.Error()
		return "", nil
	}
	want, err := l.change(n, *t)
	if err != nil {
		return "", err
	}
	images, err := l.images(*t)
	if err != nil {
		return "", err
	}
	var names, waits, problems []string
	for _, a := range apps {
		if !a.From(t.Repo) {
			continue
		}
		names = append(names, a.Name)
		wait, problem, err := l.runs(n, *t, a, want, images)
		if err != nil {
			return "", err
		}
		if problem != "" {
			problems = append(problems, problem)
		} else if wait != "" {
			waits = append(waits, wait)
		}
	}
	t.Apps, t.Cluster = names, strings.Join(waits, "; ")
	if len(problems) > 0 {
		return strings.Join(problems, "\n\n"), nil
	}
	t.Deployed = len(waits) == 0
	return "", nil
}

// image is one an app built from t's repo may run, and the release it should run it at
// or later, "" when that isn't known.
type image struct{ name, release string }

// images are the images t's repo publishes, each named after it: the cluster-service
// suite's on Forgejo's registry (PIPT-30) and the web-app suite's on ACR (pipeline-templates'
// topics.mjs, web-image; chess-tactics, ROLAT-6). An app runs at most one of them, and one
// it doesn't run says nothing. An app built from the
// repo that runs it at an older release, or built before the change, doesn't run the
// change yet, whatever commit Argo CD synced (AGT-29). A release whose image inputs are
// unchanged carries the image it last built on, and says so in its image.txt
// (pipeline-templates' release suite): that image's release is the one it names, since no
// image at the new release is ever built (AGT-35).
func (l Look) images(t records.Target) ([]image, error) {
	carried := ""
	if t.Tag != "" {
		pin, err := l.Forge.ReleaseFile(t.Repo, t.Tag, "image.txt")
		if err != nil && !errors.Is(err, forgejo.ErrNotFound) {
			return nil, err
		}
		carried = strings.TrimSpace(string(pin))
	}
	var out []image
	for _, name := range []string{forgejo.Host + "/" + t.Repo, webRegistry + "/" + path.Base(t.Repo)} {
		img := image{name: name, release: t.Tag}
		if tag := (cluster.App{Images: []string{carried}}).Tag(name); versionTag.MatchString(tag) {
			img.release = tag
		}
		out = append(out, img)
	}
	return out, nil
}

// webRegistry is where the web-app suite publishes a web-image repo's image.
const webRegistry = "romainecr.azurecr.io"

// change is the commit that carries the change into t's repo: the merge commit in the
// PR's own, the release's commit in a repo that took it up.
func (l Look) change(n records.Note, t records.Target) (string, error) {
	if t.Needs == "" {
		return n.Merge, nil
	}
	releases, err := l.Forge.Releases(t.Repo)
	if err != nil {
		return "", err
	}
	for _, r := range releases {
		if r.Tag == t.Tag {
			return r.Commit, nil
		}
	}
	return "", nil
}

// holds says whether ref, a commit of repo, holds want, the change's commit; any does
// where that commit isn't known.
func (l Look) holds(repo, ref, want string) (bool, error) {
	switch {
	case want == "":
		return true, nil
	case ref == "":
		return false, nil
	case ref == want:
		return true, nil
	}
	return l.Forge.Contains(repo, ref, want)
}

// ApplyReport is an applier's word on applying a repo where it runs, from the activity
// topic (at.activity/v1, the applier's source: homesvc/nas, avatars/home): applied or
// failed, why it failed, the commit it applied (in full), and when.
type ApplyReport struct {
	Action string
	Reason string
	To     string
	At     int64
}

// The actions an ApplyReport names.
const (
	ReportApplied = "applied"
	ReportFailed  = "failed"
)

// nasApplier is homesvc on the NAS, which applies each push to the default branch of a
// repo carrying the nas topic (AHT-177).
const nasApplier = "homesvc/nas"

// homesvcRepo is homesvc's own repo: homesvc updates itself on the NAS from its release,
// and reports that as an apply whose commit is the release's (AHT-177). It was
// at-home-tools' until homesvc moved to its own repo (AHT-254).
const homesvcRepo = "romaine-life/homesvc"

// applierOf is what applies repo where it runs, "" for nothing: homesvc on the NAS for a
// repo carrying the nas topic and for homesvc's own repo, else the source its applier-
// topic names (avatars/home for avatar-pack's applier-avatars.home, AVATARS-6). onRelease
// says it applies the repo's releases, not each push: homesvc's own repo, and any repo on
// the release suite.
func (l Look) applierOf(repo string) (source string, onRelease bool, err error) {
	if repo == homesvcRepo {
		return nasApplier, true, nil
	}
	e, _, err := l.suites(repo)
	switch {
	case e.NAS:
		source = nasApplier
	case e.Applier != "":
		source = e.Applier
	}
	return source, source != "" && slices.Contains(e.Suites, "release"), err
}

// onApplier looks at what t's repo's applier runs of it, where something applies it. Its
// latest report on the repo has to name the change's commit, or one holding it, as
// applied. A failed apply of such a commit is the session's to hear; anything else is
// waited for, and a later apply that holds the change moves it on. An applier that
// applies releases has nothing to apply of a merge that released nothing (one changing
// only documentation), so that merge waits for none.
func (l Look) onApplier(n records.Note, t *records.Target) (string, error) {
	if l.Reports == nil {
		t.Applied = true
		return "", nil
	}
	source, onRelease, err := l.applierOf(t.Repo)
	if err != nil {
		return "", err
	}
	if source == "" || onRelease && t.Tag == "" {
		t.Applied = true
		return "", nil
	}
	t.Applier = source
	reports, err := l.Reports(source, t.Repo, n.Merged)
	if err != nil {
		t.Applying = err.Error()
		return "", nil
	}
	if len(reports) == 0 {
		t.Applying = "no word from " + source + " since the merge"
		return "", nil
	}
	want, err := l.change(n, *t)
	if err != nil {
		return "", err
	}
	r := reports[len(reports)-1]
	held, err := l.holds(t.Repo, r.To, want)
	if err != nil {
		return "", err
	}
	name := path.Base(t.Repo)
	switch {
	case !held && r.Action == ReportFailed:
		t.Applying = fmt.Sprintf("%s failed to apply %s at %s, before the change", source, name, short(r.To))
	case !held:
		t.Applying = fmt.Sprintf("%s has %s at %s, before the change", source, name, short(r.To))
	case r.Action == ReportApplied:
		t.Applied, t.AppliedCommit, t.Applying = true, r.To, ""
	case r.Action == ReportFailed:
		return records.NewNotice("Apply failed", n.Title, n.URL).
			Text("repo", name).
			Text("commit", short(r.To)).
			Text(source, firstLine(r.Reason)).
			Row("waiting for", source+" applying a commit holding the change").
			Claude("fix", "a new PR, for a fault in the change").
			String(), nil
	default:
		t.Applying = fmt.Sprintf("%s said %q of %s at %s", source, r.Action, name, short(r.To))
	}
	return "", nil
}

var (
	versionTag = regexp.MustCompile(`^v\d+\.\d+\.\d+`)
	commitTag  = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// runs says what app a still waits for before it runs the change, or what went wrong.
func (l Look) runs(n records.Note, t records.Target, a cluster.App, want string, images []image) (wait, problem string, err error) {
	holds := func(ref string) (bool, error) { return l.holds(t.Repo, ref, want) }
	if a.Operation == "Failed" || a.Operation == "Error" {
		if failed, err := holds(a.OperationRevision); err != nil || failed {
			return "", records.NewNotice("Cluster sync "+strings.ToLower(a.Operation), n.Title, n.URL).
				Text("app", a.Name).
				Text("commit", short(a.OperationRevision)).
				Text("Argo CD", firstLine(a.OperationMessage)).
				Row("waiting for", "the cluster running a fix, from a new PR").
				String(), err
		}
	}
	revision := a.Revision(t.Repo)
	synced, err := holds(revision)
	if err != nil {
		return "", "", err
	}
	if !synced {
		return fmt.Sprintf("Argo CD has %s at %s, before the change", a.Name, short(revision)), "", nil
	}
	if len(a.Errors) > 0 {
		return "", records.NewNotice("Cluster can't apply", n.Title, n.URL).
			Text("app", a.Name).
			Text("commit", short(revision)).
			Text("Argo CD", firstLine(a.Errors[0])).
			Row("waiting for", "the cluster running a fix, from a new PR").
			String(), nil
	}
	if a.Sync != "Synced" {
		return a.Name + " is " + a.Sync, "", nil
	}
	if a.Health == "Degraded" || a.Health == "Missing" {
		return "", records.NewNotice("Cluster unhealthy", n.Title, n.URL).
			Text("app", a.Name).
			Text("commit", short(revision)).
			Text("health", a.Health).
			Text("Argo CD", firstLine(a.HealthMessage)).
			Row("waiting for", "the app Healthy").
			String(), nil
	}
	if a.Health != "Healthy" {
		return a.Name + " is " + a.Health, "", nil
	}
	for _, ref := range a.Images {
		if wait, err := l.component(t, a, ref, holds); err != nil || wait != "" {
			return wait, "", err
		}
	}
	for _, image := range images {
		switch tag := a.Tag(image.name); {
		case tag == "":
		case versionTag.MatchString(tag) && image.release != "" && !atLeast(tag, image.release):
			return fmt.Sprintf("%s runs %s:%s, not %s yet", a.Name, path.Base(image.name), tag, image.release), "", nil
		case commitTag.MatchString(tag):
			built, err := holds(tag)
			if err != nil {
				return "", "", err
			}
			if !built {
				return fmt.Sprintf("%s runs %s:%s, built before the change", a.Name, path.Base(image.name), tag), "", nil
			}
		}
	}
	return "", "", nil
}

// component says what an image a, the app, runs still waits for, where the image is one
// of t's repo's components: its tag, prefixed with the image's name, is a tag of the repo
// (nelsong6/forgejo's server is forgejo-v17.0.1.3, published as forgejo:v17.0.1.3, AHT-148).
// Such a build is no release, and reaches the cluster only through the pin PR its run
// opens, so a synced merge says nothing of what runs. Once a build of the component holds
// the change the app has to run one that does; a change no build of it holds didn't
// rebuild it.
func (l Look) component(t records.Target, a cluster.App, ref string, holds func(string) (bool, error)) (string, error) {
	ref, _, _ = strings.Cut(ref, "@")
	rest, ours := strings.CutPrefix(ref, forgejo.Host+"/")
	name, tag, ok := strings.Cut(rest, ":")
	if !ours || !ok || path.Dir(name) != path.Dir(t.Repo) || !versionTag.MatchString(tag) {
		return "", nil
	}
	base := path.Base(name)
	tags, err := l.Forge.Tags(t.Repo)
	if err != nil {
		return "", err
	}
	running, newest := "", ""
	for _, g := range tags {
		version, ok := strings.CutPrefix(g.Name, base+"-")
		if !ok || !versionTag.MatchString(version) {
			continue
		}
		if newest == "" {
			newest = g.Commit.SHA
		}
		if version == tag {
			running = g.Commit.SHA
		}
	}
	if running == "" {
		return "", nil
	}
	if built, err := holds(newest); err != nil || !built {
		return "", err
	}
	if built, err := holds(running); err != nil || built {
		return "", err
	}
	return fmt.Sprintf("%s runs %s:%s, built before the change", a.Name, base, tag), nil
}

// started follows a workflow strip-owner started for t. A failed run is started once
// more, since a run can fail before reaching its own steps (run 641 couldn't fetch its
// actions from data.forgejo.org, AGENT-240), and a second failure, or a cancelled run, is
// the session's to hear. A bump that found the module already bumped still needs its
// release.
func (l Look) started(n records.Note, t *records.Target, branch, module, version string, now int64) (string, error) {
	all, err := l.Forge.Runs(t.Repo, t.Run, time.Unix(t.Started-60, 0))
	if err != nil {
		return "", err
	}
	var runs []forgejo.WorkflowRun
	for _, r := range all {
		if r.HTMLURL != t.Retried {
			runs = append(runs, r)
		}
	}
	if len(runs) == 0 {
		return "", nil
	}
	run := runs[0]
	switch run.Status {
	case "failure":
		if t.Retried == "" {
			if err := l.Forge.Dispatch(t.Repo, t.Run, branch); err != nil {
				return ownRun(n, t, "failed and couldn't restart").
					Row("failed", records.Link("run", run.HTMLURL)).
					Text("Forgejo", err.Error()).
					String(), nil
			}
			t.Retried, t.Started = run.HTMLURL, now
			return "", nil
		}
		return ownRun(n, t, "failed twice").
			Row("failed", records.Link("first run", t.Retried)+", "+records.Link("second run", run.HTMLURL)).
			String(), nil
	case "cancelled":
		return ownRun(n, t, "cancelled").
			Row("cancelled", records.Link("run", run.HTMLURL)).
			String(), nil
	case "success":
		if t.Run != bumpWorkflow {
			if module != "" {
				return "", nil
			}
			return "", l.passed(n, t, run)
		}
		onMain, err := l.carries(t.Repo, branch, t.ModPath, module, version)
		if err != nil {
			return "", err
		}
		if !onMain {
			return l.takeUp(n, t, run, branch, now)
		}
		return l.tookUp(n, t, branch, run.HTMLURL, now)
	}
	return "", nil
}

// tookUp settles a target whose main carries the module, once its take-up landed. A
// release workflow of its own that only runs when started is started. Otherwise, where a
// push to main runs a workflow, it releases the take-up, which each look reads (release);
// where none runs, nothing ever will on the take-up: it is the delivery, with nothing to
// release or install (fzt-emoji, on the go suite alone with no workflow of its own,
// AGT-66, FORGEJO-56). unreleased is the take-up run strip-owner started, which the
// delivered post then names as releasing nothing, as a release run that passed without a
// release; "" where none was ours.
func (l Look) tookUp(n records.Note, t *records.Target, branch, unreleased string, now int64) (string, error) {
	handRun, err := l.handRun(t.Repo, branch)
	if err != nil {
		return "", err
	}
	if !handRun {
		_, pushes, err := l.pushWorkflow(t.Repo, branch)
		if err == nil && !pushes {
			t.Released, t.Followed, t.Unreleased = true, true, unreleased
		}
		return "", err
	}
	if err := l.Forge.Dispatch(t.Repo, releaseWorkflow, branch); err != nil {
		return couldntStart(n, t.Repo, releaseWorkflow, err), nil
	}
	t.Started, t.Run, t.Retried = now, releaseWorkflow, ""
	return "", nil
}

// mergeQueueUser is the Forgejo user merge-queue writes as: its bump commits and its
// comments.
const mergeQueueUser = "merge-queue"

// bumpRefused is what a target on the suites hears while its main doesn't carry the
// module: nothing, until merge-queue says on the PR it landed that it couldn't write the
// repo's bump, naming the repo and why (merge-queue's landing.go, fail). It writes none
// for that landing after, so the target waits for a fix in a PR of the repo's own putting
// the module on main, as after a take-up PR that failed, and its session hears why once.
// A change merge-queue didn't land (a commit, a GitHub PR) has no such word.
func (l Look) bumpRefused(n records.Note, t records.Target, branch, module, version string) (string, error) {
	if n.Host != forgejo.Host || n.Commit() {
		return "", nil
	}
	comments, err := l.Forge.Comments(n.Repo, n.Number)
	if err != nil {
		return "", err
	}
	prefix := mergeQueueUser + " couldn't write " + t.Repo + "'s dependency bump for this change, so it doesn't take it yet: "
	why, refused := "", false
	for _, c := range comments {
		if rest, ok := strings.CutPrefix(c.Body, prefix); ok && c.User.Login == mergeQueueUser {
			why, refused = rest, true
		}
	}
	if !refused {
		return "", nil
	}
	name, wants := path.Base(t.Repo), path.Base(module)+" "+shownVersion(version)
	return records.NewNotice("Dependency bump failed", n.Title, n.URL).
		Text("repo", name).
		Text("version", wants).
		Text("merge-queue", why).
		Row("waiting for", records.Code(branch)+" of "+name+" requiring "+wants+" or newer").
		Claude("fix", "a PR of "+name+"'s own moving its go.mod to "+module+" "+version+", for what merge-queue's go command refused").
		String(), nil
}

// noTakeUp says t, a repo on the suites listed to take a module up, is no target, as no
// bump will ever come for it: merge-queue said the change bumps no Go user (noBump), or the
// repo's main no longer requires the module (leftModule). Either drops it on the first look
// that finds it, so a delivery held for one ends by itself (SO-8).
func (l Look) noTakeUp(n records.Note, targets []records.Target, t records.Target) (bool, error) {
	if !t.QueueBumps || t.Released || t.Needs == "" {
		return false, nil
	}
	if none, err := l.noBump(n, targets, t); none || err != nil {
		return none, err
	}
	return l.leftModule(t)
}

// leftModule says t's repo no longer requires the module it was listed to take up: its main's
// go.mod is gone or names the module no more, as in a repo whose Go became Rust after the
// change was listed (spirelens, ATT-52). merge-queue bumps only a repo that requires it.
func (l Look) leftModule(t records.Target) (bool, error) {
	branch, err := l.Forge.DefaultBranch(t.Repo)
	if err != nil {
		return false, err
	}
	data, err := l.Forge.File(t.Repo, branch, path.Join(t.ModPath, "go.mod"))
	if errors.Is(err, forgejo.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	module, _, _ := strings.Cut(t.Needs, " ")
	return required(string(data), module) == "", nil
}

// noBumpSaid begins what merge-queue says on the PR it landed when the change bumps no Go
// user of its library: nothing it changes is compiled by one (MQ-14; merge-queue's nobump.go).
const noBumpSaid = mergeQueueUser + " writes no dependency bump for this change."

// noBump says t, a repo on the suites listed to take up the PR's own module at its release,
// is no target: merge-queue said on the PR that it writes no repo's bump for the change, so
// none will come, and the delivery ends with the PR's own release (SO-8). A target listed
// before merge-queue said so is dropped on the first look after, so a delivery held for one
// ends by itself. The words are read only while such a target waits, as bumpRefused's are.
func (l Look) noBump(n records.Note, targets []records.Target, t records.Target) (bool, error) {
	if !t.QueueBumps || t.Released || n.Host != forgejo.Host || n.Commit() {
		return false, nil
	}
	i := slices.IndexFunc(targets, func(o records.Target) bool { return o.Repo == n.Repo && o.Needs == "" })
	if i < 0 || targets[i].Tag == "" {
		return false, nil
	}
	own := targets[i]
	module, version, _ := strings.Cut(t.Needs, " ")
	if version != own.Tag {
		return false, nil
	}
	comments, err := l.Forge.Comments(n.Repo, n.Number)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(comments, func(c forgejo.Comment) bool {
		return c.User.Login == mergeQueueUser && strings.HasPrefix(c.Body, noBumpSaid)
	}) {
		return false, nil
	}
	gomod, err := l.Forge.File(own.Repo, own.Tag, "go.mod")
	if errors.Is(err, forgejo.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m := moduleLine.FindStringSubmatch(string(gomod))
	return m != nil && m[1] == module, nil
}

// shownVersion is a version as a notice names it: a commit by its short form.
func shownVersion(version string) string {
	if commitTag.MatchString(version) {
		return short(version)
	}
	return version
}

// passed settles a release run strip-owner started that passed. Releases are read again,
// as the run may have released since this look first read them; with none holding the
// change, the repo made no release of it (mgba releases only a new upstream build,
// AGT-20), so there is nothing to follow or install.
func (l Look) passed(n records.Note, t *records.Target, run forgejo.WorkflowRun) error {
	releases, err := l.Forge.Releases(t.Repo)
	if err != nil {
		return err
	}
	found, err := l.holding(t.Repo, n.Merge, n.Merged, releases)
	if err != nil {
		return err
	}
	if found != nil {
		t.Tag, t.ReleaseURL, t.Released = found.Tag, found.HTMLURL, !found.Draft
		return nil
	}
	t.Released, t.Followed, t.Unreleased = true, true, run.HTMLURL
	return nil
}

// conflictSettle is how old a take-up PR is before an unmergeable one is a conflict:
// Forgejo calls a PR unmergeable while it checks a newly pushed head.
const conflictSettle = 60

// takeUp follows the PR the take-up run of a repo off the suites, its own dispatch.yml,
// opened on deps/<run id> (pipeline-templates' take-up template, PIPT-3), until its merge
// puts the module on main. A failed check is the session's to hear. A conflict with main,
// which the template's closing of older take-ups leaves only to a change of go.mod on
// main, is taken up once more, which closes it; a second is the session's. One behind
// main, where main's protection refuses to merge an outdated branch, is brought level once
// per head, so Forgejo's scheduled merge, which skips it while it is behind, can land it
// (FORGEJO-5).
func (l Look) takeUp(n records.Note, t *records.Target, run forgejo.WorkflowRun, branch string, now int64) (string, error) {
	pr, err := l.Forge.PRByHead(t.Repo, fmt.Sprintf("deps/%d", run.ID))
	if err != nil {
		return "", err
	}
	if pr == nil || pr.State != "open" {
		// None yet, closed by a newer take-up, or merged: main carries it on a later look.
		return "", nil
	}
	name := path.Base(t.Repo)
	takeUp := func(head string) *records.Notice {
		return records.NewNotice(head, n.Title, n.URL).
			Row("update PR", name+" "+records.Link(pr.Title, pr.HTMLURL))
	}
	if !pr.Mergeable && now-forgejo.Unix(pr.Created) > conflictSettle {
		if t.Retook != "" {
			return takeUp("Dependency update conflicts again").
				Text("base", branch).
				Row("before", records.Link("the update PR before it", t.Retook)+", which conflicted too").
				String(), nil
		}
		if err := l.Forge.Dispatch(t.Repo, t.Run, branch); err != nil {
			return takeUp("Dependency update conflicts").
				Text("base", branch).
				Text("restart", "strip-owner couldn't start another: "+err.Error()).
				String(), nil
		}
		t.Retook, t.Started = pr.HTMLURL, now
		return "", nil
	}
	statuses, err := l.Forge.Statuses(t.Repo, pr.Head.SHA)
	if err != nil {
		return "", err
	}
	var failed []string
	for _, s := range statuses {
		if s.Status == "failure" || s.Status == "error" {
			failed = append(failed, s.Context)
		}
	}
	if len(failed) > 0 {
		return takeUp("Dependency update failed").
			Text("failed", strings.Join(failed, ", ")).
			Row("waiting for", records.Code(branch)+" carrying the update, with "+name+"'s fix in a PR of its own").
			String(), nil
	}
	if t.Updated == pr.Head.SHA {
		return "", nil
	}
	if blocks, err := l.Forge.BlocksOutdated(t.Repo, branch); err != nil || !blocks {
		return "", err
	}
	if behind, err := l.Forge.Behind(t.Repo, branch, pr.Head.SHA); err != nil || behind == 0 {
		return "", err
	}
	if err := l.Forge.UpdateBranch(t.Repo, pr.Number); err != nil {
		// Merged or closed since it was read: its branch is gone, and so is the need.
		if again, rerr := l.Forge.PRByHead(t.Repo, pr.Head.Ref); rerr != nil || again == nil || again.State != "open" {
			return "", rerr
		}
		return takeUp("Dependency update behind").
			Text("base", branch+", which merges only a PR level with it").
			Text("update", "strip-owner couldn't bring it level: "+err.Error()).
			String(), nil
	}
	t.Updated = pr.Head.SHA
	return "", nil
}

// holding is the oldest release whose commit holds sha: the first to carry the change.
func (l Look) holding(repo, sha string, merged int64, releases []forgejo.Release) (*forgejo.Release, error) {
	for i := len(releases) - 1; i >= 0; i-- {
		r := releases[i]
		if sha == "" || forgejo.Unix(r.Created) < merged-60 {
			continue
		}
		if r.Commit == sha {
			return &r, nil
		}
		in, err := l.Forge.Contains(repo, r.Commit, sha)
		if err != nil {
			return nil, err
		}
		if in {
			return &r, nil
		}
	}
	return nil, nil
}

// carries says whether the go.mod in modPath at ref requires module at version or newer,
// compared as Go compares module versions.
func (l Look) carries(repo, ref, modPath, module, version string) (bool, error) {
	data, err := l.Forge.File(repo, ref, path.Join(modPath, "go.mod"))
	if errors.Is(err, forgejo.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	have := required(string(data), module)
	switch {
	case have == "":
		return false, nil
	case commitTag.MatchString(version):
		return l.pinned(module, have, version)
	}
	return goAtLeast(have, version), nil
}

// goAtLeast compares module versions as Go does, where a pre-release or a pseudo-version
// comes before the release it leads to (v0.1.135-0.20261130000000-abcdef123456 is before
// v0.1.135); a tag Go can't read as a version (v0.25.1.3, AGT-29) by its numbers.
func goAtLeast(have, want string) bool {
	if semver.IsValid(have) && semver.IsValid(want) {
		return semver.Compare(have, want) >= 0
	}
	return atLeast(have, want)
}

// pinned says whether a pseudo-version of a GitHub module, have, names a commit holding sha.
func (l Look) pinned(module, have, sha string) (bool, error) {
	repo, ok := strings.CutPrefix(module, "github.com/")
	m := pseudoCommit.FindStringSubmatch(have)
	if !ok || m == nil || l.GitHub == nil {
		return false, nil
	}
	if strings.HasPrefix(sha, m[1]) {
		return true, nil
	}
	return l.GitHub.Contains(repo, m[1], sha)
}

// copied says whether Forgejo's copy of a GitHub module taken up by commit holds that
// commit on its default branch, since the take-up reads the module from there
// (FORGEJO-29). The copy has its GitHub repo's name, so a push to it is a look at the
// delivery; a module taken up by release lives on Forgejo already. Where Forgejo has no
// copy, it names the GitHub repo it lacks.
func (l Look) copied(module, version string) (bool, string, error) {
	repo, ok := strings.CutPrefix(module, "github.com/")
	if !ok || !commitTag.MatchString(version) {
		return true, "", nil
	}
	branch, err := l.Forge.DefaultBranch(repo)
	if errors.Is(err, forgejo.ErrNotFound) {
		return false, repo, nil
	}
	if err != nil {
		return false, "", err
	}
	held, err := l.Forge.Contains(repo, branch, version)
	return held, "", err
}

// pseudoCommit is the commit a Go pseudo-version names, as its last twelve hex digits.
var pseudoCommit = regexp.MustCompile(`-([0-9a-f]{12})$`)

// handRun says whether a repo's release workflow only runs when started: one with no
// push trigger, or one whose push trigger only some paths start. A repo on the suites has
// one only where it keeps its own (guitar-looper-cli's, AGT-30); a push runs every suite.
func (l Look) handRun(repo, branch string) (bool, error) {
	data, err := l.Forge.File(repo, branch, workflowDir+releaseWorkflow)
	if errors.Is(err, forgejo.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	on := triggers(string(data))
	if !strings.Contains(on, "workflow_dispatch") {
		return false, nil
	}
	push := strings.Index(on, "push:")
	if push < 0 {
		return true, nil
	}
	rest := on[push:]
	if next := nextTrigger.FindStringIndex(rest[len("push:"):]); next != nil {
		rest = rest[:len("push:")+next[0]]
	}
	return strings.Contains(rest, "paths"), nil
}

var nextTrigger = regexp.MustCompile(`(?m)^  [a-z_]+:`)

// pushWorkflow is the workflow a push to branch runs that can also be started: the one
// that would have released the merge, "" for none. pushes says whether a push runs any
// workflow at all.
func (l Look) pushWorkflow(repo, branch string) (workflow string, pushes bool, err error) {
	if e, listed, err := l.suites(repo); err != nil {
		return "", false, err
	} else if listed && e.publisher() != "" {
		return e.publisher(), true, nil
	}
	// A repo on the suites whose suites publish nothing may still keep a release workflow
	// of its own (guitar-looper-cli's release.yml, AGT-30).
	names, err := l.Forge.Workflows(repo, branch)
	if errors.Is(err, forgejo.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	for _, name := range names {
		data, err := l.Forge.File(repo, branch, workflowDir+name)
		if err != nil {
			return "", false, err
		}
		if !pushRunsOn(string(data), branch) {
			continue
		}
		pushes = true
		if strings.Contains(triggers(string(data)), "workflow_dispatch") {
			return name, true, nil
		}
	}
	return "", pushes, nil
}

// pushRunsOn says whether a push to branch runs the workflow: one whose push trigger is
// for another branch, or only for tags, doesn't (tuimail's full build runs on a push to
// release alone, AGENT-244). A trigger onEvents can't read counts as running.
func pushRunsOn(workflow, branch string) bool {
	events, ok := onEvents(strings.ReplaceAll(workflow, "\r", ""))
	if !ok {
		return strings.Contains(triggers(workflow), "push")
	}
	filters, on := events["push"]
	if !on {
		return false
	}
	if _, unread := filters["?"]; unread {
		return true
	}
	if branches, f := filters["branches"]; f {
		hit, known := matchesAny(branches, branch)
		return !known || hit
	}
	if branches, f := filters["branches-ignore"]; f {
		hit, known := matchesAny(branches, branch)
		return !known || !hit
	}
	_, tags := filters["tags"]
	_, tagsIgnore := filters["tags-ignore"]
	return !tags && !tagsIgnore
}

// triggers is a workflow's `on:` block.
func triggers(workflow string) string {
	lines := strings.Split(strings.ReplaceAll(workflow, "\r", ""), "\n")
	var out []string
	in := false
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "on:"):
			in = true
			out = append(out, line)
		case in && line != "" && line[0] != ' ' && line[0] != '#':
			return strings.Join(out, "\n")
		case in:
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// AdvanceGitHub is one look at a merged GitHub PR's delivery. Its own repo is reached as
// GitHubDelivery says, when the merge's apply passes or at once where nothing applies.
// Where a Forgejo repo of the same owner bumps the module its repo makes, the change is
// then followed into that repo, released and installed, as a Forgejo release's is
// (AGENT-236). The bump's version is the merge commit, since such a module is taken up
// by commit: a go.mod requiring a pseudo-version whose commit holds the merge carries it.
func (l Look) AdvanceGitHub(n records.Note, d records.Delivery) (records.Delivery, string, []records.Timing, error) {
	if len(d.Targets) == 0 {
		own, problem := GitHubDelivery(n)
		if !own.Done || problem != "" {
			return own, problem, nil, nil
		}
		// Delivered here at once: its post names its work package, as Advance's does.
		own.Ticket = l.ticket(n)
		if l.Forge == nil {
			return own, "", nil, nil
		}
		gomod, err := l.GitHub.File(n.Repo, n.Merge, "go.mod")
		if errors.Is(err, forgejo.ErrNotFound) {
			return own, "", nil, nil
		}
		if err != nil {
			return d, "", nil, err
		}
		now := l.Now().Unix()
		more, err := l.takers(n.Repo, string(gomod), n.Merge, nil, now)
		if err != nil || len(more) == 0 {
			return own, "", nil, err
		}
		self := records.Target{Repo: n.Repo, Since: now, Released: true, Followed: true, Deployed: true, Done: true}
		d = records.Delivery{Applied: own.Applied, Targets: append([]records.Target{self}, more...)}
	}
	return l.Advance(n, d)
}

// downstream lists the repos that take t's release up.
func (l Look) downstream(t records.Target, have []records.Target, now int64) ([]records.Target, error) {
	if t.Tag == "" {
		return nil, nil
	}
	gomod, err := l.Forge.File(t.Repo, t.Tag, "go.mod")
	if errors.Is(err, forgejo.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return l.takers(t.Repo, string(gomod), t.Tag, have, now)
}

// takers lists the Forgejo repos of repo's owner that take up version of the module gomod
// declares: each on the Go suite whose go.mod requires the module, as the suite's own
// take-up finds them (pipeline-templates' go/modules.mjs, PIPT-34), or, off the suites,
// whose own dispatch.yml names it.
func (l Look) takers(repo, gomod, version string, have []records.Target, now int64) ([]records.Target, error) {
	module := moduleLine.FindStringSubmatch(gomod)
	if module == nil {
		return nil, nil
	}
	repos, err := l.Forge.Repos(path.Dir(repo))
	if errors.Is(err, forgejo.ErrNotFound) {
		return nil, nil // a person's repos, not an organisation's: nothing bumps from them
	}
	if err != nil {
		return nil, err
	}
	var out []records.Target
	for _, r := range repos {
		taker := r.FullName
		if taker == repo || targeted(have, taker) {
			continue
		}
		e := readTopics(r.Topics)
		listed := len(e.Suites) > 0
		// A no-take-up repo's requirements move only by hand, as pipeline-templates' own
		// take-up has it (at-home-tools while it is taken apart, AHT-257).
		if listed && (!slices.Contains(e.Suites, "go") || slices.Contains(e.Topics, "no-take-up")) {
			continue
		}
		branch, err := l.Forge.DefaultBranch(taker)
		if err != nil {
			return nil, err
		}
		if listed {
			gomod, err := l.Forge.File(taker, branch, "go.mod")
			if errors.Is(err, forgejo.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if required(string(gomod), module[1]) != "" {
				out = append(out, records.Target{Repo: taker, Needs: module[1] + " " + version, ModPath: ".", QueueBumps: true, Since: now})
			}
			continue
		}
		bump, err := l.Forge.File(taker, branch, workflowDir+bumpWorkflow)
		if errors.Is(err, forgejo.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !names(string(bump), module[1]) {
			continue
		}
		modPath := "."
		if m := goModPath.FindStringSubmatch(string(bump)); m != nil {
			modPath = m[1]
		}
		out = append(out, records.Target{Repo: taker, Needs: module[1] + " " + version, ModPath: modPath, Since: now})
	}
	return out, nil
}

func targeted(have []records.Target, repo string) bool {
	for _, t := range have {
		if t.Repo == repo {
			return true
		}
	}
	return false
}

var (
	moduleLine = regexp.MustCompile(`(?m)^module\s+(\S+)`)
	goModPath  = regexp.MustCompile(`(?m)^\s*go-mod-path:\s*['"]?([^'"\s#]+)`)
)

// names says whether a workflow names module itself, not a longer path beginning with it.
func names(workflow, module string) bool {
	return regexp.MustCompile(`(^|[\s'"])` + regexp.QuoteMeta(module) + `($|[\s'",@])`).MatchString(workflow)
}

// required is the version a go.mod requires module at, "" for none.
func required(gomod, module string) string {
	m := regexp.MustCompile(`(?m)^\s*(?:require\s+)?` + regexp.QuoteMeta(module) + `\s+(v\S+)`).FindStringSubmatch(gomod)
	if m == nil {
		return ""
	}
	return m[1]
}

// atLeast compares release tags, vMAJOR.MINOR.PATCH and any further parts.
func atLeast(have, want string) bool {
	a, b := parts(have), parts(want)
	for i := range max(len(a), len(b)) {
		x, y := part(a, i), part(b, i)
		if x != y {
			return x > y
		}
	}
	return true
}

// parts is a version tag's numbers, as many as it has: v0.25.1.3 is four (AGT-29).
func parts(tag string) []int {
	tag = strings.TrimPrefix(tag, "v")
	tag, _, _ = strings.Cut(tag, "-")
	var out []int
	for _, p := range strings.Split(tag, ".") {
		n, _ := strconv.Atoi(p)
		out = append(out, n)
	}
	return out
}

// part is the i'th number of a version, 0 past its end: v1.2 is v1.2.0.
func part(v []int, i int) int {
	if i < len(v) {
		return v[i]
	}
	return 0
}

// InstalledRecord is at-update's record of the apps it installed on this PC,
// tools.json in %LOCALAPPDATA%'s at-update folder, which it rewrites after each install
// (AHT-231).
func InstalledRecord() (string, error) {
	local, err := os.UserCacheDir() // %LOCALAPPDATA%, as at-update reads it
	if err != nil {
		return "", err
	}
	return filepath.Join(local, "at-update", "tools.json"), nil
}

// ReadInstalled reads what is installed on this PC, by repo: at-update's record
// (InstalledRecord). A machine without one installs nothing.
func ReadInstalled() (map[string]Install, error) {
	file, err := InstalledRecord()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Install{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Install
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	out := map[string]Install{}
	for _, in := range list {
		out[in.Repo] = in
	}
	return out, nil
}
