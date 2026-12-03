package pr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// wipPrefixes are how Forgejo marks a draft: a title prefix.
var wipPrefixes = []string{"WIP:", "[WIP]"}

func isDraft(pr *forgejo.PR) bool {
	if pr.Draft {
		return true
	}
	for _, p := range wipPrefixes {
		if strings.HasPrefix(strings.ToUpper(pr.Title), p) {
			return true
		}
	}
	return false
}

// prState is GitHub's word for the PR's state, which the strip and callers use.
func prState(pr *forgejo.PR) string {
	switch {
	case pr.Merged:
		return "MERGED"
	case pr.State == "closed":
		return "CLOSED"
	}
	return "OPEN"
}

// conflicted is whether the branch conflicts with its base. Forgejo reports every WIP
// PR as not mergeable, conflict or none, so a draft's conflict can't be told.
func conflicted(pr *forgejo.PR) bool { return !pr.Mergeable && !isDraft(pr) }

func mergeable(pr *forgejo.PR) string {
	if isDraft(pr) {
		return "unknown (Forgejo says false for any draft)"
	}
	return strconv.FormatBool(pr.Mergeable)
}

// tally counts commit statuses the way the ready block does. Forgejo Actions reports
// each job as one status; "warning" is non-blocking, and "skipped" is a job whose own
// condition left it out.
func tally(statuses []forgejo.Status) (pending, failing, neutral int) {
	for _, s := range statuses {
		switch s.Status {
		case "pending":
			pending++
		case "success", "skipped":
		case "warning":
			neutral++
		default:
			failing++
		}
	}
	return
}

// abandoned marks a status that will never leave pending. tally counts it as failing.
const abandoned = "abandoned"

// blockedJob is how Forgejo describes a job waiting on its needs. A job that has been
// picked up or is ready to be says something else. Hard-coded there, not translated.
const blockedJob = "Blocked by required conditions"

var statusRun = regexp.MustCompile(`/actions/runs/(\d+)(/|$)`)

// pendingRun is the run number of a pending status, 0 for any other status or one that
// names no run, like a third party's.
func pendingRun(s forgejo.Status) int {
	if s.Status != "pending" {
		return 0
	}
	return runNumber(s)
}

// runNumber is the run number a status names, 0 for one that names no run of the commit's
// own repo: merge-queue's delivery status links a landing's batch run, which is
// pipeline-templates' (batchContext), never one of the repo whose commit it is on.
func runNumber(s forgejo.Status) int {
	if s.Context == batchContext {
		return 0
	}
	m := statusRun.FindStringSubmatch(s.TargetURL)
	if m == nil {
		return 0
	}
	run, _ := strconv.Atoi(m[1])
	return run
}

// blockedRuns is each run with a pending status on the commit, and whether every one of
// its pending statuses is a job blocked on its needs, so nothing in it is still going.
func blockedRuns(statuses []forgejo.Status) map[int]bool {
	runs := map[int]bool{}
	for _, s := range statuses {
		if run := pendingRun(s); run != 0 {
			blocked, seen := runs[run]
			runs[run] = (blocked || !seen) && s.Description == blockedJob
		}
	}
	return runs
}

// markAbandoned finds what a killed runner leaves behind: Forgejo fails the job but
// doesn't re-read what needs it, so those jobs stay blocked and their statuses pending.
// Only a run with nothing left but blocked jobs and something failed counts: a failed
// status of its own on the commit, or else the run's state. Forgejo 17 reads such a run
// as blocked, not failed, so the state alone misses it. runState answers for a run number.
func markAbandoned(statuses []forgejo.Status, runState func(run int) (string, error)) ([]forgejo.Status, error) {
	dead := blockedRuns(statuses)
	failed := map[int]bool{}
	for _, s := range statuses {
		if _, f, _ := tally([]forgejo.Status{s}); f > 0 {
			failed[runNumber(s)] = true
		}
	}
	for run, blocked := range dead {
		if blocked && !failed[run] {
			state, err := runState(run)
			if err != nil {
				return nil, err
			}
			dead[run] = state == "failure" || state == "cancelled"
		}
	}
	for i, s := range statuses {
		if dead[pendingRun(s)] {
			statuses[i].Status = abandoned
		}
	}
	return statuses, nil
}

