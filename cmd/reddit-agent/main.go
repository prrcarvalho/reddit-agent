package main

import (
	"os"

	"github.com/prrcarvalho/reddit-agent/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
