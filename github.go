package pr

import (
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// What a GitHub PR's read prints past its checks comes from what the PR carries. A repo
// that runs Wiz gets every inline finding with its rule, resource, severity, location
// and disposition, nothing summarised into a count: hand-rolled `gh pr checks` loops
// summarised neutral checks away, and PRs went out with findings nobody had read. A
// repo whose CI posts the Claude Code Security Review or Terraform plan comments gets
// those too. A repo with none of it reads as before.
//
// A finding's disposition is read from its review thread: a reply naming an ISEC ticket,
// or "closed by code change" (the Wiz bot resolved the thread after scanning the current
// head and a "Code change:" reply names the change). Linear decides which ticket settles
// a rule: a finding with neither is looked up there by rule id (linear.go), and the
// ticket that names it is printed with what to reply.

const wizCheck = "Wiz IaC Scanner"

var (
	wizSeverityRE = regexp.MustCompile(`(?i)alt="(Critical|High|Medium|Low|Info|Informational)"`)
	wizRuleRE     = regexp.MustCompile("\\*\\*`([^`]+)`\\*\\*")
	wizResourceRE = regexp.MustCompile("on resource `([^`]+)`")
	wizRuleIDRE   = regexp.MustCompile(`(?i)Rule ID:\s*(\S+)`)
	// Every Wiz comment ends with a marker naming its rule, whatever the finding's layout.
	wizMarkerRE = regexp.MustCompile(`<!-- WizRule-[A-Za-z]+-([^ >]+) -->`)
	// A SAST or data finding has no backticked rule name: the kind sits after the
	// severity badge and the title is the first bold text; a SAST title is followed by its
	// CWE, which stands in for the rule id when nothing else names one.
	wizKindRE    = regexp.MustCompile(`&ensp;([A-Za-z ]+?)\s*(?:\n|$)`)
	wizTitleRE   = regexp.MustCompile("\\*\\*([^*`\n]+?)\\*\\*(?:\\s*\\((CWE-\\d+)\\))?")
	wizBotRE     = regexp.MustCompile(`^wiz-[0-9a-f]+\[bot\]$`)
	wizSummaryRE = regexp.MustCompile(`&ensp;([A-Za-z ]+?) \| ([^|\n]+?) \|`)
	isecRE       = regexp.MustCompile(`ISEC-\d+`)
	claudeGateRE = regexp.MustCompile(`\*\*Gate:\*\*\s*(\w+)`)
	claudeRowRE  = regexp.MustCompile(`(?m)^\|\s*(CRITICAL|HIGH|MEDIUM|LOW|INFO)\s*\|\s*([^|]+?)\s*\|\s*(.+?)\s*\|$`)
	planKeyRE    = regexp.MustCompile(`<!-- terraform-plan-report:([^ ]+) -->`)
	planNameRE   = regexp.MustCompile("\\*\\*Terraform plan\\*\\*\\s*`([^`]+)`")
	planDiffRE   = regexp.MustCompile(`(?m)^[+!~@#-].*$`)
	planLinkRE   = regexp.MustCompile(`\((https://backstage[^)]+)\)`)
	planLegacyRE = regexp.MustCompile(`Plan: \d+ to (?:add|import).*`)
	htmlTagRE    = regexp.MustCompile(`<[^>]+>`)
	// A persona team's slug carries the org's prefix; the strip names the persona.
	personaPrefix = regexp.MustCompile(`^@?(stellarus-dev/)?(stlr-persona-)?`)
)

type reviewComment struct {
	ID           int64  `json:"id"`
	Body         string `json:"body"`
	Path         string `json:"path"`
	Line         *int   `json:"line"`
	OriginalLine *int   `json:"original_line"`
	InReplyTo    int64  `json:"in_reply_to_id"`
	User         user   `json:"user"`
}

type issueComment struct {
	User user
	Body string
}

type wizFinding struct {
	id                             int64
	severity, rule, resource, path string
	line                           int
	ruleID                         string
}

type threadState struct {
	resolved, outdated bool
	resolvedBy         string
}

// githubPR is what a read takes from `gh pr view`.
type githubPR struct {
	Title, URL, State string
	IsDraft           bool   `json:"isDraft"`
	ReviewDecision    string `json:"reviewDecision"`
	AutoMergeRequest  any    `json:"autoMergeRequest"`
	HeadRefOid        string `json:"headRefOid"`
	HeadRefName       string `json:"headRefName"`
	BaseRefName       string `json:"baseRefName"`
	MergedAt          string `json:"mergedAt"`
	CreatedAt         string `json:"createdAt"`
	Reviews           []struct {
		Author user
		State  string
	} `json:"reviews"`
	ReviewRequests []struct{ Login, Slug, Name string } `json:"reviewRequests"`
	MergeCommit    *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
	Files []struct{ Path string } `json:"files"`
}

// githubRead is read on GitHub. lookup sends a finding with no disposition to Linear;
// strip-owner's own reads leave it off.
func githubRead(ref Ref, localDir string, lookup bool, w io.Writer) (ciResult, error) {
	owner, name, _ := strings.Cut(ref.Repo, "/")
	var pr githubPR
	if err := ghJSON(&pr, "pr", "view", ref.n(), "--repo", ref.Repo, "--json",
		"title,url,state,isDraft,reviewDecision,autoMergeRequest,headRefOid,headRefName,baseRefName,mergedAt,createdAt,mergeCommit,reviews,reviewRequests,files"); err != nil {
		return ciResult{}, err
	}
	sha, err := checkSHA(pr.HeadRefOid)
	if err != nil {
		return ciResult{}, err
	}
	for _, b := range []string{pr.HeadRefName, pr.BaseRefName} {
		if err := checkBranch(b); err != nil {
			return ciResult{}, err
		}
	}
	auto := pr.AutoMergeRequest != nil
	behind := "?"
	var compare struct {
		BehindBy int `json:"behind_by"`
	}
	if ghJSON(&compare, "api", fmt.Sprintf("repos/%s/compare/%s...%s", ref.Repo, pr.BaseRefName, sha)) == nil {
		behind = strconv.Itoa(compare.BehindBy)
	}
	review := pr.ReviewDecision
	if review == "" {
		review = "NONE"
	}

	fmt.Fprintf(w, "PR %s #%d — %s\n", ref.Repo, ref.Number, pr.Title)
	fmt.Fprintf(w, "  %s\n", pr.URL)
	fmt.Fprintf(w, "  state=%s draft=%t review=%s autoMerge=%t head=%s (%s -> %s) behind=%s\n",
		pr.State, pr.IsDraft, review, auto, short(sha), pr.HeadRefName, pr.BaseRefName, behind)
	var reviews, requested []string
	for _, r := range pr.Reviews {
		if !botReviewer.MatchString(r.Author.Login) {
			reviews = append(reviews, r.Author.Login+"="+r.State)
		}
	}
	for _, r := range pr.ReviewRequests {
		requested = append(requested, firstOf(r.Login, r.Slug, r.Name))
	}
	if len(reviews) > 0 {
		fmt.Fprintf(w, "  reviews: %s\n", strings.Join(reviews, ", "))
	}
	if len(requested) > 0 {
		fmt.Fprintf(w, "  review requested from: %s\n", strings.Join(requested, ", "))
	}
	var files []string
	for _, f := range pr.Files {
		files = append(files, f.Path)
	}
	rows, owed, rules := requiredReviews(owner, name, pr, files)
	fmt.Fprintln(w, "\nREQUIRED REVIEWS:")
	for _, r := range rows {
		fmt.Fprintln(w, r)
	}

	var all []checkRun
	if err := ghPages(func(p struct {
		CheckRuns []checkRun `json:"check_runs"`
	}) {
		all = append(all, p.CheckRuns...)
	}, fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=100", ref.Repo, sha)); err != nil {
		return ciResult{}, err
	}
	runs := newestRuns(all)
	slices.SortFunc(runs, func(a, b checkRun) int { return strings.Compare(a.Name, b.Name) })
	var combined struct {
		Statuses []struct{ State, Context string } `json:"statuses"`
	}
	if err := ghJSON(&combined, "api", fmt.Sprintf("repos/%s/commits/%s/status", ref.Repo, sha)); err != nil {
		return ciResult{}, err
	}
	pending, failing, neutral, scanners, scanBad := 0, 0, 0, 0, 0
	var failed []string
	wizRuns, wizScannedHead := false, false
	checks := len(runs) + len(combined.Statuses)
	fmt.Fprintf(w, "\nCHECKS (%d) on %s:\n", checks, short(sha))
	for _, r := range runs {
		bad := 0
		var verdict string
		if r.Status != "completed" {
			verdict, bad = strings.ToUpper(r.Status), 1
			pending++
		} else {
			verdict = strings.ToUpper(r.Conclusion)
			switch verdict {
			case "SUCCESS", "SKIPPED":
			case "NEUTRAL":
				verdict = "NEUTRAL (non-blocking findings; read the check)"
				neutral++
			default:
				failing++
				failed = append(failed, r.Name)
				bad = 1
			}
		}
		if scanner.MatchString(r.Name) {
			scanners++
			scanBad += bad
		}
		if strings.HasPrefix(r.Name, "Wiz ") {
			wizRuns = true
		}
		if r.Name == wizCheck {
			wizScannedHead = r.Status == "completed"
		}
		fmt.Fprintf(w, "  %-12s %s\n", verdict, r.Name)
	}
	for _, s := range combined.Statuses {
		fmt.Fprintf(w, "  %-12s %s (commit status)\n", strings.ToUpper(s.State), s.Context)
		switch s.State {
		case "pending":
			pending++
		case "success":
		default:
			failing++
			failed = append(failed, s.Context)
		}
	}
	if checks == 0 {
		fmt.Fprintln(w, "  none: no CI has reported on the head")
	}

	var comments []reviewComment
	if err := ghPages(func(p []reviewComment) { comments = append(comments, p...) },
		fmt.Sprintf("repos/%s/pulls/%d/comments?per_page=100", ref.Repo, ref.Number)); err != nil {
		return ciResult{}, err
	}
	var conversation []issueComment
	if err := ghPages(func(p []issueComment) { conversation = append(conversation, p...) },
		fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100", ref.Repo, ref.Number)); err != nil {
		return ciResult{}, err
	}

	findings, replies, ignores := wizFindings(comments)
	var open []int64
	var lookupErr error
	if wizRuns || len(findings) > 0 {
		threads := map[int64]threadState{}
		if len(findings) > 0 {
			if threads, err = reviewThreads(owner, name, ref.Number); err != nil {
				return ciResult{}, err
			}
		}
		open, lookupErr = printWiz(w, sha, findings, replies, ignores, threads, wizScannedHead, lookup)
		for _, c := range conversation {
			if !strings.Contains(c.Body, "Wiz Scan Summary") {
				continue
			}
			var cells []string
			for _, m := range wizSummaryRE.FindAllStringSubmatch(c.Body, -1) {
				cells = append(cells, strings.TrimSpace(m[1])+"="+orElse(strings.TrimSpace(htmlTagRE.ReplaceAllString(m[2], "")), "-"))
			}
			if len(cells) > 0 {
				fmt.Fprintf(w, "  scan summary: %s\n", strings.Join(cells, ", "))
			}
		}
	}

	gate := ""
	var claudeFindings [][]string
	for _, c := range conversation {
		if strings.Contains(c.Body, "claude-code-security-review-summary") {
			gate = "?"
			if m := claudeGateRE.FindStringSubmatch(c.Body); m != nil {
				gate = m[1]
			}
			claudeFindings = claudeRowRE.FindAllStringSubmatch(c.Body, -1)
		}
	}
	// The gate is an org-required workflow wherever Wiz runs, so there no comment yet is
	// worth saying; elsewhere it is no gate at all.
	if gate != "" || wizRuns {
		fmt.Fprintf(w, "\nCLAUDE SECURITY REVIEW: gate=%s\n", orElse(gate, "no comment yet"))
		for _, f := range claudeFindings {
			fmt.Fprintf(w, "  %-8s %s  %s\n", f[1], f[2], htmlTagRE.ReplaceAllString(f[3], ""))
		}
	}
	plan := printPlans(w, conversation, wizRuns)

	var other, said []string
	for _, c := range comments {
		if wizBotRE.MatchString(c.User.Login) {
			continue
		}
		other = append(other, fmt.Sprintf("  %s  %s:%d  %s", c.User.Login, c.Path, lineOf(c), firstLine(c.Body)))
	}
	for _, c := range conversation {
		if c.User.Type != "Bot" {
			said = append(said, fmt.Sprintf("  %s  %s", c.User.Login, firstLine(c.Body)))
		}
	}
	fmt.Fprintf(w, "\nREVIEW COMMENTS (%d):\n", len(other))
	for _, c := range last(other, 10) {
		fmt.Fprintln(w, c)
	}
	fmt.Fprintf(w, "CONVERSATION (%d):\n", len(said))
	for _, c := range last(said, 5) {
		fmt.Fprintln(w, c)
	}

	s, d := githubState(pr, pending, failing, len(open), gate, len(claudeFindings), checks, owed)
	if n, err := strconv.Atoi(behind); err == nil && n > 0 && pr.State == "OPEN" {
		d = fmt.Sprintf("%s · %d behind %s", d, n, pr.BaseRefName)
	}
	read := fullRead{head: sha, checks: githubChecks(runs), opened: unix(pr.CreatedAt), merged: unix(pr.MergedAt)}
	if pr.State == "MERGED" && pr.MergeCommit != nil {
		read.stages = githubStages(ref.Repo, pr.MergeCommit.Oid, unix(pr.MergedAt))
	}
	noteRead(ref, s, d, pr.Title, pr.URL, read)

	more := readyLines{}
	if wizRuns || gate != "" {
		clean := gate == "PASS" && failing == 0 && len(open) == 0 && len(claudeFindings) == 0
		more.security = fmt.Sprintf("%t   # claude gate=%s wiz findings without a disposition=%d", clean, orElse(gate, "none"), len(open))
	}
	if rules || pr.ReviewDecision != "" {
		more.reviews = reviewsLine(pr.ReviewDecision, owed)
	}
	readyBlock(w, pr.BaseRefName, behind, pr.HeadRefName, localDir, checks, failing, pending, neutral, scanners, scanBad, more)
	ci := ciResult{Open: pr.State == "OPEN", Failing: failing, Failed: failed, Pending: pending, OpenFindings: open, Plan: plan, Checks: checks}
	if lookupErr != nil {
		return ci, fmt.Errorf("a finding with no disposition wasn't looked up in Linear: %w", lookupErr)
	}
	return ci, nil
}

// reviewsLine is the ready block's required reviews: a team the rulesets still owe, and
// otherwise GitHub's own decision, which is the only read of a code owner's approval
// and the approval count.
func reviewsLine(decision string, owed []string) string {
	switch {
	case len(owed) > 0:
		return "false   # owed: " + strings.Join(owed, ", ")
	case decision == "REVIEW_REQUIRED", decision == "CHANGES_REQUESTED":
		return "false   # GitHub's review decision is " + decision + "; see REQUIRED REVIEWS"
	}
	return "true   # no required approval outstanding"
}

// githubState names the one state a PR is in, with its detail, in the order the read
// runs: merged or closed, then checks, then scanners, then draft, then the review
// decision. Whether auto-merge is armed is detail, never state (the Mac's lesson: a tick
// with nobody approved misleads).
func githubState(pr githubPR, pending, failing, openFindings int, gate string, claudeFindings, checks int, owed []string) (string, string) {
	auto := pr.AutoMergeRequest != nil
	switch {
	case pr.State == "MERGED":
		return "merged", "merged " + clock(pr.MergedAt)
	case pr.State == "CLOSED":
		return "closed", "closed without merge"
	case pending > 0:
		return "CI running", fmt.Sprintf("%d check(s) pending", pending)
	case failing > 0:
		return "CI failed", fmt.Sprintf("%d check(s) failed", failing)
	case openFindings > 0:
		return fmt.Sprintf("wiz %d", openFindings), "no disposition yet"
	case gate != "" && gate != "PASS", claudeFindings > 0:
		return "claude review", "gate=" + orElse(gate, "none")
	case pr.IsDraft:
		return "draft", draftDetail(checks) + iff(len(owed) > 0, "; needs "+strings.Join(owed, ", "), "")
	case pr.ReviewDecision == "CHANGES_REQUESTED":
		latest := map[string]string{}
		var order []string
		for _, r := range pr.Reviews {
			if _, ok := latest[r.Author.Login]; !ok {
				order = append(order, r.Author.Login)
			}
			latest[r.Author.Login] = r.State
		}
		var who []string
		for _, a := range order {
			if latest[a] == "CHANGES_REQUESTED" {
				who = append(who, a)
			}
		}
		return "changes req.", orElse(strings.Join(who, ", "), "a reviewer") + " requested changes"
	case pr.ReviewDecision == "APPROVED":
		return "APPROVED", iff(auto, "auto-merge armed", "not armed")
	}
	var requested []string
	for _, r := range pr.ReviewRequests {
		requested = append(requested, personaPrefix.ReplaceAllString(firstOf(r.Slug, r.Login, r.Name), ""))
	}
	var detail string
	switch {
	case len(requested) > 0:
		detail = strings.Join(requested, ", ")
	case len(owed) > 0:
		detail = strings.Join(owed, ", ")
	case pr.ReviewDecision == "REVIEW_REQUIRED":
		detail = "a code owner"
	default:
		detail = "no review required"
	}
	if auto {
		detail = "armed · " + detail
	}
	return "awaiting", detail
}

// wizFindings sorts the PR's review comments into Wiz's findings, the replies under
// each, and which carry #wiz_ignore.
func wizFindings(comments []reviewComment) ([]wizFinding, map[int64][]string, map[int64]bool) {
	var findings []wizFinding
	replies, ignores := map[int64][]string{}, map[int64]bool{}
	for _, c := range comments {
		if c.InReplyTo != 0 {
			replies[c.InReplyTo] = append(replies[c.InReplyTo], c.Body)
			if strings.Contains(c.Body, "#wiz_ignore") {
				ignores[c.InReplyTo] = true
			}
			continue
		}
		if strings.Contains(strings.ToLower(c.User.Login), "wiz") {
			findings = append(findings, parseWiz(c))
		}
	}
	slices.SortFunc(findings, func(a, b wizFinding) int {
		if a.severity != b.severity {
			return strings.Compare(a.severity, b.severity)
		}
		if a.path != b.path {
			return strings.Compare(a.path, b.path)
		}
		return a.line - b.line
	})
	return findings, replies, ignores
}

// printWiz prints every finding with its disposition, and the process for one with
// none. It returns the comment ids of those with none.
//
// Closed by code change is three facts together: the Wiz bot itself resolved the thread
// (a human resolve is nothing), the scanner has run on the current head (a later push
// can bring the finding back), and a reply on the thread names the change (the scanner
// losing sight of a block is not the same as fixing it). Outdated is not a fourth fact:
// a fix that edits the flagged line always outdates the thread.
func printWiz(w io.Writer, sha string, findings []wizFinding, replies map[int64][]string, ignores map[int64]bool,
	threads map[int64]threadState, scannedHead, lookup bool) ([]int64, error) {
	fmt.Fprintf(w, "\nWIZ FINDINGS (%d):\n", len(findings))
	lookups := map[string][]linearIssue{}
	var open []int64
	var lookupErr error
	notSignedIn := false
	for _, f := range findings {
		t := threads[f.id]
		codeChange := ""
		for _, r := range replies[f.id] {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(r)), "code change:") {
				if t.resolved && wizBotRE.MatchString(t.resolvedBy) && scannedHead {
					first, _, _ := strings.Cut(strings.TrimSpace(r), "\n")
					codeChange = truncate(first, 90)
				}
				break
			}
		}
		tickets := uniqueSorted(isecRE, replies[f.id])
		var disposition string
		unsettled := false
		switch {
		case len(tickets) > 0:
			disposition = "request to Security on record: " + strings.Join(tickets, ", ")
		case codeChange != "":
			disposition = fmt.Sprintf("closed by code change: Wiz resolved it after its scan on %s; reply: %s", short(sha), codeChange)
		case ignores[f.id]:
			disposition, unsettled = "ignored by #wiz_ignore reply (needs an ISEC ticket in the reply to count)", true
		case t.resolved:
			disposition, unsettled = fmt.Sprintf("thread resolved by %s with no ticket and no 'Code change:' reply: NOT a disposition", orElse(t.resolvedBy, "someone")), true
		default:
			disposition, unsettled = "NONE ON RECORD", true
		}
		if unsettled {
			open = append(open, f.id)
		}
		fmt.Fprintf(w, "  %-8s %s\n", f.severity, f.rule)
		fmt.Fprintf(w, "           on %s  at %s:%d  rule %s%s\n", f.resource, f.path, f.line, f.ruleID, iff(t.outdated, "  [outdated]", ""))
		fmt.Fprintf(w, "           disposition: %s\n", disposition)
		if !unsettled || f.ruleID == "?" || !lookup {
			continue
		}
		issues, ok := lookups[f.ruleID]
		if !ok {
			var err error
			if issues, err = linearSearch(f.ruleID); err != nil {
				// The read goes on: every finding is still printed. Not being signed in is a
				// normal way to run (the person or their agent searches instead); anything
				// else is reported in the exit.
				notSignedIn = errors.Is(err, ErrLinearNotSignedIn)
				if !notSignedIn {
					lookupErr = err
				}
			}
			lookups[f.ruleID] = issues
		}
		switch {
		case notSignedIn:
			fmt.Fprintf(w, "           Linear: search Linear for rule %s; the ticket that names it is the disposition (pull-request linear login does this for you)\n", f.ruleID)
		case lookupErr != nil && len(issues) == 0:
			fmt.Fprintf(w, "           Linear: not looked up; %v\n", lookupErr)
		case len(issues) == 0:
			fmt.Fprintf(w, "           Linear: no ticket names rule %s\n", f.ruleID)
		}
		for _, is := range issues {
			fmt.Fprintf(w, "           Linear: %s (%s) %s\n", is.Identifier, is.State, is.Title)
			fmt.Fprintf(w, "             %s\n", is.URL)
			fmt.Fprintf(w, "             reply %s on this thread to record it\n", is.Identifier)
		}
	}
	if len(open) > 0 {
		fmt.Fprint(w, wizProcess)
		ids := make([]string, len(open))
		for i, id := range open {
			ids[i] = strconv.FormatInt(id, 10)
		}
		fmt.Fprintf(w, "  open finding comment ids: %s\n", strings.Join(ids, " "))
	}
	return open, lookupErr
}

