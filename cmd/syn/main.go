// Command syn keeps a project folder in sync between two machines.
package main

import (
	"os"

	"github.com/TheSorry404/synonym/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
