package cli

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/daemon"
	"github.com/August-H/pearl-cli/internal/pearlpaths"
	"github.com/August-H/pearl-cli/internal/store"
)

const serviceLabel = "com.august.pearl"

const daemonUsage = `Usage: pearl daemon <command>

Commands:
  run        Run the daemon in the foreground
  start      Start the daemon in the background
  stop       Stop the running daemon
  restart    Restart the daemon
  status     Show daemon and queue status
  install    Start the daemon automatically at login
  uninstall  Remove the login service`

var daemonCommandDescriptions = map[string]string{
	"run":       "Run the daemon in the foreground",
	"start":     "Start the daemon in the background",
	"stop":      "Stop the running daemon",
	"restart":   "Restart the daemon",
	"status":    "Show daemon and queue status",
	"install":   "Start the daemon automatically at login",
	"uninstall": "Remove the login service",
}

var daemonSubcommands = []string{"run", "start", "stop", "restart", "status", "install", "uninstall"}

func printDaemonSubcommandHelp(subcommand string) {
	fmt.Printf("Usage: pearl daemon %s\n", subcommand)
	if description, ok := daemonCommandDescriptions[subcommand]; ok {
		fmt.Println()
		fmt.Println("  " + description)
	}
}

func runDaemonCommand(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, daemonUsage)
		return 2
	}
	if isHelpArg(args[0]) {
		switch len(args) {
		case 1:
			fmt.Println(daemonUsage)
			return 0
		case 2:
			if _, ok := daemonCommandDescriptions[args[1]]; ok {
				printDaemonSubcommandHelp(args[1])
				return 0
			}
			if suggestion := closestSuggestion(args[1], daemonSubcommands); suggestion != "" {
				fmt.Fprintf(os.Stderr, "Unknown daemon command %q. Did you mean \"pearl daemon %s\"?\n%s\n",
					args[1], suggestion, daemonUsage)
			} else {
				fmt.Fprintf(os.Stderr, "Unknown daemon command %q.\n%s\n", args[1], daemonUsage)
			}
			return 2
		default:
			fmt.Fprintf(os.Stderr, "Unexpected argument %q for pearl daemon help\n%s\n", args[2], daemonUsage)
			return 2
		}
	}
	if _, ok := daemonCommandDescriptions[args[0]]; ok {
		if len(args) == 2 && isHelpArg(args[1]) {
			printDaemonSubcommandHelp(args[0])
			return 0
		}
		if len(args) > 1 {
			fmt.Fprintf(os.Stderr, "Unexpected argument %q for pearl daemon %s\nUsage: pearl daemon %s\n",
				args[1], args[0], args[0])
			return 2
		}
	}
	switch args[0] {
	case "run":
		if _, err := agent.EnsureAgentSettings(); err != nil {
			return printError("Settings", err)
		}
		paths, err := pearlpaths.Resolve()
		if err != nil {
			return printError("Daemon", err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		fmt.Println("Pearl daemon listening at", paths.Socket)
		runner := daemon.HarnessRunner{
			Pearl: daemon.PearlRunner{}, Codex: daemon.CodexRunner{},
			Claude: daemon.ClaudeRunner{}, Antigravity: daemon.AntigravityRunner{},
		}
		if err := daemon.Run(ctx, paths, runner); err != nil {
			return printError("Daemon", err)
		}
		return 0
	case "start":
		return startDaemon()
	case "stop":
		return stopDaemon()
	case "restart":
		return restartDaemon()
	case "status":
		return printDaemonStatus()
	case "install":
		if err := installService(); err != nil {
			return printError("Install", err)
		}
		return 0
	case "uninstall":
		if err := uninstallService(); err != nil {
			return printError("Uninstall", err)
		}
		return 0
	default:
		if suggestion := closestSuggestion(args[0], daemonSubcommands); suggestion != "" {
			fmt.Fprintf(os.Stderr, "Invalid command %q. Did you mean \"pearl daemon %s\"?\n",
				"daemon "+args[0], suggestion)
			return 2
		}
		return printInvalidCommand("daemon " + args[0])
	}
}

func stopDaemon() int {
	client, err := newDaemonClient()
	if err != nil {
		return printError("Daemon", err)
	}
	return stopDaemonWithClient(client, 5*time.Second)
}

func stopDaemonWithClient(client *daemonClient, waitTimeout time.Duration) int {
	statusContext, statusCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_, statusErr := client.status(statusContext)
	statusCancel()
	if statusErr != nil {
		fmt.Println("Pearl daemon is already stopped")
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := client.shutdown(ctx)
	cancel()
	if err != nil {
		return printError("Daemon", err)
	}
	if err := waitForDaemonStop(client, waitTimeout); err != nil {
		return printError("Daemon", fmt.Errorf("shutdown requested, but %w", err))
	}
	fmt.Println("Pearl daemon stopped")
	return 0
}

func restartDaemon() int {
	return restartDaemonWithStart(startDaemon)
}

func restartDaemonWithStart(start func() int) int {
	client, err := newDaemonClient()
	if err != nil {
		return printError("Daemon", err)
	}
	statusContext, statusCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_, statusErr := client.status(statusContext)
	statusCancel()
	if statusErr == nil {
		shutdownContext, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = client.shutdown(shutdownContext)
		shutdownCancel()
		if err != nil {
			return printError("Daemon", err)
		}
		fmt.Println("Pearl daemon is stopping")
		if err := waitForDaemonStop(client, 5*time.Second); err != nil {
			return printError("Daemon", err)
		}
	}
	return start()
}

func waitForDaemonStop(client *daemonClient, timeout time.Duration) error {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := client.status(ctx)
		cancel()
		if err != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("Pearl daemon did not stop")
}

func startDaemon() int {
	client, err := newDaemonClient()
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, statusErr := client.status(ctx)
		cancel()
		if statusErr == nil {
			fmt.Println("Pearl daemon is already running")
			return 0
		}
	}
	paths, err := pearlpaths.Resolve()
	if err != nil {
		return printError("Daemon", err)
	}
	if err := pearlpaths.Ensure(paths); err != nil {
		return printError("Daemon", err)
	}
	executable, err := frontendExecutable()
	if err != nil {
		return printError("Daemon", err)
	}
	logFile, err := os.OpenFile(paths.Log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return printError("Daemon", err)
	}
	if err := logFile.Chmod(0o600); err != nil {
		_ = logFile.Close()
		return printError("Daemon", err)
	}
	command := exec.Command(executable, "daemon", "run")
	command.Stdin = nil
	command.Stdout = logFile
	command.Stderr = logFile
	configureDetachedProcess(command)
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		return printError("Daemon", err)
	}
	_ = command.Process.Release()
	_ = logFile.Close()

	client, err = newDaemonClient()
	if err != nil {
		return printError("Daemon", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := waitForDaemonStart(ctx, client); err == nil {
		fmt.Println("Pearl daemon started")
		return 0
	}
	return printError("Daemon", daemonStartFailureError(paths.Log))
}

func daemonStartFailureError(logPath string) error {
	if last := lastMeaningfulLogLine(logPath); last != "" {
		return fmt.Errorf("did not start (%s); inspect %s", last, logPath)
	}
	return fmt.Errorf("did not start; inspect %s", logPath)
}

func lastMeaningfulLogLine(logPath string) string {
	file, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer file.Close()
	const tailBytes int64 = 8192
	if info, statErr := file.Stat(); statErr == nil && info.Size() > tailBytes {
		_, _ = file.Seek(-tailBytes, io.SeekEnd)
	}
	content, err := io.ReadAll(io.LimitReader(file, tailBytes))
	if err != nil {
		return ""
	}
	lines := strings.Split(string(content), "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		line := strings.TrimSpace(singleLineTableText(lines[index]))
		if line == "" {
			continue
		}
		runes := []rune(line)
		if len(runes) > 200 {
			return string(runes[:197]) + "..."
		}
		return line
	}
	return ""
}

func waitForDaemonStart(ctx context.Context, client *daemonClient) error {
	// Most daemons are ready within a few milliseconds. Check promptly, then
	// back off to avoid busy polling during a slow migration or restart.
	delay := 5 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		requestContext, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, err := client.status(requestContext)
		cancel()
		if err == nil {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, 100*time.Millisecond)
	}
}

func printDaemonStatus() int {
	client, err := newDaemonClient()
	if err != nil {
		return printError("Status", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	status, err := client.status(ctx)
	if err != nil {
		fmt.Println("Pearl daemon is stopped")
		fmt.Println("Run \"pearl daemon start\" to start it in the background.")
		return 1
	}
	var waitingIDs []string
	var jobsErr error
	waitingCount := 0
	if waiting, ok := status["waiting_input_jobs"].(float64); ok && int(waiting) > 0 {
		waitingCount = int(waiting)
		jobs, err := client.jobs(ctx)
		if err != nil {
			jobsErr = err
		} else {
			for _, job := range jobs {
				if job.Status == store.JobWaitingInput {
					waitingIDs = append(waitingIDs, job.ID)
				}
			}
		}
	}
	writeDaemonStatus(os.Stdout, status, waitingIDs, waitingCount, jobsErr)
	return 0
}

func writeDaemonStatus(
	output io.Writer,
	status map[string]any,
	waitingIDs []string,
	waitingCount int,
	jobsErr error,
) {
	fmt.Fprintln(output, "Pearl daemon is running")
	if resources, ok := status["resources"].(map[string]any); ok {
		if limits, ok := resources["limits"].(map[string]any); ok {
			if concurrency, ok := limits["max_concurrency"].(float64); ok {
				fmt.Fprintln(output, "Concurrency limit:", int(concurrency))
			}
		}
		if usage, ok := resources["usage"].(map[string]any); ok {
			tokens, _ := usage["tokens"].(float64)
			cost, _ := usage["cost_usd"].(float64)
			fmt.Fprintln(output, "Recorded usage:", formatRecordedUsage(tokens, cost))
		}
		if reason, _ := resources["exhausted"].(string); reason != "" {
			fmt.Fprintln(output, "Dispatch paused:", reason)
		}
	}
	if current, _ := status["current_job_id"].(string); current != "" {
		fmt.Fprintln(output, "Current job:", current)
	}
	if queued, ok := status["queued_jobs"].(float64); ok {
		fmt.Fprintln(output, "Queued jobs:", int(queued))
	}
	if waitingCount <= 0 {
		return
	}
	if jobsErr != nil {
		fmt.Fprintln(output, "Jobs waiting for input:", waitingCount)
		fmt.Fprintln(output, "Run \"pearl respond <job-id>\" or open \"pearl\" to answer.")
		return
	}
	if len(waitingIDs) == 0 {
		return
	}
	const displayLimit = 3
	displayed := waitingIDs
	suffix := ""
	if len(waitingIDs) > displayLimit {
		displayed = waitingIDs[:displayLimit]
		suffix = fmt.Sprintf(", and %d more", len(waitingIDs)-displayLimit)
	}
	fmt.Fprintln(output, "Waiting for input:", strings.Join(displayed, ", ")+suffix)
	if len(waitingIDs) == 1 {
		fmt.Fprintf(output, "Run \"pearl respond %s\" or open \"pearl\" to answer.\n", waitingIDs[0])
	} else {
		fmt.Fprintln(output, "Run \"pearl respond <job-id>\" or open \"pearl\" to answer.")
	}
}

func formatRecordedUsage(tokens, cost float64) string {
	tokenCount := int64(math.Round(tokens))
	unit := "tokens"
	if tokenCount == 1 {
		unit = "token"
	}
	summary := formatCommaInt(tokenCount) + " " + unit
	if cost > 0 {
		summary += ", " + formatUSD(cost)
	}
	return summary
}

func formatCommaInt(value int64) string {
	negative := value < 0
	raw := strconv.FormatInt(value, 10)
	if negative {
		raw = raw[1:]
	}
	if len(raw) <= 3 {
		if negative {
			return "-" + raw
		}
		return raw
	}
	var out strings.Builder
	if negative {
		out.WriteByte('-')
	}
	rem := len(raw) % 3
	if rem > 0 {
		out.WriteString(raw[:rem])
		if len(raw) > rem {
			out.WriteByte(',')
		}
	}
	for index := rem; index < len(raw); index += 3 {
		if index > rem {
			out.WriteByte(',')
		}
		out.WriteString(raw[index : index+3])
	}
	return out.String()
}

func formatUSD(cost float64) string {
	if cost >= 0.01 {
		return fmt.Sprintf("$%.2f", cost)
	}
	return fmt.Sprintf("$%.4f", cost)
}

func installService() error {
	executable, err := frontendExecutable()
	if err != nil {
		return err
	}
	paths, err := pearlpaths.Resolve()
	if err != nil {
		return err
	}
	if err := pearlpaths.Ensure(paths); err != nil {
		return err
	}
	logFile, err := os.OpenFile(paths.Log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := logFile.Chmod(0o600); err != nil {
		_ = logFile.Close()
		return err
	}
	if err := logFile.Close(); err != nil {
		return err
	}
	if err := stopIdleDaemonForInstall(); err != nil {
		return err
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return err
	}

	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		serviceDirectory := filepath.Join(home, "Library", "LaunchAgents")
		servicePath := filepath.Join(serviceDirectory, serviceLabel+".plist")
		if err := os.MkdirAll(serviceDirectory, 0o755); err != nil {
			return err
		}
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array><string>%s</string><string>daemon</string><string>run</string></array>
<key>WorkingDirectory</key><string>%s</string>
<key>EnvironmentVariables</key><dict>
<key>PEARL_CONFIG_DIR</key><string>%s</string>
<key>PEARL_SOCKET</key><string>%s</string>
</dict>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
<key>StandardOutPath</key><string>%s</string>
<key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, serviceLabel, html.EscapeString(executable), html.EscapeString(workingDirectory),
			html.EscapeString(paths.Directory), html.EscapeString(paths.Socket),
			html.EscapeString(paths.Log), html.EscapeString(paths.Log))
		if err := os.WriteFile(servicePath, []byte(plist), 0o644); err != nil {
			return err
		}
		domain := "gui/" + strconv.Itoa(os.Getuid())
		_ = exec.Command("launchctl", "bootout", domain+"/"+serviceLabel).Run()
		if output, err := exec.Command("launchctl", "bootstrap", domain, servicePath).CombinedOutput(); err != nil {
			return fmt.Errorf("launchctl bootstrap: %w: %s", err, output)
		}
		fmt.Println("Installed and started", servicePath)
		return nil
	case "linux":
		userConfig, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		serviceDirectory := filepath.Join(userConfig, "systemd", "user")
		servicePath := filepath.Join(serviceDirectory, "pearl.service")
		if err := os.MkdirAll(serviceDirectory, 0o755); err != nil {
			return err
		}
		unit := fmt.Sprintf(`[Unit]
Description=Pearl single-agent daemon

[Service]
ExecStart=%s daemon run
WorkingDirectory=%s
Environment=PEARL_CONFIG_DIR=%s
Environment=PEARL_SOCKET=%s
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
`, strconv.Quote(executable), strconv.Quote(workingDirectory),
			strconv.Quote(paths.Directory), strconv.Quote(paths.Socket))
		if err := os.WriteFile(servicePath, []byte(unit), 0o644); err != nil {
			return err
		}
		if output, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %w: %s", err, output)
		}
		if output, err := exec.Command("systemctl", "--user", "enable", "--now", "pearl.service").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl enable: %w: %s", err, output)
		}
		fmt.Println("Installed and started", servicePath)
		return nil
	default:
		return errors.New("service installation is supported on macOS and Linux")
	}
}

