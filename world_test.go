package pr

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"

	lang "forgejo.romaine.life/ordos/language/gen/go"
	"forgejo.romaine.life/ordos/language/gen/go/worldtest"
	"google.golang.org/protobuf/proto"
)

// No test reaches a running world: Nelson's is live. A test that wants one gives its own.
func TestMain(m *testing.M) {
	connectWorld = func(context.Context) (*lang.World, error) { return nil, errors.New("no world in tests") }
	os.Exit(m.Run())
}

// fakeWorld answers as a world does for a caller in pane (none when 0), and keeps the
// window options set on it.
type fakeWorld struct {
	pane    uint32
	mu      sync.Mutex
	options map[string]string
}

func (f *fakeWorld) answer(req proto.Message, _ *lang.CallerFacts) (proto.Message, error) {
	switch r := req.(type) {
	case *lang.Query:
		if r.GetTarget().GetCaller() == nil {
			return nil, &lang.WorldError{Kind: lang.ErrorKind_ERROR_INVALID, Message: "only the caller is asked"}
		}
		if f.pane == 0 {
			return nil, worldtest.NotFound("the caller is in no pane")
		}
		return lang.NewRecord(r.GetFields()[0].Is(lang.PaneValue(f.pane))), nil
	case *lang.OptionSet:
		if r.GetScope() != lang.OptionScope_OPTION_SCOPE_TAB || r.GetTarget().GetCaller() == nil {
			return nil, &lang.WorldError{Kind: lang.ErrorKind_ERROR_INVALID, Message: "not the caller's window"}
		}
		f.mu.Lock()
		f.options[r.GetName()] = r.GetValue().GetText()
		f.mu.Unlock()
		return nil, nil
	}
	return nil, worldtest.Failed("pr asks only Query and OptionSet")
}

// useWorld makes f the world for one test: each connection is a new one to it.
func useWorld(t *testing.T, f *fakeWorld) {
	t.Helper()
	if f.options == nil {
		f.options = map[string]string{}
	}
	before := connectWorld
	connectWorld = func(context.Context) (*lang.World, error) { return worldtest.New(t, f.answer).World, nil }
	paneOnce, pane = sync.Once{}, ""
	t.Cleanup(func() { connectWorld, paneOnce, pane = before, sync.Once{}, "" })
}

// A record names the caller's pane only from a session; with none it names no pane and
// asks the world nothing.
func TestARecordNamesThePaneOnlyFromASession(t *testing.T) {
	f := &fakeWorld{pane: 7}
	useWorld(t, f)
	if got := sessionPane(""); got != "" {
		t.Fatalf("no session named pane %q", got)
	}
	if got := sessionPane("one"); got != "%7" {
		t.Fatalf("pane %q, want %%7", got)
	}
}

// The Linear sign-in link is handed to the PC through the caller's world (outside open):
// the browser is no longer the world's, so it outlives the command (kb
// ordos-windows-apps-handed-to-windows). pr starts no program of its own for it.
func TestTheSignInLinkIsHandedToThePC(t *testing.T) {
	var fake *worldtest.Fake
	before := connectWorld
	connectWorld = func(context.Context) (*lang.World, error) {
		fake = worldtest.New(t, nil)
		return fake.World, nil
	}
	t.Cleanup(func() { connectWorld = before })
	openBrowser("https://mcp.linear.app/authorize?x=1")
	said := fake.Requests()
	open, ok := said[0].(*lang.OutsideOpen)
	if len(said) != 1 || !ok || len(open.GetProgram().GetArgv()) != 1 || open.GetProgram().GetArgv()[0] != "https://mcp.linear.app/authorize?x=1" {
		t.Fatalf("the world was asked %v, want the link handed outside", fake.Said())
	}
}
