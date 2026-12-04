// Command launchit is the single binary for the whole platform: control
// plane, node agent, ingress router and CLI.
package main

import (
	"os"

	"github.com/launchit/launchit/internal/cli"
)

func main() { cli.Main(os.Args[1:]) }
