//go:build !windows

package cli

import "os"

func enableDashboardOutput(_ *os.File) (func(), error) {
	return func() {}, nil
}
