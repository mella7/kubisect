// Command kubisect finds the change that broke a Kubernetes app, by experiment.
package main

import (
	"os"

	"github.com/mella7/kubisect/internal/cli"
)

func main() { os.Exit(cli.Execute()) }
