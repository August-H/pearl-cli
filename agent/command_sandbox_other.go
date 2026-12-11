//go:build !darwin && !linux

package agent

func sandboxCommand(commandSandbox, string, []string, string) (string, []string, error) {
	return "", nil, errNoSandbox
}
