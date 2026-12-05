package pr

import (
	"context"
	"sync"
	"time"

	lang "forgejo.romaine.life/ordos/language/gen/go"
)

// connectWorld connects to the world the caller runs in, or fails outside one. The world
// finds the caller from the tool's own process, so nothing here reads the environment or
// names a world. Tests give their own.
var connectWorld = func(ctx context.Context) (*lang.World, error) {
	mine, err := lang.ConnectCaller(ctx)
	if err != nil {
		return nil, err
	}
	return mine.World, nil
}

// A request to the world is answered at once; one that isn't by then is given up.
const worldWait = 5 * time.Second

// connect connects to the caller's world within worldWait.
func connect() (*lang.World, error) {
	ctx, cancel := context.WithTimeout(context.Background(), worldWait)
	defer cancel()
	return connectWorld(ctx)
}

// paneOf is the pane w finds the caller in, "%N" as the strip records it, or "" when the
// caller runs in none.
func paneOf(w *lang.World) string {
	ctx, cancel := context.WithTimeout(context.Background(), worldWait)
	defer cancel()
	r, err := w.Query(ctx, &lang.Query{Target: lang.CallerTarget(), Fields: lang.Fields(lang.Field_FIELD_PANE_ID)})
	if err != nil {
		return ""
	}
	return r.Get(lang.Field_FIELD_PANE_ID).GetPane().Name()
}

var (
	paneOnce sync.Once
	pane     string
)

// callerPane is the pane this process runs in, or "" outside any pane or world. A process
// stays in the pane it started in, so the world is asked once.
func callerPane() string {
	paneOnce.Do(func() {
		w, err := connect()
		if err != nil {
			return
		}
		defer w.Close()
		pane = paneOf(w)
	})
	return pane
}

// setHold puts label in the hold option of the window w finds the caller in.
func setHold(w *lang.World, label string) {
	ctx, cancel := context.WithTimeout(context.Background(), worldWait)
	defer cancel()
	w.OptionSet(ctx, &lang.OptionSet{Scope: lang.OptionScope_OPTION_SCOPE_TAB, Target: lang.CallerTarget(),
		Name: holdOption, Value: lang.TextValue(label)})
}

// sessionPane is the pane a record from session names. A record with no session changes
// no link (records.Note), so the world is asked only when there is one.
func sessionPane(session string) string {
	if session == "" {
		return ""
	}
	return callerPane()
}
