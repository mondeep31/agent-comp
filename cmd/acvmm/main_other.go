//go:build !linux

// Command acvmm is agent-comp's privileged VM helper. It runs on Linux only.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "acvmm: runs on linux only")
	os.Exit(1)
}