// splitQueue takes merge-queue's own status out of a commit's statuses: it says where a
// queued PR is in line or why it stopped, and is never CI.
func splitQueue(statuses []forgejo.Status) (ci []forgejo.Status, queue *forgejo.Status) {
	for i, s := range statuses {
		if s.Context == forgejo.QueueContext {
			queue = &statuses[i]
		} else {
			ci = append(ci, s)
		}
	}
	return ci, queue
}

// headStatuses is the CI statuses on sha with the abandoned ones marked, so the wait, the
// read and pull-request ready's refusal all see the same thing, and merge-queue's status apart.
func headStatuses(c *forgejo.Client, repo, sha string) ([]forgejo.Status, *forgejo.Status, error) {
	statuses, err := c.Statuses(repo, sha)
	if err != nil {
		return nil, nil, err
	}
	ci, queue := splitQueue(statuses)
	ci, err = markAbandoned(ci, func(run int) (string, error) {
		r, err := lookupRun(c, repo, run)
		return r.Status, err
	})
	return ci, queue, err
}

// forgejoRead is read for a PR on the home Forgejo: the same fixed read and ready
// block, from Forgejo's API.
func forgejoRead(ref Ref, localDir string, w io.Writer) (ciResult, error) {
	c, err := forgejo.New()
	if err != nil {
		return ciResult{}, err
	}
	pr, err := c.PR(ref.Repo, ref.Number)
	if err != nil {
		return ciResult{}, err
	}
	behind := "?"
	if n, err := c.Behind(ref.Repo, pr.Base.Ref, pr.Head.SHA); err == nil {
		behind = strconv.Itoa(n)
	}
	reviews, err := c.Reviews(ref.Repo, ref.Number)
	if err != nil {
		return ciResult{}, err
	}
	decision := "NONE"
	var verdicts, requested []string
	for _, r := range reviews {
		switch r.State {
		case "APPROVED":
			decision = "APPROVED"
		case "REQUEST_CHANGES":
			decision = "CHANGES_REQUESTED"
		}
		if r.State != "PENDING" {
			verdicts = append(verdicts, r.User.Login+"="+r.State)
		}
	}
	for _, r := range pr.RequestedReviewers {
		requested = append(requested, r.Login)
	}

	fmt.Fprintf(w, "PR %s — %s\n", ref, pr.Title)
	fmt.Fprintf(w, "  %s\n", pr.HTMLURL)
	fmt.Fprintf(w, "  state=%s draft=%t review=%s head=%s (%s -> %s) behind=%s mergeable=%s\n",
		prState(pr), isDraft(pr), decision, short(pr.Head.SHA), pr.Head.Ref, pr.Base.Ref, behind, mergeable(pr))
	if len(verdicts) > 0 {
		fmt.Fprintf(w, "  reviews: %s\n", strings.Join(verdicts, ", "))
	}
	if len(requested) > 0 {
		fmt.Fprintf(w, "  review requested from: %s\n", strings.Join(requested, ", "))
	}

	statuses, queue, err := headStatuses(c, ref.Repo, pr.Head.SHA)
	if err != nil {
		return ciResult{}, err
	}
	slices.SortFunc(statuses, func(a, b forgejo.Status) int { return strings.Compare(a.Context, b.Context) })
	pending, failing, neutral := tally(statuses)
	scanners, scanBad := 0, 0
	fmt.Fprintf(w, "\nCHECKS (%d) on %s:\n", len(statuses), short(pr.Head.SHA))
	for _, s := range statuses {
		verdict := strings.ToUpper(s.Status)
		switch s.Status {
		case "warning":
			verdict = "WARNING (non-blocking; read the check)"
		case abandoned:
			verdict = "NEVER RAN"
		}
		if scanner.MatchString(s.Context) {
			scanners++
			if s.Status != "success" {
				scanBad++
			}
		}
		fmt.Fprintf(w, "  %-12s %s\n", verdict, s.Context)
	}
	if len(statuses) == 0 {
		fmt.Fprintln(w, "  none: no CI has reported on the head")
	}
	writeFailures(c, ref.Repo, statuses, w)
	if queue != nil {
		fmt.Fprintf(w, "  merge-queue: %s, %s\n", queue.Status, queue.Description)
	}

	var reviewComments, conversation []string
	for _, r := range reviews {
		cs, err := c.ReviewComments(ref.Repo, ref.Number, r.ID)
		if err != nil {
			return ciResult{}, err
		}
		for _, cm := range cs {
			reviewComments = append(reviewComments, fmt.Sprintf("  %s  %s:%d  %s", cm.User.Login, cm.Path, cm.Line, firstLine(cm.Body)))
		}
	}
	cs, err := c.Comments(ref.Repo, ref.Number)
	if err != nil {
		return ciResult{}, err
	}
	for _, cm := range cs {
		conversation = append(conversation, fmt.Sprintf("  %s  %s", cm.User.Login, firstLine(cm.Body)))
	}
	fmt.Fprintf(w, "\nREVIEW COMMENTS (%d):\n", len(reviewComments))
	for _, l := range last(reviewComments, 10) {
		fmt.Fprintln(w, l)
	}
	fmt.Fprintf(w, "CONVERSATION (%d):\n", len(conversation))
	for _, l := range last(conversation, 5) {
		fmt.Fprintln(w, l)
	}

	var s, d string
	switch {
	case pr.Merged:
		s, d = "merged", "merged "+clock(pr.MergedAt)
	case pr.State == "closed":
		s, d = "closed", "closed without merge"
	case pending > 0:
		s, d = "CI running", fmt.Sprintf("%d check(s) pending", pending)
	case failing > 0:
		s, d = "CI failed", fmt.Sprintf("%d check(s) failed", failing)
	case conflicted(pr):
		s, d = "conflict", "rebase onto "+pr.Base.Ref
	case isDraft(pr):
		s, d = "draft", draftDetail(len(statuses))
	case decision == "CHANGES_REQUESTED":
		s, d = "changes req.", "changes requested"
	case decision == "APPROVED":
		s, d = "APPROVED", "approved"
	default:
		s, d = "awaiting", "no review required"
	}
	if n, err := strconv.Atoi(behind); err == nil && n > 0 && pr.State == "open" {
		d = fmt.Sprintf("%s · %d behind %s", d, n, pr.Base.Ref)
	}
	read := fullRead{head: pr.Head.SHA, checks: forgejoChecks(statuses), opened: unix(pr.Created), merged: unix(pr.MergedAt), stages: readStages(c, ref.Repo, pr, statuses)}
	if queue != nil && queue.Status == "pending" && pr.State == "open" {
		// Where merge-queue has it ("2nd in line, behind #41: its title", linking #41); why
		// it stopped is the session's to hear from strip-owner, which reads whether that
		// still counts.
		d += " · " + queue.Description
		read.queue, read.ahead = queue.Description, queue.TargetURL
	}
	noteRead(ref, s, d, pr.Title, pr.HTMLURL, read)
	if pr.Merged {
		fmt.Fprintf(w, "\nmerged into %s as %s, %s\n", pr.Base.Ref, short(pr.MergeCommitSHA), clock(pr.MergedAt))
	} else {
		readyBlock(w, pr.Base.Ref, behind, pr.Head.Ref, localDir, len(statuses), failing, pending, neutral, scanners, scanBad, readyLines{})
	}
	return ciResult{Open: pr.State == "open", Failing: failing, Pending: pending}, nil
}

