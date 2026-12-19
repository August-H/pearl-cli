package store

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"reflect"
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

func TestChangeBaselineRoundTrip(t *testing.T) {
	state := openTestStore(t)
	ctx := t.Context()
	job, err := state.CreateJob(ctx, "edit", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("long line\n", 65536)
	snapshot := &workspacechanges.Snapshot{
		Notes: []string{"unreadable", "another note"},
		Files: map[string]workspacechanges.File{
			"raw-\xff": {Hash: "abc", Mode: 0o640, Text: text, Size: int64(len(text))},
			"small":    {Hash: "def", Mode: 0o700, Text: "old\n", Size: 4},
			"empty":    {},
			"binary":   {Hash: "ghi", Binary: true, Size: 14},
			"omitted":  {Omitted: "unreadable", Size: 1 << 40},
		},
	}
	report := workspacechanges.Report{Changes: []workspacechanges.Change{}, Notes: []string{"starting"}}
	id, err := state.BeginChangeRun(ctx, job.ID, snapshot, report)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := state.LoadChangeBaseline(ctx, id)
	if err != nil || !reflect.DeepEqual(loaded, snapshot) {
		t.Fatalf("baseline did not round-trip: %v", err)
	}
	run, found, err := state.NextOpenChangeRun(ctx)
	if err != nil || !found || run.ID != id || !reflect.DeepEqual(run.Baseline, snapshot) || !reflect.DeepEqual(run.Report, report) {
		t.Fatalf("unexpected recovery data: found=%v id=%d err=%v", found, run.ID, err)
	}
	// An edit to one file must not affect notes or the unchanged files.
	snapshot.Files["small"] = workspacechanges.File{Hash: "xyz", Mode: 0o700, Text: "new\n", Size: 4}
	diff := workspacechanges.Compare(*loaded, *snapshot)
	if len(diff.Changes) != 1 || diff.Changes[0].Path != "small" || !strings.Contains(diff.Changes[0].Diff, "-old\n+new\n") || !reflect.DeepEqual(diff.Notes, snapshot.Notes) {
		t.Fatalf("wrong report: %+v", diff)
	}
	if err := state.CompleteChangeRun(ctx, id, diff); err != nil {
		t.Fatal(err)
	}
	if err := state.CompleteChangeRun(ctx, id, report); err == nil {
		t.Fatal("completed run was overwritten")
	}
	runs, err := state.ListChangeRuns(ctx, job.ID)
	if err != nil || len(runs) != 1 || !reflect.DeepEqual(runs[0].Report, diff) {
		t.Fatalf("stored report: %+v, err=%v", runs, err)
	}
}

func TestChangeBaselineConcurrentEncoders(t *testing.T) {
	for i := range 6 {
		name := strconv.Itoa(i)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := &workspacechanges.Snapshot{Files: map[string]workspacechanges.File{
				name: {Text: strings.Repeat(name, 256<<10)},
			}}
			encoded, err := encodeSnapshot(want)
			if err != nil {
				t.Fatal(err)
			}
			// A later job may already have reused the same compressor.
			if _, err := encodeSnapshot(&workspacechanges.Snapshot{}); err != nil {
				t.Fatal(err)
			}
			got, err := decodeSnapshot(encoded)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("concurrent baseline mismatch: %v", err)
			}
		})
	}
}

func TestChangeBaselineLegacyFormats(t *testing.T) {
	if err := initZstd(); err != nil {
		t.Fatal(err)
	}
	want := &workspacechanges.Snapshot{
		Notes: []string{"note"},
		Files: map[string]workspacechanges.File{"p": {Hash: "h", Text: "old", Size: 3, Mode: 0o644}},
	}
	// The original PS1 payload has no capture time or file stat fields.
	raw := []byte("\x01\x04note\x02\x01p\x01h\x03old\xa4\x03\x06\x00\x00")
	ps1 := zstdEnc.EncodeAll(raw, []byte("\x00PS1"))
	encoded, err := encodeSnapshot(want)
	if err != nil || !bytes.HasPrefix(encoded, []byte("\x00PS1")) {
		t.Fatalf("encoding is incompatible with previous releases: %v", err)
	}
	if got, err := zstdDec.DecodeAll(encoded[4:], nil); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("PS1 payload = %x, err = %v", got, err)
	}
	const legacy = `{"notes":["note"],"files":{"p":{"hash":"h","text":"old","size":3,"mode":420}}}`
	for _, value := range []any{legacy, []byte(legacy), ps1} {
		var baseline changeBaseline
		if err := baseline.Scan(value); err != nil || !reflect.DeepEqual(baseline.snapshot, want) {
			t.Fatalf("legacy %T baseline: %+v, err=%v", value, baseline.snapshot, err)
		}
	}
}

func TestChangeBaselineEmptyFiles(t *testing.T) {
	for _, files := range []map[string]workspacechanges.File{nil, {}} {
		want := &workspacechanges.Snapshot{Files: files}
		encoded, err := encodeSnapshot(want)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeSnapshot(encoded)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("empty baseline: %#v, want %#v, err=%v", got, want, err)
		}
	}
}

func TestChangeBaselineRejectsCorruptBinary(t *testing.T) {
	if err := initZstd(); err != nil {
		t.Fatal(err)
	}
	encoded, err := encodeSnapshot(&workspacechanges.Snapshot{Files: map[string]workspacechanges.File{"p": {Text: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	huge := binary.AppendUvarint(nil, ^uint64(0))
	for _, data := range [][]byte{
		encoded[:len(encoded)-1],
		zstdEnc.EncodeAll(huge, []byte("\x00PS1")),
		zstdEnc.EncodeAll(append([]byte{0}, huge...), []byte("\x00PS1")),
		zstdEnc.EncodeAll([]byte{0, 0, 1}, []byte("\x00PS1")), // trailing data
	} {
		if _, err := decodeSnapshot(data); err == nil {
			t.Fatalf("accepted malformed snapshot %x", data)
		}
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

func BenchmarkEncodeChangeBaseline(b *testing.B) {
	for _, name := range []string{"repeated", "random-ascii", "many-small"} {
		b.Run(name, func(b *testing.B) {
			before := &workspacechanges.Snapshot{Files: make(map[string]workspacechanges.File)}
			count, size := 32, 1<<20
			if name == "many-small" {
				count, size = 10000, 256
			}
			rng := rand.New(rand.NewPCG(1, 2))
			for i := range count {
				var text string
				if name == "random-ascii" {
					var data strings.Builder
					data.Grow(size)
					for range size {
						data.WriteByte(' ' + byte(rng.IntN(95)))
					}
					text = data.String()
				} else {
					text = strings.Repeat("x", size)
				}
				before.Files[strconv.Itoa(i)] = workspacechanges.File{Text: text, Size: int64(size), Hash: strconv.Itoa(i)}
			}
			if _, err := encodeSnapshot(before); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(count * size))
			b.ReportAllocs()
			for b.Loop() {
				saved, err := encodeSnapshot(before)
				if err != nil || len(saved) == 0 {
					b.Fatalf("encoded %d bytes: %v", len(saved), err)
				}
			}
		})
	}
}
