package pr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"

	authclient "forgejo.romaine.life/romaine-life/auth-client"
	"forgejo.romaine.life/romaine-life/netclient"
)

// The work-package rule for a PR's description (HOMECFG-46, HOMECFG-56): it links its
// OpenProject work package by project-based ID, and that work package exists. Kept here
// with the pr tools, which keep it as they open or edit a PR (pull-request create and
// edit), rather than in owner-guard, which no longer opens PRs itself.

var ticketURL = regexp.MustCompile(regexp.QuoteMeta(authclient.OpenProjectURL) + `/wp/([A-Z][A-Z0-9_]*-\d+)\b`)

const noTicket = "a PR's description must link its OpenProject work package by its project-based " +
	"ID (" + authclient.OpenProjectURL + "/wp/HOMECFG-53); file one first if there is none"

// lookUpTicket returns "" if OpenProject has the work package; a refusal otherwise,
// including when OpenProject can't be asked. A variable so tests can stand in for it.
var lookUpTicket = func(wp string) string {
	credentials, err := authclient.ReadOpenProjectCredentials(context.Background())
	if err != nil {
		return fmt.Sprintf("can't check %s: %v", wp, err)
	}
	req, _ := http.NewRequest("GET", authclient.OpenProjectURL+"/api/v3/work_packages/"+wp, nil)
	req.Header.Set("Authorization", "Bearer "+credentials.Token)
	resp, err := netclient.Client().Do(req)
	if err != nil {
		return fmt.Sprintf("can't check %s: OpenProject didn't answer (%v)", wp, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Sprintf("%s isn't a work package in OpenProject; file one first", wp)
	}
	if resp.StatusCode >= 400 {
		return fmt.Sprintf("can't check %s: OpenProject answered %d", wp, resp.StatusCode)
	}
	var found struct {
		DisplayID string `json:"displayId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&found); err != nil {
		return fmt.Sprintf("can't check %s: OpenProject didn't answer (%v)", wp, err)
	}
	if found.DisplayID != wp {
		return fmt.Sprintf("%s isn't a work package in OpenProject (it resolved to %s)", wp, found.DisplayID)
	}
	return ""
}

// ticketIDs lists the work packages linked in text, each once, in order.
func ticketIDs(text string) []string {
	var ids []string
	for _, m := range ticketURL.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(ids, m[1]) {
			ids = append(ids, m[1])
		}
	}
	return ids
}

// TicketProblem is the work-package rule for a PR description given whole: it must
// link a work package that exists in OpenProject. It returns why not, or "".
func TicketProblem(body string) string {
	ids := ticketIDs(body)
	if len(ids) == 0 {
		return noTicket
	}
	for _, wp := range ids {
		if reason := lookUpTicket(wp); reason != "" {
			return reason
		}
	}
	return ""
}
