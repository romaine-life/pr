package pr

import (
	"flag"
	"fmt"
	"os"
)

// Args reads the PR from the front of the command line, or prints the usage and
// exits; it returns the PR and the arguments after it.
func Args(tool, rest string) (Ref, []string) { return ArgsOf(tool, rest, os.Args[1:]) }

// ArgsOf is Args on the arguments given, for a tool whose subcommand comes first
// (pull-request status <PR>): it reads the PR from the front of args, or prints the
// usage and exits, and returns the PR and the arguments after it.
func ArgsOf(tool, rest string, args []string) (Ref, []string) {
	ref, used, err := ParseRef(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "usage: %s <owner/repo> <number> | <PR URL> %s\n", tool, rest)
		os.Exit(2)
	}
	return ref, args[used:]
}

// Flags is a flag set that exits 2 on a bad flag, as the tools always have.
func Flags(tool string) *flag.FlagSet {
	return flag.NewFlagSet(tool, flag.ExitOnError)
}

// Exit ends the tool: 1 with the error on stderr, else 0.
func Exit(tool string, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", tool, err)
		os.Exit(1)
	}
	os.Exit(0)
}