const wizProcess = `  PROCESS for a finding with no disposition; one decision per rule and cause:
    1. Find the ticket that SETTLES it: it names this Wiz finding (rule id, short id or name) and reaches
       a conclusion. Linear is the source of truth; the lookup above is by rule id. A ticket that only
       touches the topic, or is open without a conclusion, does not settle it.
    2. A settling ticket IS the disposition: apply its conclusion and reply on every occurrence with its
       reference ('Code change: …' or 'ISEC-<n>').
    3. No ticket: the decision is Security's. Read the rule's record, write the facts and the platform's
       lean, file it on ISEC with the rule id in the body, and reply 'ISEC-<n>' on every occurrence (earlier
       open ones included). The finding does not block: the PR merges ahead of Security's decision and
       nothing of theirs is bypassed.
    4. Merge only when every Wiz thread carries a disposition.
`

// printPlans prints each Terraform plan comment's summary, newest per key, and returns
// the newest plan's Backstage link.
func printPlans(w io.Writer, conversation []issueComment, always bool) string {
	var lines []string
	seen := map[string]bool{}
	link := ""
	for i := len(conversation) - 1; i >= 0; i-- {
		body := conversation[i].Body
		if m := planKeyRE.FindStringSubmatch(body); m != nil && !seen[m[1]] {
			seen[m[1]] = true
			name := ""
			if nm := planNameRE.FindStringSubmatch(body); nm != nil {
				name = nm[1]
			}
			var diff []string
			for _, d := range planDiffRE.FindAllString(body, -1) {
				diff = append(diff, strings.TrimSpace(strings.Trim(d, "@ ")))
			}
			line := fmt.Sprintf("  [%s] %s: %s", m[1], name, strings.Join(diff, "; "))
			if strings.Contains(strings.ToLower(body), "no changes") {
				line += " — no changes"
			}
			lines = append(lines, line)
			if l := planLinkRE.FindStringSubmatch(body); l != nil {
				lines = append(lines, "    "+l[1])
				if link == "" {
					link = l[1]
				}
			}
		}
		if m := planLegacyRE.FindString(body); m != "" && !seen["legacy"] {
			seen["legacy"] = true
			lines = append(lines, "  "+m)
		}
	}
	if len(lines) == 0 && !always {
		return ""
	}
	fmt.Fprintln(w, "\nPLAN:")
	if len(lines) == 0 {
		fmt.Fprintln(w, "  no plan comment")
	}
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	return link
}