// forgejoCI is ciSource on Forgejo.
type forgejoCI struct {
	c    *forgejo.Client
	ref  Ref
	base string
}

func (f *forgejoCI) mark() (uint64, error) {
	var m records.Mark
	if err := records.Call("mark", f.ref.Repo, &m); err != nil {
		return 0, err
	}
	if !m.Listening {
		return 0, errors.New("strip-owner isn't listening for Forgejo's events: no ntfy token on this PC")
	}
	return m.Seq, nil
}

// pause waits for Forgejo's next event on the repo. With no check running there may be
// no event to come (a late check, or a repo that runs none), so it looks again after
// pollEvery; while one runs, its finishing is the event.
func (f *forgejoCI) pause(mark uint64, busy bool, deadline time.Time) error {
	wait := time.Until(deadline)
	if !busy {
		wait = min(wait, pollEvery)
	}
	seconds := int(wait.Seconds()) + 1
	return records.CallFor(wait+time.Minute, "wait", records.WaitRequest{Repo: f.ref.Repo, Seq: mark, Seconds: seconds}, nil)
}

func (f *forgejoCI) poll() (headChecks, error) {
	pr, err := f.c.PR(f.ref.Repo, f.ref.Number)
	if err != nil {
		return headChecks{}, err
	}
	f.base = pr.Base.Ref
	statuses, _, err := headStatuses(f.c, f.ref.Repo, pr.Head.SHA)
	if err != nil {
		return headChecks{}, err
	}
	pending, failing, neutral := tally(statuses)
	return headChecks{
		sha: pr.Head.SHA, title: pr.Title, url: pr.HTMLURL, total: len(statuses), busy: pending > 0,
		counts: fmt.Sprintf("pending=%d failing=%d warning=%d", pending, failing, neutral),
	}, nil
}

