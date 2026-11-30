package pr

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// What this PC has installed is at-update's record, %LOCALAPPDATA%\at-update\tools.json
// (os.UserCacheDir, as at-update reads it), by repo; a PC without one has installed
// nothing, whatever home-sync's old ~/.home-sync/tools.json lists (AHT-231).
func TestReadInstalledReadsAtUpdatesRecord(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("LOCALAPPDATA", cache)   // Windows
	t.Setenv("XDG_CACHE_HOME", cache) // Linux
	home := t.TempDir()
	t.Setenv("USERPROFILE", home) // Windows
	t.Setenv("HOME", home)
	file, err := InstalledRecord()
	if err != nil || file != filepath.Join(cache, "at-update", "tools.json") {
		t.Fatalf("record at %q, %v", file, err)
	}
	if got, err := ReadInstalled(); err != nil || len(got) != 0 {
		t.Fatalf("no record: %v %v", got, err)
	}
	old := filepath.Join(home, ".home-sync", "tools.json")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte(`[{"tool": "at-claude", "repo": "romaine-life/at-claude", "tag": "v0.1.299", "entry": "at-claude.exe"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadInstalled(); err != nil || len(got) != 0 {
		t.Fatalf("home-sync's old record was read: %v %v", got, err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	record := `[{"tool": "at-claude", "repo": "romaine-life/at-claude", "tag": "v0.1.300", "entry": "at-claude.exe"},
		{"tool": "spt", "repo": "romaine-life/spotify-player", "tag": "v2", "entry": "spotify_player.exe"}]`
	if err := os.WriteFile(file, []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadInstalled()
	want := map[string]Install{
		"romaine-life/at-claude":      {Tool: "at-claude", Repo: "romaine-life/at-claude", Tag: "v0.1.300"},
		"romaine-life/spotify-player": {Tool: "spt", Repo: "romaine-life/spotify-player", Tag: "v2"},
	}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("%v %v", got, err)
	}
}
