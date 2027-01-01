package main

import (
	"os"

	"github.com/beint-no/smie/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:]))
}
