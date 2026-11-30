package pr

import (
	"slices"
	"strings"
	"testing"
)

// A description links its work package by project-based ID, each looked up once, in
// order; the first one OpenProject doesn't have is the refusal.
func TestTicketProblemLooksUpEachLinkedWorkPackage(t *testing.T) {
	var asked []string
	orig := lookUpTicket
	t.Cleanup(func() { lookUpTicket = orig })
	lookUpTicket = func(wp string) string {
		asked = append(asked, wp)
		if wp == "NOPE-1" {
			return "NOPE-1 isn't a work package in OpenProject; file one first"
		}
		return ""
	}

	body := "Work package: [AHT-231](https://openproject.home.romaine.life/wp/AHT-231)\n" +
		"See https://openproject.home.romaine.life/wp/AHT-231 and https://openproject.home.romaine.life/wp/ATC-7."
	if got := TicketProblem(body); got != "" {
		t.Fatalf("linked and found: %q", got)
	}
	if !slices.Equal(asked, []string{"AHT-231", "ATC-7"}) {
		t.Fatalf("looked up %v", asked)
	}
	if got := TicketProblem("https://openproject.home.romaine.life/wp/NOPE-1"); !strings.Contains(got, "NOPE-1 isn't") {
		t.Fatalf("missing work package: %q", got)
	}
	for _, body := range []string{"no link", "https://openproject.home.romaine.life/wp/1234", "AHT-231"} {
		if got := TicketProblem(body); got != noTicket {
			t.Errorf("%q: %q", body, got)
		}
	}
}