func parseWiz(c reviewComment) wizFinding {
	f := wizFinding{id: c.ID, severity: "?", resource: "?", ruleID: "?", path: c.Path, line: lineOf(c)}
	if m := wizSeverityRE.FindStringSubmatch(c.Body); m != nil {
		f.severity = strings.ToUpper(m[1])
	}
	if m := wizResourceRE.FindStringSubmatch(c.Body); m != nil {
		f.resource = m[1]
	}
	if m := wizMarkerRE.FindStringSubmatch(c.Body); m != nil {
		f.ruleID = m[1]
	} else if m := wizRuleIDRE.FindStringSubmatch(c.Body); m != nil {
		f.ruleID = m[1]
	}
	if m := wizRuleRE.FindStringSubmatch(c.Body); m != nil {
		f.rule = html.UnescapeString(m[1])
		return f
	}
	kind, title := "", ""
	if m := wizKindRE.FindStringSubmatch(c.Body); m != nil {
		kind = strings.TrimSuffix(strings.TrimSpace(m[1]), " Finding")
	}
	if m := wizTitleRE.FindStringSubmatch(c.Body); m != nil {
		title = strings.TrimSpace(html.UnescapeString(m[1]))
		if f.ruleID == "?" && m[2] != "" {
			f.ruleID = m[2]
		}
	}
	switch {
	case kind != "" && title != "":
		f.rule = kind + ": " + title
	case title != "":
		f.rule = title
	default:
		first, _, _ := strings.Cut(c.Body, "\n")
		f.rule = truncate(htmlTagRE.ReplaceAllString(first, ""), 120)
	}
	return f
}

