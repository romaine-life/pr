package pr

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// The review queue is nudge's: a hand-over that still needs an approval is put there
// for whoever reviews, through the nudge command, unless it already is.

// QueueOptions say how a hand-over is queued: Tag is +stamp or +thorough, Reviewer a
// nudge user it is for (anyone when empty), and Note what they read, the PR's title when
// empty.
type QueueOptions struct{ Tag, Reviewer, Note string }

func queueForReview(ref Ref, opt QueueOptions, dryRun bool, w io.Writer) error {
	var v struct {
		ReviewDecision string `json:"reviewDecision"`
		IsDraft        bool   `json:"isDraft"`
		Title, URL     string
	}
	if err := ghJSON(&v, "pr", "view", ref.n(), "--repo", ref.Repo, "--json", "reviewDecision,isDraft,title,url"); err != nil {
		return err
	}
	if v.ReviewDecision != "REVIEW_REQUIRED" || v.IsDraft {
		return nil
	}
	if _, err := exec.LookPath("nudge"); err != nil {
		return errors.New("nudge isn't installed")
	}
	if out, err := exec.Command("nudge", "prs").Output(); err == nil && strings.Contains(string(out), v.URL+" ") {
		fmt.Fprintln(w, "nudge: already queued")
		return nil
	}
	// nudge reads a # in the note as a PR ref.
	note := strings.ReplaceAll(firstOf(opt.Note, v.Title), "#", "")
	args := []string{"pr", "add"}
	if opt.Tag != "" {
		args = append(args, opt.Tag)
	}
	if opt.Reviewer != "" {
		args = append(args, "@"+strings.TrimPrefix(opt.Reviewer, "@"))
	}
	args = append(args, ref.String(), note)
	if dryRun {
		fmt.Fprintf(w, "would run: nudge %s\n", strings.Join(args, " "))
		return nil
	}
	out, err := exec.Command("nudge", args...).CombinedOutput()
	w.Write(out)
	if err != nil {
		return fmt.Errorf("nudge pr add: %w", err)
	}
	return nil
}