func stopIdleDaemonForInstall() error {
	client, err := newDaemonClient()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	status, err := client.status(ctx)
	cancel()
	if err != nil {
		return nil
	}
	if current, _ := status["current_job_id"].(string); current != "" {
		return fmt.Errorf("job %s is running; wait for it or cancel it before installing the service", current)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	err = client.shutdown(ctx)
	cancel()
	if err != nil {
		return fmt.Errorf("stop existing daemon before install: %w", err)
	}
	if err := waitForDaemonStop(client, 5*time.Second); err != nil {
		return fmt.Errorf("existing %w", err)
	}
	return nil
}

func uninstallService() error {
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		servicePath := filepath.Join(home, "Library", "LaunchAgents", serviceLabel+".plist")
		domain := "gui/" + strconv.Itoa(os.Getuid())
		_ = exec.Command("launchctl", "bootout", domain+"/"+serviceLabel).Run()
		if err := os.Remove(servicePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Println("Uninstalled", servicePath)
		return nil
	case "linux":
		_ = exec.Command("systemctl", "--user", "disable", "--now", "pearl.service").Run()
		userConfig, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		servicePath := filepath.Join(userConfig, "systemd", "user", "pearl.service")
		if err := os.Remove(servicePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		fmt.Println("Uninstalled", servicePath)
		return nil
	default:
		return errors.New("service installation is supported on macOS and Linux")
	}
}
