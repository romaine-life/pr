package pr

import (
	"os"
	"os/exec"
	"os/signal"

	"forgejo.romaine.life/romaine-life/strip-protocol"
)

// The hold: while a tool that holds runs, the Claude Code or Codex session in its tmux
// window is waiting on it, not finished, so the Stop hook plays no done sound and leaves
// the window's tab colour (HOMECFG-102). strip-owner owns it (records.Hold): the tool
// holds a connection to it while it runs, and the hold ends with the connection, however
// the tool ends (AHT-69). Outside a session there is none, and CLAUDE_WAIT=off skips it.
const holdOption = "@claude-hold"

// Hold holds this session's window until release. Interrupting the tool lets go too.
func Hold(label string) (release func()) {
	pane, session := os.Getenv("TMUX_PANE"), CurrentSession()
	if pane == "" || session == "" || os.Getenv("CLAUDE_WAIT") == "off" {
		return func() {}
	}
	let, err := records.Hold(session, label)
	if err != nil {
		return func() {}
	}
	// strip-owner puts the hold on the window as its records change, a moment later; the
	// turn that started this tool may end sooner, so the window shows it now. Only
	// strip-owner takes it off.
	exec.Command(TmuxProgram(), "set", "-w", "-t", pane, holdOption, label).Run()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	go func() {
		<-signals
		let()
		os.Exit(130)
	}()
	return func() {
		signal.Stop(signals)
		let()
	}
}

// showHold puts a wait strip-owner already records on this session's window at once,
// for the same reason Hold does.
func showHold(label string) {
	if pane := os.Getenv("TMUX_PANE"); pane != "" && CurrentSession() != "" && os.Getenv("CLAUDE_WAIT") != "off" {
		exec.Command(TmuxProgram(), "set", "-w", "-t", pane, holdOption, label).Run()
	}
}