func lineOf(c reviewComment) int {
	switch {
	case c.Line != nil:
		return *c.Line
	case c.OriginalLine != nil:
		return *c.OriginalLine
	}
	return 0
}

// reviewThreads maps each thread's first comment id to its resolution.
func reviewThreads(owner, repo string, n int) (map[int64]threadState, error) {
	const q = `query($owner:String!,$repo:String!,$n:Int!,$after:String){
      repository(owner:$owner,name:$repo){ pullRequest(number:$n){
        reviewThreads(first:100, after:$after){
          pageInfo{hasNextPage endCursor}
          nodes{ isResolved isOutdated resolvedBy{login} comments(first:1){nodes{databaseId}} }
        } } } }`
	out := map[int64]threadState{}
	after := ""
	for {
		args := []string{"api", "graphql", "-f", "query=" + q, "-F", "owner=" + owner, "-F", "repo=" + repo, "-F", "n=" + strconv.Itoa(n)}
		if after != "" {
			args = append(args, "-F", "after="+after)
		}
		var resp struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						ReviewThreads struct {
							PageInfo struct {
								HasNextPage bool   `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
							Nodes []struct {
								IsResolved bool `json:"isResolved"`
								IsOutdated bool `json:"isOutdated"`
								ResolvedBy *struct {
									Login string `json:"login"`
								} `json:"resolvedBy"`
								Comments struct {
									Nodes []struct {
										DatabaseID int64 `json:"databaseId"`
									} `json:"nodes"`
								} `json:"comments"`
							} `json:"nodes"`
						} `json:"reviewThreads"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := ghJSON(&resp, args...); err != nil {
			return nil, err
		}
		threads := resp.Data.Repository.PullRequest.ReviewThreads
		for _, t := range threads.Nodes {
			if len(t.Comments.Nodes) == 0 {
				continue
			}
			s := threadState{resolved: t.IsResolved, outdated: t.IsOutdated}
			if t.ResolvedBy != nil {
				s.resolvedBy = t.ResolvedBy.Login
			}
			out[t.Comments.Nodes[0].DatabaseID] = s
		}
		if !threads.PageInfo.HasNextPage {
			return out, nil
		}
		if !cursorRE.MatchString(threads.PageInfo.EndCursor) {
			return nil, fmt.Errorf("not a page cursor: %q", threads.PageInfo.EndCursor)
		}
		after = threads.PageInfo.EndCursor
	}
}

// branchRule is one rule a ruleset puts on a branch.
type branchRule struct {
	Type       string `json:"type"`
	Parameters struct {
		RequiredApprovingReviewCount int  `json:"required_approving_review_count"`
		RequireCodeOwnerReview       bool `json:"require_code_owner_review"`
		RequiredReviewers            []struct {
			FilePatterns     []string `json:"file_patterns"`
			MinimumApprovals int      `json:"minimum_approvals"`
			Reviewer         struct {
				ID int64 `json:"id"`
			} `json:"reviewer"`
		} `json:"required_reviewers"`
	} `json:"parameters"`
}

// requiredReviews says who must approve, from the base branch's rulesets and CODEOWNERS.
// Review requests say nothing: GitHub requests nobody while a PR is a draft, and a
// ruleset's required reviewers (a team that must approve on matching paths) never appear
// there at all. It returns the rows to print, the team slugs still owed, and whether the
// base has a pull request rule at all.
func requiredReviews(owner, repo string, pr githubPR, files []string) (rows, owed []string, rules bool) {
	var list []branchRule
	if ghJSON(&list, "api", "repos/"+owner+"/"+repo+"/rules/branches/"+pr.BaseRefName) != nil {
		return []string{"  (ruleset unreadable)"}, nil, false
	}
	i := slices.IndexFunc(list, func(r branchRule) bool { return r.Type == "pull_request" })
	if i < 0 {
		return []string{"  none (no pull_request rule on " + pr.BaseRefName + ")"}, nil, false
	}
	params := list[i].Parameters
	approvedBy := map[string]bool{}
	for _, r := range pr.Reviews {
		if r.State == "APPROVED" {
			approvedBy[r.Author.Login] = true
		}
	}
	rows = append(rows, fmt.Sprintf("  base %s: %d approving review(s)%s", pr.BaseRefName, params.RequiredApprovingReviewCount,
		iff(params.RequireCodeOwnerReview, ", code owner review required", "")))
	if len(params.RequiredReviewers) > 0 {
		teams := map[int64]string{}
		ghPages(func(p []struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
		}) {
			for _, t := range p {
				teams[t.ID] = t.Slug
			}
		}, "orgs/"+owner+"/teams?per_page=100")
		for _, rr := range params.RequiredReviewers {
			hit := false
			for _, f := range files {
				for _, pat := range rr.FilePatterns {
					if globMatch(pat, f) {
						hit = true
					}
				}
			}
			if !hit {
				continue
			}
			slug := orElse(teams[rr.Reviewer.ID], strconv.FormatInt(rr.Reviewer.ID, 10))
			status := "approval unknown (members unreadable)"
			if !slugRE.MatchString(slug) {
				status = fmt.Sprintf("approval unknown (not a team slug: %q)", slug)
			} else {
				if members, ok := teamMembers(owner, slug); ok {
					status = "owes approval"
					if slices.ContainsFunc(members, func(m string) bool { return approvedBy[m] }) {
						status = "APPROVED"
					}
				}
			}
			if status != "APPROVED" {
				owed = append(owed, slug)
			}
			rows = append(rows, fmt.Sprintf("  %s must approve (%d) on %s: %s", slug, max(rr.MinimumApprovals, 1), strings.Join(rr.FilePatterns, ", "), status))
		}
	}
	if params.RequireCodeOwnerReview {
		rows = append(rows, codeOwnerRows(owner, repo, pr.BaseRefName, files, approvedBy, pr.ReviewDecision)...)
	}
	return rows, owed, true
}

// globMatch is a ruleset file pattern's fnmatch: * and ? stay within a path segment and
// ** crosses them, which path.Match can't express ("firewall-rules/**" never matched a
// file under firewall-rules/ncus/).
func globMatch(pat, name string) bool {
	var re strings.Builder
	re.WriteString("^")
	for i := 0; i < len(pat); i++ {
		switch {
		case strings.HasPrefix(pat[i:], "**/"):
			re.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(pat[i:], "**"):
			re.WriteString(".*")
			i++
		case pat[i] == '*':
			re.WriteString("[^/]*")
		case pat[i] == '?':
			re.WriteString("[^/]")
		default:
			re.WriteString(regexp.QuoteMeta(pat[i : i+1]))
		}
	}
	re.WriteString("$")
	m, err := regexp.MatchString(re.String(), name)
	return err == nil && m
}

func codeOwnerRows(owner, repo, base string, files []string, approvedBy map[string]bool, decision string) []string {
	var text string
	for _, p := range []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"} {
		raw, ok := ghOptional("api", "repos/"+owner+"/"+repo+"/contents/"+p+"?ref="+base, "--jq", ".content")
		if !ok {
			continue
		}
		if dec, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), "")); err == nil {
			text = string(dec)
			break
		}
	}
	if text == "" {
		return nil
	}
	type entry struct {
		pat string
		who []string
	}
	var entries []entry
	for _, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if fields := strings.Fields(line); len(fields) > 0 {
			entries = append(entries, entry{fields[0], fields[1:]})
		}
	}
	byOwner := map[string][]string{}
	var order []string
	for _, f := range files {
		var match []string
		for _, e := range entries {
			p := strings.TrimPrefix(e.pat, "/")
			m1, _ := path.Match(p, f)
			m2, _ := path.Match(strings.TrimSuffix(p, "/")+"/*", f)
			if e.pat == "*" || m1 || m2 || (strings.HasSuffix(p, "/") && strings.HasPrefix(f, p)) {
				match = e.who
			}
		}
		if match != nil {
			key := strings.Join(match, " ")
			if _, ok := byOwner[key]; !ok {
				order = append(order, key)
			}
			byOwner[key] = append(byOwner[key], f)
		}
	}
	if len(order) == 0 {
		return []string{"  code owners: none match the changed files"}
	}
	var rows []string
	for _, key := range order {
		var names []string
		for _, who := range strings.Fields(key) {
			names = append(names, personaPrefix.ReplaceAllString(who, ""))
		}
		rows = append(rows, fmt.Sprintf("  code owners %s on %s: %s", strings.Join(names, ", "), strings.Join(byOwner[key], ", "),
			codeOwnerStatus(owner, strings.Fields(key), approvedBy, decision)))
	}
	return rows
}

