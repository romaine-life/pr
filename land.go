package pr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// queueColor is the queue label's colour where Hand makes it: a neutral grey, since it
// says nothing is wrong.
const queueColor = "#bfbfbf"

// Hand gives a PR over to land, and to strip-owner to follow. On Forgejo merge-queue
// lands it (RLMQ-1): Hand puts the queue label on it, and strip-owner holds the session,
// wakes it with what merge-queue says stopped the PR, and follows the merge to delivered.
// The caller stops, told what landing does (HandedOff). One already merged is followed to
// delivered. A draft or a stacked PR stays the session's, and says so.
func Hand(ref Ref) error {
	if err := handOver(ref); err != nil {
		return err
	}
	sayHandedOff(handOut)
	return nil
}

// handOver is Hand saying nothing, for a caller that says HandedOff after its own words.
func handOver(ref Ref) error {
	if !ref.onForgejo() {
		return githubHand(ref)
	}
	c, err := forgejo.New()
	if err != nil {
		return err
	}
	return handOn(c, ref)
}

// sayHandedOff tells a session what its PR's landing does; a shell has no session to wake.
func sayHandedOff(w io.Writer) {
	if CurrentSession() != "" {
		fmt.Fprintln(w, HandedOff)
	}
}

func handOn(c *forgejo.Client, ref Ref) error {
	p, err := c.PR(ref.Repo, ref.Number)
	if err != nil {
		return err
	}
	if isDraft(p) {
		return errors.New("a draft isn't landed")
	}
	def, err := defaultBranch(c, ref.Repo)
	if err != nil {
		return err
	}
	if p.Base.Ref != def {
		return fmt.Errorf("stacked on %s, so it isn't landed", p.Base.Ref)
	}
	if p.Merged {
		// Merged outside the queue, as by pull-request merge: it is still followed to delivered.
		if err := Refresh(ref, false); err != nil {
			return err
		}
	} else {
		if prState(p) == "OPEN" {
			if err := enqueue(c, ref, p); err != nil {
				return fmt.Errorf("not in merge-queue: %w", err)
			}
		}
		if err := record(ref, "CI running", "handed over", p.Title, p.HTMLURL, fullRead{}); err != nil {
			return err
		}
	}
	var listening bool
	if err := records.Call("land", Note{Host: ref.Host, Repo: ref.Repo, Number: ref.Number, Session: CurrentSession()}, &listening); err != nil {
		return err
	}
	if !listening {
		return errors.New("strip-owner isn't listening for Forgejo's events: no ntfy token on this PC")
	}
	doing := "landing"
	if p.Merged {
		doing = "delivering"
	}
	showHold(fmt.Sprintf("%s %s #%d", doing, path.Base(ref.Repo), ref.Number))
	return nil
}

// enqueue puts the queue label on p, making the label in the repo first where it has
// none. A PR already carrying it that merge-queue stopped has it taken off and put back,
// which asks merge-queue for a fresh look: how a refused merge fixed outside the PR, with
// no push, gets landed (RLAHT-3). One already in line keeps its place, which is when the
// label was last added.
func enqueue(c *forgejo.Client, ref Ref, p *forgejo.PR) error {
	for _, l := range p.Labels {
		if l.Name != forgejo.QueueLabel {
			continue
		}
		stopped, err := queueFailure(c, ref, p)
		if err != nil || stopped == nil {
			return err
		}
		if err := c.RemoveLabel(ref.Repo, ref.Number, l.ID); err != nil {
			return err
		}
		return c.AddLabel(ref.Repo, ref.Number, l.ID)
	}
	labels, err := c.Labels(ref.Repo)
	if err != nil {
		return err
	}
	var id int64
	for _, l := range labels {
		if l.Name == forgejo.QueueLabel {
			id = l.ID
		}
	}
	if id == 0 {
		l, err := c.CreateLabel(ref.Repo, forgejo.QueueLabel, queueColor, "merge-queue lands this pull request (RLMQ-1)")
		if err != nil {
			return err
		}
		id = l.ID
	}
	return c.AddLabel(ref.Repo, ref.Number, id)
}

