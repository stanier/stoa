package main

import (
	"flag"
	"log"

	"github.com/stanier/stoa/internal/mcpserver"
	"github.com/stanier/stoa/internal/mcpserver/filesystem"
	"github.com/stanier/stoa/internal/mcpserver/sandbox"
)

const (
	serverName    = "mcp-filesystem"
	serverVersion = "0.1.0"
)

func main() {
	f := mcpserver.RegisterCommonFlags()
	rootDir := flag.String("root", ".", "Root directory for filesystem operations")
	sbFlags := sandbox.RegisterFlags()
	flag.Parse()

	mcpserver.SetupLogging(*f.LogFile)
	log.Printf("Starting %s v%s", serverName, serverVersion)
	log.Printf("Root directory: %s", *rootDir)

	sbMode, sbExtra, err := sbFlags.Parse()
	if err != nil {
		log.Fatalf("%v", err)
	}

	// NewServer creates the root if needed and resolves symlinks in it, so
	// the sandbox is applied to the same directory the server confines to.
	fsServer, err := filesystem.NewServer(*rootDir, serverName, serverVersion)
	if err != nil {
		log.Fatalf("Failed to create filesystem server: %v", err)
	}
	if _, err := sandbox.Apply(sbMode, sandbox.FilesystemPolicy(fsServer.RootDir(), sbExtra)); err != nil {
		log.Fatalf("%v", err)
	}
	mcpserver.Serve(fsServer, f)
}
