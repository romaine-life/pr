package pr

import (
	"path/filepath"
	"testing"

	"forgejo.romaine.life/ordos/strip-protocol"
	"forgejo.romaine.life/ordos/strip-store"
)

// A tool's hold is on while it runs and off once it lets go, and letting go returns
// (AHT-89: the release called itself until the stack ran out).
func TestAToolsHoldLetsGo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	f := &fakeWorld{pane: 1}
	useWorld(t, f)
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "one")
	t.Setenv("CLAUDE_WAIT", "")
	store, err := stripstore.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	server := stripstore.NewServer(store)
	records.UseLocal(server)
	t.Cleanup(func() { records.UseLocal(nil) })
	release := Hold("CI on r #1")
	if got := server.Waiting("one"); got != "CI on r #1" {
		t.Fatalf("held %q", got)
	}
	if got := f.options[holdOption]; got != "CI on r #1" {
		t.Fatalf("the window shows %q", got)
	}
	release()
	if got := server.Waiting("one"); got != "" {
		t.Fatalf("still held %q", got)
	}
}

// A tool run outside any pane holds nothing, even from a session.
func TestNoPaneNoHold(t *testing.T) {
	f := &fakeWorld{}
	useWorld(t, f)
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "one")
	t.Setenv("CLAUDE_WAIT", "")
	Hold("CI on r #1")()
	if len(f.options) != 0 {
		t.Fatalf("set %v", f.options)
	}
}
