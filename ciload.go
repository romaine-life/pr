package pr

import (
	"net/url"
	"strings"
	"time"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// ReadCILoad reads Forgejo's CI load (AGT-43): every job waiting and running in each
// organization the sign-in is in, and the PRs in merge-queue's line. Each PR new to the
// line has its timeline read for its place, when the queue label was last added; one
// held already keeps the place held knew. A draft carrying the label is left out: merge-
// queue refuses it until it is marked ready, so it waits on its author, not the line.
func ReadCILoad(c *forgejo.Client, held records.CILoad, now time.Time) (records.CILoad, error) {
	orgs, err := c.Orgs()
	if err != nil {
		return held, err
	}
	var jobs []records.CIJob
	for _, org := range orgs {
		found, err := c.RunnerJobs(org)
		if err != nil {
			return held, err
		}
		for _, j := range found {
			jobs = append(jobs, records.CIJob{ID: j.ID, Repo: jobRepo(j.HTMLURL), Name: j.Name, Status: j.Status, RunsOn: j.RunsOn, URL: j.HTMLURL})
		}
	}
	issues, err := c.QueuedPRs()
	if err != nil {
		return held, err
	}
	known := held.Known()
	var queue []records.QueuedPR
	for _, i := range issues {
		if i.PullRequest.Draft {
			continue
		}
		q := records.QueuedPR{Repo: i.Repository.FullName, Number: i.Number, Title: i.Title, URL: i.HTMLURL, Since: known[i.HTMLURL]}
		if q.Since == 0 {
			if q.Since, err = c.QueuedSince(q.Repo, q.Number); err != nil {
				return held, err
			}
		}
		queue = append(queue, q)
	}
	return held.Next(now.Unix(), jobs, queue), nil
}

// jobRepo is the owner/name a job's page is under: /{owner}/{repo}/actions/runs/...
func jobRepo(page string) string {
	u, err := url.Parse(page)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

// ReadQueued reads one PR to say whether it is in merge-queue's line: open, not a draft,
// carrying the queue label. Its place is known's when the line already held it, else read
// from its timeline. A pull request event says only that the PR changed, so this is the
// one read a label change costs (AGT-43).
func ReadQueued(c *forgejo.Client, repo string, number int, known int64) (records.QueuedPR, bool, error) {
	p, err := c.PR(repo, number)
	if err != nil {
		return records.QueuedPR{}, false, err
	}
	labelled := false
	for _, l := range p.Labels {
		labelled = labelled || l.Name == forgejo.QueueLabel
	}
	if !labelled || p.State != "open" || p.Merged || isDraft(p) {
		return records.QueuedPR{Repo: repo, Number: number, URL: p.HTMLURL}, false, nil
	}
	q := records.QueuedPR{Repo: repo, Number: number, Title: p.Title, URL: p.HTMLURL, Since: known}
	if q.Since == 0 {
		if q.Since, err = c.QueuedSince(repo, number); err != nil {
			return q, false, err
		}
	}
	return q, true, nil
}

// ReadRunners reads the runners each organization the sign-in is in can use, each once
// (AGT-75): what says whether a waiting job's runner is up, since no event does.
func ReadRunners(c *forgejo.Client) ([]records.CIRunner, error) {
	orgs, err := c.Orgs()
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var runners []records.CIRunner
	for _, org := range orgs {
		found, err := c.OrgRunners(org)
		if err != nil {
			return nil, err
		}
		for _, r := range found {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			runners = append(runners, records.CIRunner{Name: r.Name, Status: r.Status, Labels: r.Labels})
		}
	}
	return runners, nil
}