// expectsCI looks at the base as well as the head: Forgejo reads a PR's workflows from
// its head, so a head that dropped them runs nothing on a repo that does run CI.
func (f *forgejoCI) expectsCI(sha string) (bool, error) {
	var repo struct {
		HasActions bool `json:"has_actions"`
	}
	if err := f.c.Get("/repos/"+f.ref.Repo, &repo); err != nil {
		return false, err
	}
	if !repo.HasActions {
		return false, nil
	}
	for _, ref := range []string{sha, f.base} {
		if has, err := f.c.HasWorkflows(f.ref.Repo, ref); err != nil || has {
			return has, err
		}
	}
	return false, nil
}

func (f *forgejoCI) whyNoCI(sha string) string {
	if has, err := f.c.HasWorkflows(f.ref.Repo, sha); err == nil && !has {
		return "the head has no workflow files, and Forgejo reads a pull request's workflows from its head"
	}
	return "a path filter may be why"
}

// How long Land keeps asking. After a push to the base Forgejo rechecks every open PR
// against it, seconds of work (AHT-22), and refuses a merge until that ends. No event
// tells a client when it has, so the retry is the only route.
var (
	landTries = 10
	landEvery = 3 * time.Second
)

// Land squash-merges head and deletes the branch, and when it returns nil both are done.
// Forgejo refuses it while a required check hasn't passed.
func Land(c *forgejo.Client, ref Ref, head string) error {
	return land(c, ref, head, false)
}

// ForceLand is Land past required checks, whatever they say: pull-request merge, for "skip the
// checks" (AHT-58, AGENT-237). Only an admin's token may.
func ForceLand(c *forgejo.Client, ref Ref, head string) error {
	return land(c, ref, head, true)
}

func land(c *forgejo.Client, ref Ref, head string, force bool) error {
	for try := 1; ; try++ {
		err := c.Merge(ref.Repo, ref.Number, head, force)
		if !errors.Is(err, forgejo.ErrTryLater) {
			return err
		}
		if try == landTries {
			return fmt.Errorf("%w after %d tries: the branch conflicts with its base, or Forgejo is still checking it", err, try)
		}
		time.Sleep(landEvery)
	}
}

// landOrMerged is Land, except that a refusal on a PR that has merged some other way is
// no failure: it reports that as elsewhere. A refusal it can't read past stays the error.
func landOrMerged(c *forgejo.Client, ref Ref, head string) (elsewhere bool, err error) {
	err = Land(c, ref, head)
	if err == nil {
		return false, nil
	}
	if pr, readErr := c.PR(ref.Repo, ref.Number); readErr == nil && pr.Merged {
		return true, nil
	}
	return false, err
}

