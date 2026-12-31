// Package alchemica is a coding agent with a build system inside: it reads your Jira and GitHub
// work, builds tickets with an AI agent in a sandbox, and waits for your approval before anything
// is pushed.
//
// This package is the entry point for building your own alchemica binary. The stock binary
// (cmd/alchemica) is simply:
//
//	func main() { os.Exit(alchemica.Main()) }
package alchemica

import (
	"os"

	"github.com/code-alchemica/alchemica/internal/cli"
	"github.com/code-alchemica/alchemica/internal/version"
)

// Version is alchemica's version.
const Version = version.Version

// Main runs alchemica's command line with the process's arguments and returns the exit code.
func Main() int { return cli.Main(os.Args[1:]) }
