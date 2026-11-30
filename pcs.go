package pr

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"forgejo.romaine.life/romaine-life/forgejo-api"
	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// An app's release is delivered to every home PC its manifest targets, not only this one:
// the release's delivery job runs the PC's installer on each (at-update), and each PC's
// installer says on the activity topic what
// it installed, or why it couldn't (AHT-231). So the install step waits for every targeted
// PC's word, and the delivered post lists each one's result, so a PC that didn't take the
// release shows without anyone looking (AGT-67). A PC checked out (pipeline-templates'
// home-sync/checked-out.json) takes it on its next catch-up, so it isn't waited for.

// PCReport is what the installer on a home PC said of an app: the release it installed, or
// why it couldn't install it.
type PCReport struct {
	PC      string
	Version string // the release it installed, "" for a failure
	Failed  string // why it couldn't install the app
	At      int64
}

// InstallSource says an activity source is a PC's installer, whose word of installing an
// app counts: at-update, the house's package manager (at-update's report.Source, AHT-231).
func InstallSource(source string) bool {
	return source == "at-update"
}

// Where the home PCs are listed, and which of them an app's release goes to.
const (
	homeRepo      = "romaine-life/shell-config-profile-home"
	homeState     = "machine/state.json"
	checkedOut    = "home-sync/checked-out.json"
	manifestFile  = "at-app.json"    // an app's manifest at its release tag (at-update's manifest.File)
	runnerTool    = "forgejo-runner" // without a manifest, installed only on a PC that runs a Forgejo runner
	installedSkew = 60               // a failure from before the release, for clocks that disagree
)

// pcs is every home PC tool's release at tag in repo goes to, by name, and of them those
// checked out: the PCs of shell-config-profile-home's machine list that the app's manifest
// targets ("*", its default, is every one). A PC the manifest doesn't target never installs
// it, so it isn't waited for or listed. A release with no manifest is one home-sync installs,
// which puts the Forgejo runner only on a PC that runs one; that goes when every PC has
// handed over (AHT-231).
func (l Look) pcs(repo, tag, tool string) (pcs, away []string, err error) {
	targets, manifest, err := l.targets(repo, tag, tool)
	if err != nil {
		return nil, nil, err
	}
	data, err := l.Forge.File(homeRepo, "main", homeState)
	if err != nil {
		return nil, nil, fmt.Errorf("the home PCs (%s %s): %w", homeRepo, homeState, err)
	}
	var state struct {
		Machines map[string]struct {
			Runner json.RawMessage `json:"forgejoRunner"`
		} `json:"machines"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", homeState, err)
	}
	for name, m := range state.Machines {
		if !manifest && tool == runnerTool && (len(m.Runner) == 0 || string(m.Runner) == "null") {
			continue
		}
		if slices.ContainsFunc(targets, func(want string) bool { return want == "*" || strings.EqualFold(want, name) }) {
			pcs = append(pcs, name)
		}
	}
	slices.Sort(pcs)
	data, err = l.Forge.File(suitesRepo, "main", checkedOut)
	if errors.Is(err, forgejo.ErrNotFound) {
		return pcs, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(data, &away); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", checkedOut, err)
	}
	return pcs, away, nil
}

// targets is the PCs tool's manifest at tag in repo names, as at-update reads them
// (manifest.App.For): "*" for every home PC where it names none, or where the release has
// no manifest to say, which manifest reports.
func (l Look) targets(repo, tag, tool string) (targets []string, manifest bool, err error) {
	data, err := l.Forge.File(repo, tag, manifestFile)
	if errors.Is(err, forgejo.ErrNotFound) {
		return []string{"*"}, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("which PCs %s %s goes to (%s): %w", repo, tag, manifestFile, err)
	}
	var m struct {
		Apps map[string]struct {
			Targets []string `json:"targets"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}), &m); err != nil {
		// at-update can't read it either, so each PC refuses the release and says why,
		// which the release run's delivery job prints: every PC is waited for (chrome-tab
		// v0.1.0's at-app.json, an invalid escape, refused on every PC, AGT-84).
		Log.Warn("release manifest unreadable", "repo", repo, "tag", tag, "err", err)
		return []string{"*"}, true, nil
	}
	if app, ok := m.Apps[tool]; ok && len(app.Targets) > 0 {
		return app.Targets, true, nil
	}
	return []string{"*"}, true, nil
}

// PCReportOf reads one activity-topic message as an installer's word of tool from a PC
// (InstallSource): an install or upgrade, which names the release, or a failed step
// installing it (at-update's report.Events). ok is false for
// any other message.
func PCReportOf(source, machine, action, typ, name, to, reason string, at int64, tool string) (PCReport, bool) {
	if !InstallSource(source) || machine == "" {
		return PCReport{}, false
	}
	switch {
	case typ == "tool" && action == "upgraded" && name == tool && to != "":
		return PCReport{PC: machine, Version: to, At: at}, true
	case typ == "tool" && action == "installed" && strings.HasPrefix(name, tool+" "):
		return PCReport{PC: machine, Version: strings.TrimPrefix(name, tool+" "), At: at}, true
	case typ == "machine" && action == ReportFailed && strings.HasPrefix(reason, "tool "+tool+": "):
		return PCReport{PC: machine, Failed: strings.TrimPrefix(reason, "tool "+tool+": "), At: at}, true
	}
	return PCReport{}, false
}

// deliveryJob is the job among a run's that delivers t's release to the home PCs, by the
// name its fleet entry gives it (fleetEntry.deliveryJob), the release suite's deliver.
// A skipped job of the name ran nothing, so it is never the one: two jobs can share a
// commit status, which is why the job is read here and not from the commit's statuses
// (SES-318: a passed delivery read as "install failed" on every PC).
func deliveryJob(t *records.Target, jobs []forgejo.Job) (forgejo.Job, bool) {
	name := cmp.Or(t.Job, records.JobDeliver)
	i := slices.IndexFunc(jobs, func(j forgejo.Job) bool {
		return j.Status != "skipped" && (j.Name == name || strings.HasSuffix(j.Name, " / "+name))
	})
	if i < 0 {
		return forgejo.Job{}, false
	}
	return jobs[i], true
}
