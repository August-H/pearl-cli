package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/internal/workspacechanges"
)

func TestLoadChangeBaseline(t *testing.T) {
	state := openTestStore(t)
	ctx := t.Context()
	job, err := state.CreateJob(ctx, "edit", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	report := workspacechanges.Report{Notes: []string{"capture failed"}}
	id, err := state.BeginChangeRun(ctx, job.ID, nil, report)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot, err := state.LoadChangeBaseline(ctx, id); err != nil || snapshot != nil {
		t.Fatalf("absent snapshot = %+v, err = %v", snapshot, err)
	}
	if _, err := state.db.Exec(`UPDATE job_change_runs SET baseline = ? WHERE id = ?`, []byte(`{"files":`), id); err != nil {
		t.Fatal(err)
	}
	if _, err := state.LoadChangeBaseline(ctx, id); err == nil {
		t.Fatal("corrupt baseline treated as absent")
	}
	if err := state.CompleteChangeRun(ctx, id, report); err != nil {
		t.Fatal(err)
	}
	if _, err := state.LoadChangeBaseline(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("completed run: %v", err)
	}
}

func BenchmarkLoadChangeBaseline(b *testing.B) {
	state, err := Open(filepath.Join(b.TempDir(), "pearl.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer state.Close()
	ctx := b.Context()
	job, err := state.CreateJob(ctx, "edit", b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	before := workspacechanges.Snapshot{Files: make(map[string]workspacechanges.File)}
	for index := range 32 {
		before.Files[strconv.Itoa(index)] = workspacechanges.File{Text: strings.Repeat("x", 1<<20)}
	}
	id, err := state.BeginChangeRun(ctx, job.ID, &before, workspacechanges.Report{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := state.LoadChangeBaseline(ctx, id); err != nil {
			b.Fatal(err)
		}
	}
}
