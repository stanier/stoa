package main

import (
	"flag"
	"log"
	"os"

	"github.com/stanier/stoa/internal/mcpserver"
	"github.com/stanier/stoa/internal/mcpserver/memory"
)

const (
	serverName    = "mcp-memory"
	serverVersion = "0.1.0"
)

func main() {
	f           := mcpserver.RegisterCommonFlags()
	storagePath := flag.String("storage", "", "Path to memory storage file (default: $MEMORY_DB_PATH, else ~/.config/stoa/memory.json)")
	maxEntries  := flag.Int("max-entries", 10000, "Maximum number of memory entries per store (0 for unlimited)")
	requireUser := flag.Bool("require-user", false, "Refuse calls that don't say which user they are for, so users never share entries")
	flag.Parse()

	// The docker config sets MEMORY_DB_PATH to a file on the mounted volume;
	// without this the server wrote to the container's home directory and
	// lost everything when the container was recreated.
	if *storagePath == "" {
		*storagePath = os.Getenv("MEMORY_DB_PATH")
	}

	mcpserver.SetupLogging(*f.LogFile)
	log.Printf("Starting %s v%s", serverName, serverVersion)
	if *storagePath != "" {
		log.Printf("Storage: %s", *storagePath)
	} else {
		log.Printf("Storage: default (~/.config/stoa/memory.json)")
	}
	if *maxEntries > 0 {
		log.Printf("Max entries: %d", *maxEntries)
	} else {
		log.Printf("Max entries: unlimited")
	}

	memServer, err := memory.NewServer(*storagePath, serverName, serverVersion, *maxEntries)
	if err != nil {
		log.Fatalf("Failed to create memory server: %v", err)
	}
	if *requireUser {
		log.Printf("Requiring a user on every call")
		memServer.RequireUser(true)
	}
	mcpserver.Serve(memServer, f)
}
