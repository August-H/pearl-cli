//go:build !windows

package daemon

import "syscall"

func fakeProcessGroupID() int {
	pgid, err := syscall.Getpgid(0)
	if err != nil {
		return 0
	}
	return pgid
}
