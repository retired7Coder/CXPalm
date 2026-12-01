//go:build !windows

package antigravityacp

import "os/exec"

func configureProcess(*exec.Cmd) {}