// codeOwnerStatus says whether a CODEOWNERS line's owners have approved: an approver
// among them by name, else GitHub's review decision, the only read that is never wrong
// about a code owner. A bare "code owner review required" read as still owed once
// (PE-1657's docs PR, approved by a lead).
func codeOwnerStatus(org string, owners []string, approvedBy map[string]bool, decision string) string {
	var by []string
	for _, who := range owners {
		who = strings.TrimPrefix(who, "@")
		if team, ok := strings.CutPrefix(who, org+"/"); ok {
			if !slugRE.MatchString(team) {
				continue
			}
			if members, ok := teamMembers(org, team); ok {
				for _, m := range members {
					if approvedBy[m] && !slices.Contains(by, m) {
						by = append(by, m)
					}
				}
			}
		} else if approvedBy[who] && !slices.Contains(by, who) {
			by = append(by, who)
		}
	}
	switch {
	case len(by) > 0:
		return "APPROVED by " + strings.Join(by, ", ")
	case decision == "APPROVED":
		return "APPROVED (GitHub's review decision)"
	}
	return "owes approval"
}

func teamMembers(org, slug string) ([]string, bool) {
	var members []string
	err := ghPages(func(p []struct{ Login string }) {
		for _, m := range p {
			members = append(members, m.Login)
		}
	}, "orgs/"+org+"/teams/"+slug+"/members?per_page=100")
	return members, err == nil
}

