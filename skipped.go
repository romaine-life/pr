package pr

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"forgejo.romaine.life/romaine-life/forgejo-api"
)

// A skipped job has no log: Forgejo decided from its workflow not to run it. What says
// why is in that workflow, which Forgejo doesn't hand back with the job, so skipReason
// reads the file Forgejo read when it made the run.

var (
	// statusCheck is a condition that decides for itself whether a failed need matters;
	// without one Forgejo puts success() in front, as GitHub does.
	statusCheck = regexp.MustCompile(`\b(always|success|failure|cancelled)\s*\(`)
	space       = regexp.MustCompile(`\s+`)
	fullSHA     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

type workflowJob struct {
	Name  string    `yaml:"name"`
	If    yaml.Node `yaml:"if"`
	Needs yaml.Node `yaml:"needs"`
	Uses  string    `yaml:"uses"`
}

type workflowDoc struct {
	Jobs map[string]workflowJob `yaml:"jobs"`
}

// workflowSource is one workflow file at the commit a run read it from.
type workflowSource struct {
	repo, sha, path string
}

// skipReader says why jobs were skipped, reading each run and file once.
type skipReader struct {
	c     *forgejo.Client
	runs  map[int]forgejo.Run
	files map[workflowSource]workflowDoc
}

func newSkipReader(c *forgejo.Client) *skipReader {
	return &skipReader{c: c, runs: map[int]forgejo.Run{}, files: map[workflowSource]workflowDoc{}}
}

// reason says why Forgejo skipped j, one line.
func (r *skipReader) reason(repo string, j forgejo.Job, all []forgejo.Job) string {
	reason, err := r.read(repo, j, all)
	if err != nil {
		return fmt.Sprintf("skipped by its workflow; reading the condition failed: %v", err)
	}
	return reason
}

func (r *skipReader) read(repo string, j forgejo.Job, all []forgejo.Job) (string, error) {
	c := r.c
	m := jobURL.FindStringSubmatch(j.HTMLURL)
	if m == nil {
		return "", fmt.Errorf("%q names no run", j.HTMLURL)
	}
	index, _ := strconv.Atoi(m[1])
	run, seen := r.runs[index]
	if !seen {
		var err error
		if run, err = c.Run(repo, index); err != nil {
			return "", err
		}
		r.runs[index] = run
	}
	src, err := runWorkflow(c, repo, run)
	if err != nil {
		return "", err
	}
	doc, err := r.workflow(src)
	if err != nil {
		return "", err
	}
	_, def, ok := findJob(doc, j.Name)
	if !ok {
		// A job from a workflow another job calls (uses:) is listed under its own name.
		for _, caller := range doc.Jobs {
			if caller.Uses == "" {
				continue
			}
			called, err := calledWorkflow(c, src, caller.Uses, run.Created)
			if err != nil {
				return "", err
			}
			inner, err := r.workflow(called)
			if err != nil {
				return "", err
			}
			if _, def, ok = findJob(inner, j.Name); ok {
				doc = inner
				break
			}
		}
	}
	if !ok {
		return "", fmt.Errorf("%s has no job named %q", src.path, j.Name)
	}
	cond := condition(def.If.Value)
	if !statusCheck.MatchString(cond) {
		for _, need := range strList(def.Needs) {
			if status := needStatus(doc, need, all); status != "" && status != "success" {
				return fmt.Sprintf("skipped: it needs %s, which %s", need, said(status)), nil
			}
		}
	}
	if cond == "" {
		return "skipped, though its workflow gives it no condition", nil
	}
	return "skipped: its condition was false: if: " + cond, nil
}

// condition is an if: as one line, without the ${{ }} it may be written in.
func condition(raw string) string {
	cond := strings.TrimSpace(space.ReplaceAllString(raw, " "))
	if inner, ok := strings.CutPrefix(cond, "${{"); ok {
		if inner, ok = strings.CutSuffix(inner, "}}"); ok && !strings.Contains(inner, "${{") {
			cond = strings.TrimSpace(inner)
		}
	}
	return cond
}

func said(status string) string {
	switch status {
	case "failure":
		return "failed"
	case "cancelled":
		return "was cancelled"
	case "skipped":
		return "was skipped"
	}
	return "is " + status
}

// strList reads a field written as one string or a list of them.
func strList(n yaml.Node) []string {
	switch n.Kind {
	case yaml.ScalarNode:
		return []string{n.Value}
	case yaml.SequenceNode:
		var out []string
		for _, item := range n.Content {
			out = append(out, item.Value)
		}
		return out
	}
	return nil
}

// needStatus is how the jobs listed for the workflow job key ended: the worst, when a
// matrix lists several; "" when none is listed.
func needStatus(doc workflowDoc, key string, all []forgejo.Job) string {
	status := ""
	for _, j := range all {
		if k, _, ok := findJob(doc, j.Name); ok && k == key {
			if status == "" || status == "success" {
				status = j.Status
			}
		}
	}
	return status
}

// findJob is the job the listed name is, which is the job's name: (or its key) with
// what its expressions became, and a matrix job's values after it.
func findJob(doc workflowDoc, listed string) (string, workflowJob, bool) {
	best, bestLen := "", -1
	for key, def := range doc.Jobs {
		name := def.Name
		if name == "" {
			name = key
		}
		prefix, templated := name, false
		if i := strings.Index(name, "${{"); i >= 0 {
			prefix, templated = name[:i], true
		}
		matches := listed == name || strings.HasPrefix(listed, name+" (")
		if templated {
			// A name that is all expression says nothing to match on.
			matches = prefix != "" && strings.HasPrefix(listed, prefix)
		}
		if matches && len(prefix) > bestLen {
			best, bestLen = key, len(prefix)
		}
	}
	if bestLen < 0 {
		return "", workflowJob{}, false
	}
	return best, doc.Jobs[best], true
}

// runWorkflow is the file run was made from. A suite's (its ID has the suite's folder,
// like release/ci.yml) is pipeline-templates' at CI_SUITES_REF or main, as that branch
// stood when the run was made (Forgejo patch 0010); the repo's own is in it at the run's
// commit.
func runWorkflow(c *forgejo.Client, repo string, run forgejo.Run) (workflowSource, error) {
	if run.Workflow == "" {
		return workflowSource{}, errors.New("Forgejo names no workflow for the run")
	}
	if strings.Contains(run.Workflow, "/") {
		ref, err := suitesRef(c, repo)
		if err != nil {
			return workflowSource{}, err
		}
		path := "suites/" + run.Workflow
		sha, err := commitAsOf(c, suitesRepo, ref, path, run.Created)
		return workflowSource{suitesRepo, sha, path}, err
	}
	for _, dir := range []string{".forgejo/workflows/", ".gitea/workflows/", ".github/workflows/"} {
		src := workflowSource{repo, run.CommitSHA, dir + run.Workflow}
		if _, err := c.File(src.repo, src.sha, src.path); err == nil {
			return src, nil
		} else if !errors.Is(err, forgejo.ErrNotFound) {
			return workflowSource{}, err
		}
	}
	return workflowSource{}, fmt.Errorf("%s has no workflow %s at %s", repo, run.Workflow, short(run.CommitSHA))
}

// suitesRef is the branch of the suites a repository runs: its CI_SUITES_REF variable,
// or main.
func suitesRef(c *forgejo.Client, repo string) (string, error) {
	var v struct {
		Data string `json:"data"`
	}
	err := c.Get("/repos/"+repo+"/actions/variables/CI_SUITES_REF", &v)
	if errors.Is(err, forgejo.ErrNotFound) || (err == nil && strings.TrimSpace(v.Data) == "") {
		return "main", nil
	}
	return strings.TrimSpace(v.Data), err
}

// calledWorkflow is the file a uses: names, as it stood when the run was made.
func calledWorkflow(c *forgejo.Client, from workflowSource, uses, created string) (workflowSource, error) {
	if path, ok := strings.CutPrefix(uses, "./"); ok {
		return workflowSource{from.repo, from.sha, path}, nil
	}
	target, ref, ok := strings.Cut(uses, "@")
	parts := strings.SplitN(target, "/", 3)
	if !ok || len(parts) < 3 {
		return workflowSource{}, fmt.Errorf("can't read uses: %s", uses)
	}
	repo := parts[0] + "/" + parts[1]
	sha, err := commitAsOf(c, repo, ref, parts[2], created)
	return workflowSource{repo, sha, parts[2]}, err
}

// commitAsOf is the last commit on ref to change path no later than created.
func commitAsOf(c *forgejo.Client, repo, ref, path, created string) (string, error) {
	if fullSHA.MatchString(ref) {
		return ref, nil
	}
	at, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return "", fmt.Errorf("the run's creation time %q: %w", created, err)
	}
	var commits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Committer struct {
				Date string `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	q := url.Values{"sha": {ref}, "path": {path}, "limit": {"50"}, "stat": {"false"}, "files": {"false"}, "verification": {"false"}}
	if err := c.Get("/repos/"+repo+"/commits?"+q.Encode(), &commits); err != nil {
		return "", err
	}
	for _, cm := range commits {
		if when, err := time.Parse(time.RFC3339, cm.Commit.Committer.Date); err == nil && !when.After(at) {
			return cm.SHA, nil
		}
	}
	return "", fmt.Errorf("no commit of %s on %s in %s is from before the run", path, ref, repo)
}

func (r *skipReader) workflow(src workflowSource) (workflowDoc, error) {
	if doc, ok := r.files[src]; ok {
		return doc, nil
	}
	data, err := r.c.File(src.repo, src.sha, src.path)
	if err != nil {
		return workflowDoc{}, err
	}
	var doc workflowDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return workflowDoc{}, fmt.Errorf("%s at %s: %w", src.path, short(src.sha), err)
	}
	r.files[src] = doc
	return doc, nil
}
