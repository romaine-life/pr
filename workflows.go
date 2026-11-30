package pr

import (
	"encoding/base64"
	"regexp"
	"slices"
	"strings"
)

// workflowPathRE is the shape of a repo's own workflow file, the only kind read back
// onto gh's command line.
var workflowPathRE = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9._-]+\.ya?ml$`)

// expectedWorkflows are the repo's active workflow files, at the head, that a push to a
// PR into base starts a run of. GitHub can take minutes to create those runs, and no API
// says one is coming, so the files are the only notice. A trigger this can't decide (a
// path filter, a glob it doesn't read) isn't expected: the wait falls back to the checks.
func expectedWorkflows(repo, sha, base string) ([]string, error) {
	var list struct {
		Workflows []struct {
			Path  string `json:"path"`
			State string `json:"state"`
		} `json:"workflows"`
	}
	if err := ghJSON(&list, "api", "repos/"+repo+"/actions/workflows?per_page=100"); err != nil {
		return nil, err
	}
	var want []string
	for _, w := range list.Workflows {
		if w.State != "active" || !workflowPathRE.MatchString(w.Path) {
			continue
		}
		raw, ok := ghOptional("api", "repos/"+repo+"/contents/"+w.Path+"?ref="+sha, "--jq", ".content")
		if !ok {
			continue
		}
		text, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
		if err == nil && runsOnPR(string(text), base) {
			want = append(want, w.Path)
		}
	}
	return want, nil
}

// runsOnPR is whether a workflow's `on:` starts a run when a PR into base is opened or
// pushed to.
func runsOnPR(text, base string) bool {
	events, ok := onEvents(text)
	if !ok {
		return false
	}
	for _, ev := range []string{"pull_request", "pull_request_target"} {
		filters, on := events[ev]
		if !on {
			continue
		}
		if !readable(filters) {
			continue
		}
		if types, f := filters["types"]; f && !slices.ContainsFunc(types, func(t string) bool {
			return t == "opened" || t == "synchronize" || t == "reopened"
		}) {
			continue
		}
		if branches, f := filters["branches"]; f {
			if hit, known := matchesAny(branches, base); !known || !hit {
				continue
			}
		}
		if branches, f := filters["branches-ignore"]; f {
			if hit, known := matchesAny(branches, base); !known || hit {
				continue
			}
		}
		return true
	}
	return false
}

// readable is a PR trigger filtered only on what runsOnPR decides: types and branches.
// A path filter turns on the PR's whole diff against the base, and "?" is a filter
// onEvents couldn't read.
func readable(filters map[string][]string) bool {
	for k := range filters {
		if k != "types" && k != "branches" && k != "branches-ignore" {
			return false
		}
	}
	return true
}

// matchesAny matches a branch against GitHub's filter globs; known is false for a glob
// with more than * and **.
func matchesAny(globs []string, branch string) (hit, known bool) {
	for _, g := range globs {
		if strings.ContainsAny(g, "?+[]!") {
			return false, false
		}
		re := strings.ReplaceAll(regexp.QuoteMeta(g), `\*\*`, "\x00")
		re = strings.ReplaceAll(re, `\*`, "[^/]*")
		re = strings.ReplaceAll(re, "\x00", ".*")
		if regexp.MustCompile("^" + re + "$").MatchString(branch) {
			hit = true
		}
	}
	return hit, true
}

// onEvents reads a workflow's `on:` as each event and its filters (key to values), in
// the block and flow shapes GitHub's docs use. ok is false for a shape it doesn't read.
func onEvents(text string) (events map[string]map[string][]string, ok bool) {
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if i := strings.Index(l, " #"); i >= 0 {
			l = l[:i]
		}
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			l = ""
		}
		lines = append(lines, strings.TrimRight(l, " \t\r"))
	}
	events = map[string]map[string][]string{}
	for i, l := range lines {
		key, rest, isKey := strings.Cut(l, ":")
		if !isKey || indent(l) != 0 || unquote(key) != "on" {
			continue
		}
		if rest = strings.TrimSpace(rest); rest != "" {
			names, ok := flowList(rest)
			for _, n := range names {
				events[n] = map[string][]string{}
			}
			return events, ok
		}
		// The block under on: is events at one indent, each with its filters beneath.
		var event, filter string
		evIndent := -1
		for _, l := range lines[i+1:] {
			if l == "" {
				continue
			}
			in, t := indent(l), strings.TrimSpace(l)
			if in == 0 {
				break
			}
			if evIndent < 0 {
				evIndent = in
			}
			switch {
			case in < evIndent:
				return nil, false
			case in == evIndent:
				filter = ""
				if item, isItem := strings.CutPrefix(t, "- "); isItem {
					event = unquote(item)
					events[event] = map[string][]string{}
					continue
				}
				k, v, _ := strings.Cut(t, ":")
				event = unquote(k)
				events[event] = map[string][]string{}
				if v = strings.TrimSpace(v); v != "" && v != "{}" && v != "null" {
					events[event]["?"] = nil
				}
			case event == "":
				return nil, false
			case !strings.HasPrefix(event, "pull_request") && event != "push":
				// Only a PR or push event's filters are read; another's can be any YAML.
			default:
				if item, isItem := strings.CutPrefix(t, "- "); isItem && filter != "" {
					events[event][filter] = append(events[event][filter], unquote(item))
					continue
				}
				k, v, isKey := strings.Cut(t, ":")
				if !isKey {
					events[event]["?"] = nil
					continue
				}
				filter = unquote(k)
				events[event][filter] = nil
				if v = strings.TrimSpace(v); v != "" {
					values, ok := flowList(v)
					if !ok {
						events[event]["?"] = nil
					}
					events[event][filter] = values
				}
			}
		}
		return events, true
	}
	return nil, false
}

// flowList reads `a` or `[a, 'b']`.
func flowList(s string) ([]string, bool) {
	if strings.HasPrefix(s, "{") {
		return nil, false
	}
	inner, isList := strings.CutPrefix(s, "[")
	if isList {
		var ok bool
		if inner, ok = strings.CutSuffix(inner, "]"); !ok {
			return nil, false
		}
	}
	var out []string
	for _, v := range strings.Split(inner, ",") {
		if v = unquote(v); v != "" {
			out = append(out, v)
		}
	}
	return out, true
}

func unquote(s string) string { return strings.Trim(strings.TrimSpace(s), `"'`) }

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