// queueFailure is merge-queue's failure on p's head while it counts: written at or after
// the latest addition of the queue label, as merge-queue reads it. nil for none.
func queueFailure(c *forgejo.Client, ref Ref, p *forgejo.PR) (*forgejo.Status, error) {
	statuses, err := c.Statuses(ref.Repo, p.Head.SHA)
	if err != nil {
		return nil, err
	}
	_, own := splitQueue(statuses)
	if own == nil || own.Status != "failure" {
		return nil, nil
	}
	events, err := c.Timeline(ref.Repo, ref.Number)
	if err != nil {
		return nil, err
	}
	added := forgejo.Unix(p.Created)
	for _, e := range events {
		if e.Type == "label" && e.Body == "1" && e.Label != nil && e.Label.Name == forgejo.QueueLabel {
			added = max(added, forgejo.Unix(e.Created))
		}
	}
	if forgejo.Unix(own.Created) < added {
		return nil, nil
	}
	return own, nil
}

// QueueProblem is one look at a Forgejo PR handed over: what merge-queue says stopped
// it, for its session to fix, with the head it was found on, so a push past that head
// makes it moot. Nothing while it is in line, landed or closed. Nelson reads it in the
// window as much as Claude does, so it is a notice of what happened and what lands the
// PR (records.Notice).
func QueueProblem(c *forgejo.Client, ref Ref) (problem, head string, err error) {
	p, err := c.PR(ref.Repo, ref.Number)
	if err != nil {
		return "", "", err
	}
	if prState(p) != "OPEN" {
		return "", "", nil
	}
	stopped, err := queueFailure(c, ref, p)
	if err != nil || stopped == nil {
		return "", "", err
	}
	return records.NewNotice("Merge stopped", p.Title, p.HTMLURL).
		Text("commit", short(p.Head.SHA)).
		Text("merge-queue", stopped.Description).
		Row("waiting for", "CI passing on a newer push, or "+records.Code("pull-request ready")+" after a fix made outside the PR").
		String(), p.Head.SHA, nil
}

func defaultBranch(c *forgejo.Client, repo string) (string, error) {
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	err := c.Get("/repos/"+repo, &r)
	return r.DefaultBranch, err
}

// Own makes this session the owner of a PR it opened and left open (pull-request create --hold), so
// it hears what stops the PR landing whoever hands it over. A PR someone owns stays theirs.
func Own(ref Ref) error {
	if err := Refresh(ref, false); err != nil {
		return err
	}
	return records.Call("own", records.OwnRequest{Note: Note{Host: ref.Host, Repo: ref.Repo, Number: ref.Number}, Session: CurrentSession()}, nil)
}

// Give hands this session's PR to session to, or with to "" frees it for the next session
// to hand it over. Only the owner can give a PR.
func Give(ref Ref, to string) error {
	return records.Call("give", records.GiveRequest{Note: Note{Host: ref.Host, Repo: ref.Repo, Number: ref.Number}, From: CurrentSession(), To: to}, nil)
}

// HandedOff is what a session reads once its PR is handed over (AGT-83): a clean landing
// closes the work package and wakes nobody, so the session's notes go on it now and, where
// the release finishing means the work is done, it ends quietly. A session with more to do
// afterwards chooses to continue itself (ATC-295, Nelson: "i don't mind if they feel like
// continuing, they can"), naming the PR, so a continue never outlives what it was for
// (SES-465, Nelson: "let's just make it so the pr has to be named").
const HandedOff = "strip-owner wakes this session only for what stops the PR landing or delivering, or if it closes without landing. " +
	"A clean landing doesn't wake it: strip-owner comments the release record on the work package the PR links and closes it once none of its PRs is in flight, " +
	"so put this session's notes on the work package now, and where the release finishing means the work is done, end quietly. " +
	"If this session has more to do once this PR lands, run `strip-owner continue <PR URL>` naming it: it is woken once every PR it named has landed, with their release records, and the work package stays open; a PR it didn't name lands without waking it."

// GivenLanding is what strip-owner give says of the PR's landing for the session given it.
const GivenLanding = "a clean landing doesn't wake it: strip-owner comments the release record on the work package the PR links and closes it once none of its PRs is in flight, " +
	"unless that session continues on it (strip-owner continue <PR URL>); a continue the giver chose doesn't go with the PR."

// handOut is where Hand says HandedOff; tests replace it.
var handOut io.Writer = os.Stdout
