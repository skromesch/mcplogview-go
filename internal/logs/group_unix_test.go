//go:build !windows

package logs

import (
	"strconv"
	"syscall"
)

const endsGroups = true

func alive(pid string) bool {
	n, err := strconv.Atoi(pid)
	return err == nil && syscall.Kill(n, 0) == nil
}
