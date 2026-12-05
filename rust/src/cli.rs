//! What every pr tool's command line shares (cli.go).

use crate::gh::{Ref, parse_ref};

/// Go's `Args`: reads the PR from the front of the program's own arguments, or prints the
/// usage and exits; it returns the PR and the arguments after it.
pub fn args(tool: &str, rest: &str) -> (Ref, Vec<String>) {
    args_of(tool, rest, &std::env::args().skip(1).collect::<Vec<_>>())
}

/// Args on the arguments given, for a tool whose subcommand comes first (pull-request
/// status <PR>): it reads the PR from the front of args, or prints the usage and exits, and
/// returns the PR and the arguments after it.
pub fn args_of(tool: &str, rest: &str, args: &[String]) -> (Ref, Vec<String>) {
    match parse_ref(args) {
        Ok((r, used)) => (r, args[used..].to_vec()),
        Err(_) => {
            eprintln!("usage: {tool} <owner/repo> <number> | <PR URL> {rest}");
            std::process::exit(2);
        }
    }
}

/// A flag set that exits 2 on a bad flag, as the tools always have.
pub fn flags(tool: &str) -> goflag::FlagSet {
    goflag::FlagSet::new(tool, goflag::ErrorHandling::ExitOnError)
}

/// Ends the tool: 1 with the error on stderr, else 0.
pub fn exit(tool: &str, err: Option<&dyn std::fmt::Display>) -> ! {
    if let Some(err) = err {
        eprintln!("{tool}: {err}");
        std::process::exit(1);
    }
    std::process::exit(0);
}
