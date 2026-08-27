package main

import (
	"fmt"
	"os"
)

const version = "0.0.0-dev"

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Printf("icoop version %s\n", version)
		return
	}

	fmt.Fprintln(os.Stderr, "icoop: ACP instance engine")
	fmt.Fprintln(os.Stderr, "usage: icoop COMMAND [OPTIONS]")
	fmt.Fprintln(os.Stderr, "commands: daemon, run, ps, exec, logs, stop, resume, load, version")
	os.Exit(2)
}
