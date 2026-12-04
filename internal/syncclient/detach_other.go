//go:build !unix

package syncclient

import (
	"os"
	"os/exec"
)

func detach(*exec.Cmd) {}

func reexec(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
