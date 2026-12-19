package cli

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/August-H/pearl-cli/internal/store"
)

func benchDashboardJobs(count int, now time.Time) []store.Job {
	jobs := make([]store.Job, count)
	harnesses := []string{store.HarnessCodex, store.HarnessClaude, store.HarnessPearl, store.HarnessAntigravity}
	providers := []string{"chatgpt", "claude", "antigravity", ""}
	for i := range jobs {
		created := now.Add(-time.Duration(i*7+15) * time.Second)
		started := created.Add(2 * time.Second)
		status := store.JobRunning
		question := ""
		switch {
		case i < 5:
			status = store.JobWaitingInput
			question = fmt.Sprintf("Should job-%03d apply migration step %d to the production schema and regenerate SQLite indexes?", i, i+1)
		case i%5 == 0:
			status = store.JobQueued
		case i%7 == 0:
			status = store.JobCompleted
		}
		jobs[i] = store.Job{
			ID:            fmt.Sprintf("job-%03d-refactor-worker", i),
			Status:        status,
			Prompt:        fmt.Sprintf("Refactor module %03d to reduce lock contention, improve TUI frame latency, and verify race-free execution across workers.", i),
			Question:      question,
			WorkspaceRoot: fmt.Sprintf("/Users/developer/workspace/service-%02d", i%12),
			Harness:       harnesses[i%len(harnesses)],
			Provider:      providers[i%len(providers)],
			Model:         "claude-sonnet-4-6",
			CreatedAt:     created,
			StartedAt:     &started,
		}
	}
	return jobs
}

func benchTranscriptSections(lineCount int) (store.Job, []jobViewSection) {
	now := time.Date(2026, time.December, 13, 10, 0, 0, 0, time.UTC)
	started := now.Add(-12 * time.Minute)
	finished := now.Add(-2 * time.Minute)
	job := store.Job{
		ID:            "job-transcript-5000",
		Status:        store.JobCompleted,
		Prompt:        "Investigate TUI rendering latency and optimize frame diffing across all views.",
		WorkspaceRoot: "/Users/developer/workspace/pearl-cli",
		Harness:       store.HarnessCodex,
		Model:         "claude-sonnet-4-6",
		Verification:  "passed",
		CreatedAt:     started,
		StartedAt:     &started,
		FinishedAt:    &finished,
	}

	transcript := make([]string, 0, lineCount)
	for len(transcript) < lineCount {
		turn := len(transcript) / 25
		transcript = append(transcript,
			"[user]",
			fmt.Sprintf("  Step %d: inspect frame buffer diffing and check whether error handling preserves ANSI state.", turn),
			"[assistant reasoning]",
			fmt.Sprintf("  Checking line %d:\tcomparing previous row buffer against next row buffer to find minimal cursor movement and avoid full screen clears over SSH.", len(transcript)),
			fmt.Sprintf("  Also verifying UTF-8 wrapping behavior when lines exceed 120 columns with embedded tabs\tand long identifiers like renderJobViewScreenWithSearch_%04d.", turn),
			fmt.Sprintf("[tool call] run_command go test ./cli -run TestDashboard -count=1 # step %d", turn),
			"[tool result: run_command]",
			fmt.Sprintf("  ok  github.com/August-H/pearl-cli/cli 0.%03ds (no error detected in batch %d)", (turn*13)%900+100, turn),
			"[assistant]",
		)
		for j := 0; j < 16 && len(transcript) < lineCount; j++ {
			if (turn+j)%17 == 0 {
				transcript = append(transcript, fmt.Sprintf("  line %04d: transient error retry succeeded after flushing buffered terminal output cleanly without flicker.", len(transcript)))
			} else if j%4 == 0 {
				transcript = append(transcript, fmt.Sprintf("  line %04d: %s", len(transcript), strings.Repeat("rendering pipeline benchmark payload with wrapping words ", 3)))
			} else {
				transcript = append(transcript, fmt.Sprintf("  line %04d: processed frame diff chunk %d with width=120 height=40 color=true.", len(transcript), j))
			}
		}
	}
	transcript = transcript[:lineCount]

	sections := []jobViewSection{
		{
			Title:    "Overview",
			Summary:  job.Status,
			Lines:    []string{"Status: completed", "Harness: Codex", "Model: claude-sonnet-4-6", "Tests: passed"},
			Expanded: true,
		},
		{
			Title:    "Prompt",
			Summary:  job.Prompt,
			Lines:    []string{job.Prompt},
			Expanded: false,
		},
		{
			Title:    "Transcript",
			Summary:  fmt.Sprintf("%d lines", len(transcript)),
			Lines:    transcript,
			Expanded: true,
		},
		{
			Title:    "Model used",
			Summary:  "claude-sonnet-4-6",
			Lines:    []string{"claude-sonnet-4-6"},
			Expanded: false,
		},
	}
	return job, sections
}

