package pr

import "forgejo.romaine.life/romaine-life/forgejo-api"

// KnownRun answers what a run is from the events strip-owner has applied (AGT-44), so a
// read of a PR inside strip-owner asks Forgejo only about a run no event has told of
// whole. Nil in any other process, which asks Forgejo.
var KnownRun func(repo string, number int) (forgejo.Run, bool)

// lookupRun is the run numbered number in repo, from KnownRun when it knows it.
func lookupRun(c *forgejo.Client, repo string, number int) (forgejo.Run, error) {
	if KnownRun != nil {
		if r, ok := KnownRun(repo, number); ok {
			return r, nil
		}
	}
	return c.Run(repo, number)
}
