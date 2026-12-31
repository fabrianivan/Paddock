//! `paddock serve`, `paddock build WEB-12`, …: the jobs side of Paddock.
//!
//! Tickets, checks and approvals live in a Python program that is installed
//! as `alchemica`. `paddock` hands its commands over, so there is one command
//! to remember.

use std::path::PathBuf;
use std::process::{Command, ExitCode};

/// Everything `alchemica --help` lists.
pub const COMMANDS: &[&str] = &[
    "setup",
    "init",
    "doctor",
    "serve",
    "build",
    "jobs",
    "logs",
    "approve",
    "cancel",
    "retry",
    "say",
    "step",
    "steps",
    "do",
    "run",
    "companies",
    "jira",
    "gh",
    "worker",
    "keygen",
    "llm-proxy",
    "egress-proxy",
];

pub const HELP: &str = "\
Jobs (tickets built by an agent, approved by you):
  setup             Connect Jira, GitHub and Claude
  serve             Start the dashboard and run jobs
  build WEB-12      Build a ticket; also `do \"task api: ...\"`
  jobs, logs, approve, retry, cancel, say, step
  doctor            Check that everything is connected
`paddock <command> --help` explains each. A directory called like one of them
is opened with `paddock ./build`.";

/// The first argument, when it is one of the commands above.
pub fn requested() -> bool {
    std::env::args().nth(1).is_some_and(|first| COMMANDS.contains(&first.as_str()))
}

fn program() -> Option<PathBuf> {
    let name = format!("alchemica{}", std::env::consts::EXE_SUFFIX);
    let beside = std::env::current_exe().ok().and_then(|exe| Some(exe.parent()?.join(&name)));
    let path = std::env::var_os("PATH").unwrap_or_default();
    beside.into_iter().chain(std::env::split_paths(&path).map(|dir| dir.join(&name))).find(|p| p.is_file())
}

/// Runs the command in place of this program.
pub fn run() -> ExitCode {
    let Some(program) = program() else {
        eprintln!("paddock: the jobs side isn't installed. Run ./install.sh in Paddock's folder.");
        return ExitCode::from(1);
    };
    let mut command = Command::new(&program);
    command.args(std::env::args_os().skip(1)).env("PADDOCK_COMMAND", "paddock");
    #[cfg(unix)]
    let error = {
        use std::os::unix::process::CommandExt;
        command.exec()
    };
    #[cfg(not(unix))]
    let error = match command.status() {
        Ok(status) => return ExitCode::from(status.code().unwrap_or(1) as u8),
        Err(e) => e,
    };
    eprintln!("paddock: cannot run {}: {error}", program.display());
    ExitCode::from(1)
}