// forgejoReady is Ready for Forgejo. With AutoMerge, a PR into the default branch is
// handed over (Hand), as pull-request create hands one, so merge-queue lands it in its repo's order
// and strip-owner follows it to delivered: merging it here left a release that only runs
// when started unstarted (AHT-112). Handing over one already handed over asks merge-queue
// for a fresh look at it (RLAHT-3). Otherwise (a stacked PR, or AutoMerge off) it refuses unpushed
// local commits, brings the branch up to date with its base, waits for CI, refuses a
// failed check, drops the WIP prefix and, with AutoMerge, lands the verified head. That
// path ends on a read of the PR whatever the merge did, and a refused merge is its error
// unless the PR merged some other way meanwhile.
func forgejoReady(ref Ref, opt ReadyOptions, w io.Writer) error {
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	return readyOn(c, ref, opt, w, handOver)
}

func readyOn(c *forgejo.Client, ref Ref, opt ReadyOptions, w io.Writer, hand func(Ref) error) error {
	pr, err := c.PR(ref.Repo, ref.Number)
	if err != nil {
		return err
	}
	def, err := defaultBranch(c, ref.Repo)
	if err != nil {
		return err
	}
	toDefault := pr.Base.Ref == def
	switch state := prState(pr); {
	case state == "MERGED" && toDefault:
		return fmt.Errorf("%s is MERGED: pull-request merge %s follows it to its release", ref, pr.HTMLURL)
	case state != "OPEN":
		return fmt.Errorf("%s is %s", ref, state)
	}
	if opt.LocalDir != "" {
		if out, err := exec.Command("git", "-C", opt.LocalDir, "fetch", "-q", "origin", pr.Head.Ref).CombinedOutput(); err != nil {
			return fmt.Errorf("git fetch in %s: %s", opt.LocalDir, strings.TrimSpace(string(out)))
		}
		out, err := exec.Command("git", "-C", opt.LocalDir, "rev-list", "--count", "origin/"+pr.Head.Ref+"..HEAD").Output()
		if err != nil {
			return fmt.Errorf("git rev-list in %s: %v", opt.LocalDir, err)
		}
		if ahead := strings.TrimSpace(string(out)); ahead != "0" {
			return fmt.Errorf("%s has %s commit(s) not on origin/%s; push first", opt.LocalDir, ahead, pr.Head.Ref)
		}
	}
	act := func(what string, do func() error) error {
		if opt.DryRun {
			fmt.Fprintf(w, "would %s\n", what)
			return nil
		}
		return do()
	}
	dropWIP := func(pr *forgejo.PR) error {
		if !isDraft(pr) {
			return nil
		}
		title := pr.Title
		for _, p := range wipPrefixes {
			if strings.HasPrefix(strings.ToUpper(title), p) {
				title = strings.TrimSpace(title[len(p):])
			}
		}
		return act("drop the WIP prefix", func() error { return c.SetTitle(ref.Repo, ref.Number, title) })
	}
	if opt.AutoMerge && toDefault {
		if err := dropWIP(pr); err != nil {
			return err
		}
		if err := act("hand it to merge-queue", func() error { return hand(ref) }); err != nil {
			return fmt.Errorf("not handed over, so nothing lands it: %w", err)
		}
		if !opt.DryRun {
			fmt.Fprintln(w, "merge-queue lands this PR once CI passes, and strip-owner follows it to its release: nothing to wait for")
			sayHandedOff(w)
		}
		return nil
	}
	if behind, err := c.Behind(ref.Repo, pr.Base.Ref, pr.Head.SHA); err != nil {
		return err
	} else if behind > 0 {
		if err := act("update the branch from "+pr.Base.Ref, func() error { return updateBranch(c, ref.Repo, ref.Number, pr.Base.Ref) }); err != nil {
			return err
		}
		if !opt.DryRun {
			waitForHeadToMove(ref, pr.Head.SHA)
		}
	}
	if !opt.DryRun {
		if err := Watch(ref, "", 30*time.Minute, io.Discard); err != nil && !errors.Is(err, ErrNotGreen) {
			return err
		}
	}
	pr, err = c.PR(ref.Repo, ref.Number)
	if err != nil {
		return err
	}
	statuses, _, err := headStatuses(c, ref.Repo, pr.Head.SHA)
	if err != nil {
		return err
	}
	if err := requireSettledForgejoChecks(statuses); err != nil {
		return err
	}
	if err := dropWIP(pr); err != nil {
		return err
	}
	var landed error
	var elsewhere bool
	if opt.AutoMerge {
		landed = act("squash-merge the verified head and delete the branch", func() (err error) {
			elsewhere, err = landOrMerged(c, ref, pr.Head.SHA)
			return err
		})
	}
	if err := Status(ref, opt.LocalDir, w); err != nil {
		return errors.Join(landed, err)
	}
	if landed != nil {
		return fmt.Errorf("merge: %w", landed)
	}
	switch {
	case opt.DryRun:
	case elsewhere:
		fmt.Fprintf(w, "\nalready merged into %s while this waited: nothing left to run\n", pr.Base.Ref)
	case opt.AutoMerge:
		fmt.Fprintf(w, "\nlanded on %s, branch deleted: nothing left to run\n", pr.Base.Ref)
	default:
		fmt.Fprintln(w, "\nleft open: --no-auto-merge")
	}
	return nil
}

