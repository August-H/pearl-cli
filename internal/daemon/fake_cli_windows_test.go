//go:build windows

package daemon

func fakeProcessGroupID() int {
	return 0
}
