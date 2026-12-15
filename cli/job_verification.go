package cli

import (
	"github.com/August-H/pearl-cli/internal/store"
	"strings"
)

func jobVerificationLabel(job store.Job) string {
	switch job.Verification {
	case "passed", "failed", "running", "unavailable", "skipped":
		return job.Verification
	}
	return "not run"
}

func jobVerificationColor(status string) string {
	switch status {
	case "passed":
		return ansiGreen
	case "failed", "unavailable":
		return ansiRed
	case "running":
		return ansiYellow
	default:
		return ansiDim
	}
}

func jobRunDetails(job store.Job) string {
	return jobRunDetailsPtr(&job)
}

func jobRunDetailsPtr(job *store.Job) string {
	var b strings.Builder
	b.Grow(64)
	sep := false
	add := func(prefix, value string) {
		if sep {
			b.WriteString(" · ")
		}
		b.WriteString(prefix)
		b.WriteString(value)
		sep = true
	}
	if job.Provider != "" {
		add("", billingLabel(job.Provider))
	}
	if job.Model != "" {
		add("", modelLabel(job.Model))
	}
	if job.Harness != "" {
		add("Harness: ", harnessLabel(job.Harness))
	}
	add("Tests: ", jobVerificationLabel(*job))
	return dashboardText(b.String())
}
