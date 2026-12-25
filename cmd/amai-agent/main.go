package main

import (
	"os"

	"amai-agent/internal/cli"
)

// version is set by the release build.
var version = "dev"

func main() { os.Exit(cli.Main(version)) }