func BenchmarkTUIRender(b *testing.B) {
	const (
		width  = 120
		height = 40
	)
	baseTime := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)
	jobs500 := benchDashboardJobs(500, baseTime)
	transcriptJob, transcriptSections := benchTranscriptSections(5000)

	cases := []struct {
		name string
		run  func(b *testing.B)
	}{
		{
			name: "DashboardInbox500/FullFrame",
			run: func(b *testing.B) {
				view := dashboardCommandView{
					harness:  store.HarnessCodex,
					provider: "chatgpt",
					model:    "claude-sonnet-4-6",
				}
				var out bytes.Buffer
				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					inbox := newDashboardInbox(jobs500, "")
					var scroll dashboardBodyScroll
					var renderer dashboardFrameRenderer
					body, composer := inbox.parts(jobs500, baseTime, width, height, true, nil, "", "", 0, view)
					frame := scroll.fit(body, composer, width, height, true)
					out.Reset()
					out.WriteString(renderer.render(frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
		{
			name: "DashboardInbox500/RefreshTick",
			run: func(b *testing.B) {
				view := dashboardCommandView{
					harness:  store.HarnessCodex,
					provider: "chatgpt",
					model:    "claude-sonnet-4-6",
				}
				var scroll dashboardBodyScroll
				var renderer dashboardFrameRenderer
				var out bytes.Buffer
				// Prime initial frame so benchmark measures steady-state diffed refresh.
				inbox := newDashboardInbox(jobs500, jobs500[10].ID)
				body, composer := inbox.parts(jobs500, baseTime, width, height, true, nil, "", "", 0, view)
				frame := scroll.fit(body, composer, width, height, true)
				renderer.render(frame, width, height)

				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					now := baseTime.Add(time.Duration((i%30)+1) * time.Second)
					inbox := newDashboardInbox(jobs500, jobs500[10].ID)
					body, composer := inbox.parts(jobs500, now, width, height, true, nil, "", "", 0, view)
					frame := scroll.fit(body, composer, width, height, true)
					out.Reset()
					out.WriteString(renderer.render(frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
		{
			name: "Transcript5000/FullFrame",
			run: func(b *testing.B) {
				var out bytes.Buffer
				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					state := newJobViewState(transcriptJob, transcriptSections, "Esc back")
					state.scroll = 1500
					state.keepSelected = false
					var renderer dashboardFrameRenderer
					screen := state.screen(width, height, true)
					out.Reset()
					out.WriteString(renderer.render(screen.Frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
		{
			name: "Transcript5000/ScrollFrame",
			run: func(b *testing.B) {
				state := newJobViewState(transcriptJob, transcriptSections, "Esc back")
				state.scroll = 100
				state.keepSelected = false
				var renderer dashboardFrameRenderer
				var out bytes.Buffer
				// Prime initial frame.
				screen := state.screen(width, height, true)
				renderer.render(screen.Frame, width, height)

				maxScroll := max(1, state.totalLines-state.bodyHeight-1)
				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if state.scroll >= maxScroll {
						state.scroll = 0
					}
					state.handle('j', "")
					screen := state.screen(width, height, true)
					out.Reset()
					out.WriteString(renderer.render(screen.Frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
		{
			name: "Transcript5000/SearchFrame",
			run: func(b *testing.B) {
				state := newJobViewState(transcriptJob, transcriptSections, "Esc back")
				state.keepSelected = false
				state.query = "error"
				state.recomputeMatches(width)
				state.jumpToFirstMatchFromScroll()
				var renderer dashboardFrameRenderer
				var out bytes.Buffer
				screen := state.screen(width, height, true)
				renderer.render(screen.Frame, width, height)

				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					state.handle('n', "")
					screen := state.screen(width, height, true)
					out.Reset()
					out.WriteString(renderer.render(screen.Frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
		{
			name: "RapidCursorNav/Inbox500",
			run: func(b *testing.B) {
				view := dashboardCommandView{
					harness:  store.HarnessCodex,
					provider: "chatgpt",
					model:    "claude-sonnet-4-6",
				}
				inbox := newDashboardInbox(jobs500, "")
				var nav dashboardJobsView
				var scroll dashboardBodyScroll
				var renderer dashboardFrameRenderer
				var out bytes.Buffer
				// Prime initial frame.
				body, composer := inbox.parts(jobs500, baseTime, width, height, true, nil, "", "", 0, view)
				nav.bodyHeight = max(2, inbox.visibleRows)
				frame := scroll.fit(body, composer, width, height, true)
				renderer.render(frame, width, height)

				const sweep = 60
				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					action := "next"
					if (i/sweep)%2 == 1 {
						action = "previous"
					}
					dashboardApplyJobsViewActionAt(&nav, action, len(inbox.jobs), baseTime)
					inbox.selected = nav.selected
					body, composer := inbox.parts(jobs500, baseTime, width, height, true, nil, "", "", 0, view)
					nav.bodyHeight = max(2, inbox.visibleRows)
					frame := scroll.fit(body, composer, width, height, true)
					out.Reset()
					out.WriteString(renderer.render(frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
		{
			name: "RapidCursorNav/JobsList500",
			run: func(b *testing.B) {
				state := newJobsListState(jobs500, jobsListMode{
					title:        "Pearl",
					allowActions: true,
				})
				var renderer dashboardFrameRenderer
				var out bytes.Buffer
				screen := state.screen(width, height, true)
				renderer.render(screen.Frame, width, height)

				const sweep = 60
				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					action := "next"
					if (i/sweep)%2 == 1 {
						action = "previous"
					}
					state.handle(0, action, baseTime)
					screen := state.screen(width, height, true)
					out.Reset()
					out.WriteString(renderer.render(screen.Frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
		{
			name: "RapidCursorNav/Transcript5000",
			run: func(b *testing.B) {
				state := newJobViewState(transcriptJob, transcriptSections, "Esc back")
				state.keepSelected = false
				var renderer dashboardFrameRenderer
				var out bytes.Buffer
				screen := state.screen(width, height, true)
				renderer.render(screen.Frame, width, height)

				const sweep = 60
				var totalBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					key := 'j'
					if (i/sweep)%2 == 1 {
						key = 'k'
					}
					state.handle(key, "")
					screen := state.screen(width, height, true)
					out.Reset()
					out.WriteString(renderer.render(screen.Frame, width, height))
					totalBytes += int64(out.Len())
				}
				b.ReportMetric(float64(totalBytes)/float64(b.N), "bytes/frame")
			},
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, tc.run)
	}
}

// Each write to an attached job redraws the dashboard, including earlier commands.
func BenchmarkDashboardAttachedOutput(b *testing.B) {
	now := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)
	jobs := benchDashboardJobs(100, now)
	const width, height = 100, 30
	output := "[answer]\n" + strings.Repeat("  inspected module and ran tests for "+strings.Repeat("the requested change ", 20)+"\n", 100)
	for _, previous := range []int{0, 20} {
		b.Run(fmt.Sprintf("Previous%d", previous), func(b *testing.B) {
			var view dashboardCommandView
			for i := range previous {
				view.start(fmt.Sprintf("run job-%d", i), output)
				view.running = false
			}
			view.start("attach current", output)
			inbox := newDashboardInbox(jobs, "")
			var scroll dashboardBodyScroll
			b.ReportAllocs()
			for b.Loop() {
				body, composer := inbox.panels(jobs, now, width, height, true, nil, "", "", 0, view)
				rows := dashboardCommandRows(body, view, width, height, true)
				_ = scroll.fitRows(rows.total, rows.window, composer, width, height, true)
			}
		})
	}
}

func BenchmarkAutonomousReasoning(b *testing.B) {
	now := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)
	var details store.AutonomousDetails
	for i := range 100 {
		details.Turns = append(details.Turns, store.AutonomousTurn{
			Turn: i + 1, StartedAt: now, Reasoning: strings.Repeat("Checking progress on the current job and reviewing the remaining work before continuing.\n", 100),
		})
	}
	var scroll dashboardBodyScroll
	b.ReportAllocs()
	for b.Loop() {
		_ = renderAutonomousReasoningAt(details, &scroll, 100, 30, true, now)
	}
}
