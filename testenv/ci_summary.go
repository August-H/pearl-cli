//go:build ignore

package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

type testEvent struct {
	Action     string  `json:"Action"`
	Package    string  `json:"Package"`
	ImportPath string  `json:"ImportPath"`
	Test       string  `json:"Test"`
	Elapsed    float64 `json:"Elapsed"`
	Output     string  `json:"Output"`
}

type pkgStats struct {
	Passed  int
	Failed  int
	Skipped int
	Elapsed float64
	Status  string
}

type testFailure struct {
	Package string
	Test    string
	Output  string
}

func main() {
	eventsPath := flag.String("events", "", "path to go test -json output")
	coverPath := flag.String("cover", "", "path to go test -coverprofile output")
	title := flag.String("title", "Go Test Summary", "section title")
	flag.Parse()

	if *eventsPath == "" {
		fmt.Fprintln(os.Stderr, "-events is required")
		os.Exit(2)
	}

	eventsFile, err := os.Open(*eventsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open events: %v\n", err)
		os.Exit(1)
	}
	defer eventsFile.Close()

	pkgs := map[string]*pkgStats{}
	testOutput := map[string]*strings.Builder{}
	buildOutput := map[string]*strings.Builder{}
	var failures []testFailure

	scanner := bufio.NewScanner(eventsFile)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	for scanner.Scan() {
		line := strings.TrimPrefix(scanner.Text(), "\uFEFF")
		var ev testEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Action == "build-output" && ev.ImportPath != "" {
			buf, exists := buildOutput[ev.ImportPath]
			if !exists {
				buf = &strings.Builder{}
				buildOutput[ev.ImportPath] = buf
			}
			if buf.Len() < 8192 {
				buf.WriteString(ev.Output)
			}
			continue
		}
		if ev.Action == "build-fail" && ev.ImportPath != "" {
			var out string
			if buf, exists := buildOutput[ev.ImportPath]; exists {
				out = strings.TrimSpace(buf.String())
				delete(buildOutput, ev.ImportPath)
			}
			failures = append(failures, testFailure{
				Package: ev.ImportPath,
				Test:    "[build failed]",
				Output:  out,
			})
			continue
		}
		if ev.Package == "" {
			continue
		}
		stat, ok := pkgs[ev.Package]
		if !ok {
			stat = &pkgStats{}
			pkgs[ev.Package] = stat
		}
		key := ev.Package + "::" + ev.Test
		switch ev.Action {
		case "output":
			buf, exists := testOutput[key]
			if !exists {
				buf = &strings.Builder{}
				testOutput[key] = buf
			}
			if buf.Len() < 8192 {
				buf.WriteString(ev.Output)
			}
		case "pass":
			if ev.Test != "" {
				stat.Passed++
				delete(testOutput, key)
			} else {
				stat.Status = "pass"
				stat.Elapsed = ev.Elapsed
				delete(testOutput, key)
			}
		case "fail":
			if ev.Test != "" {
				stat.Failed++
				var out string
				if buf, exists := testOutput[key]; exists {
					out = strings.TrimSpace(buf.String())
					delete(testOutput, key)
				}
				failures = append(failures, testFailure{
					Package: ev.Package,
					Test:    ev.Test,
					Output:  out,
				})
			} else {
				stat.Status = "fail"
				stat.Elapsed = ev.Elapsed
				if stat.Failed == 0 {
					var out string
					if buf, exists := testOutput[key]; exists {
						out = strings.TrimSpace(buf.String())
					}
					if out != "" {
						failures = append(failures, testFailure{
							Package: ev.Package,
							Test:    "[package failed]",
							Output:  out,
						})
					}
				}
				delete(testOutput, key)
			}
		case "skip":
			if ev.Test != "" {
				stat.Skipped++
				delete(testOutput, key)
			}
		}
	}

	var totalPassed, totalFailed, totalSkipped int
	var totalElapsed float64
	pkgNames := make([]string, 0, len(pkgs))
	for name, stat := range pkgs {
		pkgNames = append(pkgNames, name)
		totalPassed += stat.Passed
		totalFailed += stat.Failed
		totalSkipped += stat.Skipped
		totalElapsed += stat.Elapsed
	}
	sort.Strings(pkgNames)

	var totalCoverage string
	pkgCoverage := map[string]string{}
	if *coverPath != "" {
		if info, err := os.Stat(*coverPath); err == nil && info.Size() > 0 {
			out, err := exec.Command("go", "tool", "cover", "-func="+*coverPath).Output()
			if err == nil {
				totalCoverage = parseTotalCoverage(string(out))
			}
			pkgCoverage = parsePackageCoverage(*coverPath)
		}
	}

	var md strings.Builder
	fmt.Fprintf(&md, "## %s\n\n", *title)
	fmt.Fprintf(&md, "- **Passed:** %d | **Failed:** %d | **Skipped:** %d | **Duration:** %.2fs", totalPassed, totalFailed, totalSkipped, totalElapsed)
	if totalCoverage != "" {
		fmt.Fprintf(&md, " | **Total statement coverage:** %s", totalCoverage)
	}
	md.WriteString("\n\n")

	if len(failures) > 0 {
		md.WriteString("### Failures\n\n")
		for _, f := range failures {
			// Emit a GitHub Actions error annotation on stdout.
			short := strings.ReplaceAll(f.Output, "\n", " ")
			if len(short) > 300 {
				short = short[:300] + "..."
			}
			fmt.Printf("::error title=%s %s::%s\n", trimModule(f.Package), f.Test, short)
			fmt.Fprintf(os.Stderr, "\n--- FAIL: %s %s ---\n%s\n", trimModule(f.Package), f.Test, f.Output)
			fmt.Fprintf(&md, "<details><summary><code>%s</code> — <code>%s</code></summary>\n\n```\n%s\n```\n</details>\n\n", trimModule(f.Package), f.Test, f.Output)
		}
	}

	md.WriteString("### Package breakdown\n\n")
	md.WriteString("| Package | Status | Passed | Failed | Skipped | Time | Coverage |\n")
	md.WriteString("|---|---:|---:|---:|---:|---:|---:|\n")
	for _, name := range pkgNames {
		s := pkgs[name]
		status := s.Status
		if status == "" {
			status = "—"
		}
		cov := pkgCoverage[name]
		if cov == "" {
			cov = "—"
		}
		fmt.Fprintf(&md, "| `%s` | %s | %d | %d | %d | %.2fs | %s |\n",
			trimModule(name), status, s.Passed, s.Failed, s.Skipped, s.Elapsed, cov)
	}
	md.WriteString("\n")

	summaryFile := os.Getenv("GITHUB_STEP_SUMMARY")
	if summaryFile != "" {
		f, err := os.OpenFile(summaryFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			_, _ = f.WriteString(md.String())
			_ = f.Close()
		}
	} else {
		fmt.Print(md.String())
	}
}

