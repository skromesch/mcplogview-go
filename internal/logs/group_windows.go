package logs

import "os/exec"

// OwnGroup does nothing here: only cmd itself ends with its context.
func OwnGroup(*exec.Cmd) {}