func requireSettledForgejoChecks(statuses []forgejo.Status) error {
	pending, failing, _ := tally(statuses)
	if len(statuses) == 0 || pending > 0 || failing > 0 {
		return fmt.Errorf("current head is not verified: checks=%d pending=%d failing=%d; not marking ready or merging", len(statuses), pending, failing)
	}
	return nil
}

// forgejoFresh is one pass over a Forgejo PR: record a merge or close, bring a branch
// behind its base up to date, flag a conflict. It reports whether the PR is still open.
// oursPrefix starts a fork's branch of our changes on an upstream version, such as
// nelsong6/forgejo-source's ours/v17.0.1: one commit per change, never a merge commit, which
// the fork's CI refuses (FORGEJO-75).
const oursPrefix = "ours/"

// updateBranch brings a pull request level with its base: the base merged in, except into an
// ours/ branch, whose commits are rebased onto it instead, as merge-queue does.
func updateBranch(c *forgejo.Client, repo string, n int, base string) error {
	if strings.HasPrefix(base, oursPrefix) {
		return c.Do("POST", fmt.Sprintf("/repos/%s/pulls/%d/update?style=rebase", repo, n), nil, nil)
	}
	return c.UpdateBranch(repo, n)
}

func forgejoFresh(ref Ref, w io.Writer, stamp func() string) bool {
	c, err := forgejo.New()
	if err != nil {
		fmt.Fprintf(w, "%s %s: %v, keeping\n", stamp(), ref, err)
		return true
	}
	pr, err := c.PR(ref.Repo, ref.Number)
	if err != nil {
		fmt.Fprintf(w, "%s %s: could not read, keeping\n", stamp(), ref)
		return true
	}
	switch prState(pr) {
	case "MERGED":
		note(ref, "merged", "merged as "+short(pr.MergeCommitSHA), pr.Title, pr.HTMLURL)
		fmt.Fprintf(w, "%s %s merged\n", stamp(), ref)
		return false
	case "CLOSED":
		note(ref, "closed", "closed without merge", pr.Title, pr.HTMLURL)
		fmt.Fprintf(w, "%s %s closed\n", stamp(), ref)
		return false
	}
	if isDraft(pr) {
		return true
	}
	if conflicted(pr) {
		fmt.Fprintf(w, "%s %s conflicts with %s: needs a rebase\n", stamp(), ref, pr.Base.Ref)
		note(ref, "conflict", "rebase onto "+pr.Base.Ref, pr.Title, pr.HTMLURL)
		return true
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if behind, err := c.Behind(ref.Repo, pr.Base.Ref, pr.Head.SHA); err == nil && behind > 0 {
		if err := c.Get("/repos/"+ref.Repo, &repo); err != nil || pr.Base.Ref != repo.DefaultBranch {
			fmt.Fprintf(w, "%s %s behind %s, stacked: left alone\n", stamp(), ref, pr.Base.Ref)
			return true
		}
		fmt.Fprintf(w, "%s %s behind %s: updating\n", stamp(), ref, pr.Base.Ref)
		if err := updateBranch(c, ref.Repo, ref.Number, pr.Base.Ref); err != nil {
			fmt.Fprintf(os.Stderr, "%s %s: %v\n", stamp(), ref, err)
			return true
		}
		fmt.Fprintf(w, "%s %s updated\n", stamp(), ref)
	}
	return true
}
