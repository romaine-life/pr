package pr

import (
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// A check whose name says it scans counts as a scanner: home repos run no Wiz or
// security gate, and with none on the head the ready block says so rather than
// calling scans clean.
var scanner = regexp.MustCompile(`(?i)scan|security|codeql|wiz|trivy|semgrep|gitleaks|snyk|dependency-review`)
var botReviewer = regexp.MustCompile(`\[bot\]$|copilot`)

type user struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// Status prints one fixed read of the PR, in order: header, who must still approve,
// every check's newest run on the head with its real conclusion (a NEUTRAL check is
// non-blocking findings, never "skipped"), commit statuses, the scanners' findings and
// the plans a PR's comments carry (github.go), reviews and comments, and the ready
// block. It records the state it decided for the strip. localDir, when given, is a
// checkout whose unpushed commits the ready block counts.
func Status(ref Ref, localDir string, w io.Writer) error {
	_, err := read(ref, localDir, true, w)
	return err
}

// ciResult is what a read found, so the verdicts on it agree with the ready block.
type ciResult struct {
	Open             bool
	Failing, Pending int
	Failed           []string // the failing checks' names, on GitHub
	Checks           int
	OpenFindings     []int64 // Wiz findings with no disposition, by comment id
	Plan             string  // the newest plan's link
}

// read is Status, with what it found. lookup sends a Wiz finding with no disposition
// to Linear; strip-owner's own reads leave it off, so a held PR doesn't ask every tick.
func read(ref Ref, localDir string, lookup bool, w io.Writer) (ciResult, error) {
	if ref.onForgejo() {
		return forgejoRead(ref, localDir, w)
	}
	return githubRead(ref, localDir, lookup, w)
}

func draftDetail(checks int) string {
	if checks == 0 {
		return "no checks, still draft"
	}
	return "checks green, still draft"
}

// readyLines are the ready block's lines a host or a repo's CI decides: on GitHub, the
// security line where the org's scanners run, and the required reviews where the base
// has a pull request rule. "" keeps the generic security line and leaves reviews out.
type readyLines struct{ security, reviews string }

// readyBlock prints the ready block every PR status ends with. No check at all is not a
// pass.
func readyBlock(w io.Writer, base, behind, head, localDir string, checks, failing, pending, neutral, scanners, scanBad int, more readyLines) {
	localLine := "unchecked   # pass --local <checkout>"
	if localDir != "" {
		out, err := exec.Command("git", "-C", localDir, "rev-list", "--count", "origin/"+head+"..HEAD").Output()
		if ahead := strings.TrimSpace(string(out)); err == nil {
			localLine = fmt.Sprintf("%t   # %s local commit(s) not on origin/%s", ahead == "0", ahead, head)
		} else {
			localLine = fmt.Sprintf("unchecked   # no origin/%s in %s", head, localDir)
		}
	}
	scanLine := "n/a   # no security scanner ran on this head"
	if scanners > 0 {
		scanLine = fmt.Sprintf("%t   # %d scanner check(s), %d not passing", scanBad == 0, scanners, scanBad)
	}
	if more.security != "" {
		scanLine = more.security
	}
	ciLine := fmt.Sprintf("%t   # failing=%d pending=%d neutral=%d", failing == 0 && pending == 0, failing, pending, neutral)
	if checks == 0 {
		ciLine = "n/a   # no check reported on this head"
	}
	fmt.Fprintln(w, "\n```yaml")
	fmt.Fprintf(w, "up to date with %s: %t   # behind_by=%s\n", base, behind == "0", behind)
	fmt.Fprintf(w, "all CI passes: %s\n", ciLine)
	fmt.Fprintf(w, "no local commits absent from remote: %s\n", localLine)
	fmt.Fprintf(w, "security scans clean: %s\n", scanLine)
	if more.reviews != "" {
		fmt.Fprintf(w, "required reviews in: %s\n", more.reviews)
	}
	fmt.Fprintln(w, "```")
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// firstLine is a comment's first line, cut to 100 characters.
func firstLine(body string) string {
	line, _, _ := strings.Cut(body, "\n")
	if r := []rune(line); len(r) > 100 {
		return string(r[:100])
	}
	return line
}

func last(lines []string, n int) []string {
	if len(lines) > n {
		return lines[len(lines)-n:]
	}
	return lines
}

// clock is a GitHub timestamp as local HH:MM.
func clock(stamp string) string {
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return stamp
	}
	return t.Local().Format("15:04")
}
