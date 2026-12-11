package main

import (
	"flag"
	"log"
	"os"

	"github.com/stanier/stoa/internal/mcpserver"
	"github.com/stanier/stoa/internal/mcpserver/sandbox"
	"github.com/stanier/stoa/internal/mcpserver/shellserver"
)

const (
	serverName    = "mcp-shell"
	serverVersion = "0.1.0"
)

func main() {
	f := mcpserver.RegisterCommonFlags()
	workspaceRoot := flag.String("workspace", "/workspace", "Workspace root directory")
	timeout := flag.Int("timeout", 60, "Default command timeout in seconds")
	maxOutput := flag.Int("max-output", 51200, "Max combined stdout+stderr bytes per command")
	sbFlags := sandbox.RegisterFlags()
	sbHome := flag.Bool("sandbox-home", false, "Let commands read $HOME inside the sandbox. Needed by git when ~/.gitconfig exists; only enable where $HOME holds no credentials, e.g. inside a container")
	flag.Parse()

	mcpserver.SetupLogging(*f.LogFile)
	log.Printf("Starting %s v%s (workspace=%s, timeout=%ds, max-output=%d)",
		serverName, serverVersion, *workspaceRoot, *timeout, *maxOutput)

	sbMode, sbExtra, err := sbFlags.Parse()
	if err != nil {
		log.Fatalf("%v", err)
	}
	// The sandbox grants the workspace by path, so it has to exist before
	// the sandbox is applied (commands used to create it lazily).
	if sbMode != sandbox.ModeOff {
		if err := os.MkdirAll(*workspaceRoot, 0o755); err != nil {
			log.Fatalf("Failed to create workspace %s: %v", *workspaceRoot, err)
		}
	}
	// Applied before serving, so every command the server runs inherits it.
	home := ""
	if *sbHome {
		home = os.Getenv("HOME")
	}
	if _, err := sandbox.Apply(sbMode, sandbox.ShellPolicy(*workspaceRoot, home, sbExtra)); err != nil {
		log.Fatalf("%v", err)
	}

	srv := shellserver.NewServer(
		serverName,
		serverVersion,
		shellserver.WithWorkspaceRoot(*workspaceRoot),
		shellserver.WithDefaultTimeout(*timeout),
		shellserver.WithMaxOutputBytes(*maxOutput),
	)
	mcpserver.Serve(srv, f)
}
