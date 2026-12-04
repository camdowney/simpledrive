//go:build !unix

package syncclient

import "os/exec"

func detach(*exec.Cmd) {}
