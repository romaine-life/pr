package pr

import (
	"os"
	"path/filepath"
	"runtime"
)

// TmuxProgram is the tmux serving this machine's panes.
func TmuxProgram() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("ProgramFiles"), "at-home", "tmux", "current", "tmux.exe")
	}
	return "tmux"
}