// Values read back from GitHub go on to gh's command line, after a literal prefix. Each
// is checked against the shape GitHub itself guarantees first, so the command line never
// carries anything the API wasn't entitled to say.
var (
	shaRE    = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	slugRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)
	cursorRE = regexp.MustCompile(`^[A-Za-z0-9+/=_][A-Za-z0-9+/=_-]{0,199}$`)
	refBadRE = regexp.MustCompile(`[\x00-\x1f\x7f ~^:?*\[\\]|\.\.|@\{|//`)
)

func checkSHA(s string) (string, error) {
	if !shaRE.MatchString(s) {
		return "", fmt.Errorf("not a commit sha: %q", s)
	}
	return s, nil
}

// checkBranch applies git's own rules for a branch name (check-ref-format), which GitHub
// enforces on every ref it stores.
func checkBranch(s string) error {
	if s == "" || s[0] == '-' || s[0] == '/' || strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".") ||
		strings.HasSuffix(s, ".lock") || strings.HasPrefix(s, ".") || strings.Contains(s, "/.") ||
		refBadRE.MatchString(s) || len(s) > 255 {
		return fmt.Errorf("not a branch name: %q", s)
	}
	return nil
}

func uniqueSorted(re *regexp.Regexp, bodies []string) []string {
	var out []string
	for _, b := range bodies {
		out = append(out, re.FindAllString(b, -1)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func iff(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