func trimModule(pkg string) string {
	return strings.TrimPrefix(pkg, "github.com/August-H/pearl-cli/")
}

func parseTotalCoverage(coverFuncOut string) string {
	lines := strings.Split(strings.TrimSpace(coverFuncOut), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		fields := strings.Fields(lines[i])
		if len(fields) >= 3 && fields[0] == "total:" {
			return fields[len(fields)-1]
		}
	}
	return ""
}

func parsePackageCoverage(coverPath string) map[string]string {
	file, err := os.Open(coverPath)
	if err != nil {
		return nil
	}
	defer file.Close()
	type counts struct {
		covered int64
		total   int64
	}
	byPkg := map[string]*counts{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		colon := strings.IndexByte(fields[0], ':')
		if colon <= 0 {
			continue
		}
		filePath := fields[0][:colon]
		slash := strings.LastIndexByte(filePath, '/')
		if slash <= 0 {
			continue
		}
		pkg := filePath[:slash]
		var stmts, count int64
		fmt.Sscanf(fields[1], "%d", &stmts)
		fmt.Sscanf(fields[2], "%d", &count)
		entry, ok := byPkg[pkg]
		if !ok {
			entry = &counts{}
			byPkg[pkg] = entry
		}
		entry.total += stmts
		if count > 0 {
			entry.covered += stmts
		}
	}
	out := make(map[string]string, len(byPkg))
	for pkg, c := range byPkg {
		if c.total == 0 {
			out[pkg] = "0.0%"
			continue
		}
		out[pkg] = fmt.Sprintf("%.1f%%", float64(c.covered)*100/float64(c.total))
	}
	return out
}
