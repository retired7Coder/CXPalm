package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"cxpalm/internal/desktop"
)

func main() {
	if err := desktop.RunCodexProxy(context.Background(), os.Args[1:]); err != nil {
		var childExit *exec.ExitError
		if errors.As(err, &childExit) {
			os.Exit(childExit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "CXPalm Codex bridge:", err)
		os.Exit(1)
	}
}
