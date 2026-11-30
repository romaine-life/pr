package pr

import "testing"

func TestCurrentSessionPrefersCodex(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "stale-claude")
	t.Setenv("CODEX_SESSION_ID", "codex-session")
	t.Setenv("CODEX_THREAD_ID", "codex-thread")
	if CurrentSession() != "codex-thread" {
		t.Fatal(CurrentSession())
	}
	t.Setenv("CODEX_THREAD_ID", "")
	if CurrentSession() != "codex-session" {
		t.Fatal(CurrentSession())
	}
	t.Setenv("CODEX_SESSION_ID", "")
	if CurrentSession() != "stale-claude" {
		t.Fatal(CurrentSession())
	}
}
