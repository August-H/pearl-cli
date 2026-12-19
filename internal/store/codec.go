package store

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/August-H/pearl-cli/internal/workspacechanges"
	"github.com/klauspost/compress/zstd"
)

const (
	// Compression thresholds avoid paying frame overhead on tiny payloads.
	minCompressBlobBytes = 128
	minCompressTextBytes = 256
)

var (
	zstdInitOnce sync.Once
	zstdEnc      *zstd.Encoder
	zstdDec      *zstd.Decoder
	zstdInitErr  error
)

func initZstd() error {
	zstdInitOnce.Do(func() {
		zstdEnc, zstdInitErr = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedFastest),
			zstd.WithEncoderConcurrency(1),
		)
		if zstdInitErr != nil {
			return
		}
		zstdDec, zstdInitErr = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
		)
	})
	return zstdInitErr
}

// isZstd reports whether data begins with the RFC 8878 zstd frame magic
// (0xFD2FB528 little-endian). Valid UTF-8/JSON text can never start with
// these bytes because 0xB5 is an invalid UTF-8 leading byte.
func isZstd(data []byte) bool {
	return len(data) >= 4 &&
		data[0] == 0x28 && data[1] == 0xB5 &&
		data[2] == 0x2F && data[3] == 0xFD
}

func compressBlob(raw []byte) []byte {
	if len(raw) < minCompressBlobBytes {
		return raw
	}
	if err := initZstd(); err != nil {
		return raw
	}
	compressed := zstdEnc.EncodeAll(raw, make([]byte, 0, len(raw)/2))
	if len(compressed) >= len(raw) {
		return raw
	}
	return compressed
}

func decompressBlob(data []byte) ([]byte, error) {
	if len(data) == 0 || !isZstd(data) {
		return data, nil
	}
	if err := initZstd(); err != nil {
		return nil, err
	}
	return zstdDec.DecodeAll(data, nil)
}

// compressTextForSQL returns a zstd-compressed []byte (stored as SQLite BLOB)
// when text is large enough to benefit from compression, or the original string
// (stored as SQLite TEXT) otherwise.
func compressTextForSQL(text string, minBytes int) any {
	if len(text) < minBytes {
		return text
	}
	if err := initZstd(); err != nil {
		return text
	}
	raw := unsafe.Slice(unsafe.StringData(text), len(text))
	compressed := zstdEnc.EncodeAll(raw, make([]byte, 0, len(raw)/2))
	if len(compressed) >= len(raw) {
		return text
	}
	return compressed
}

// bytesToImmutableString converts a freshly-allocated, unshared byte slice into
// a string without copying. Callers must never mutate b afterwards.
func bytesToImmutableString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// optString scans a nullable SQLite TEXT column (e.g. from NULLIF(col, ”))
// without allocating when the column is NULL.
type optString string

func (s *optString) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*s = ""
		return nil
	case string:
		*s = optString(v)
		return nil
	case []byte:
		*s = optString(v)
		return nil
	default:
		return fmt.Errorf("unexpected string column type %T", src)
	}
}

// compressedBytes scans a nullable BLOB/TEXT column, transparently
// decompressing zstd frames and avoiding database/sql's redundant byte-slice
// copy on raw BLOBs (go-sqlite3 already allocates a fresh []byte via C.GoBytes).
type compressedBytes struct {
	data []byte
}

func (c *compressedBytes) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		c.data = nil
		return nil
	case []byte:
		decoded, err := decompressBlob(v)
		if err != nil {
			return err
		}
		c.data = decoded
		return nil
	case string:
		c.data = []byte(v)
		return nil
	default:
		return fmt.Errorf("unexpected blob column type %T", src)
	}
}

// compressedString scans a TEXT or zstd-compressed BLOB column into a Go string
// without redundant copies.
type compressedString string

func (c *compressedString) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*c = ""
		return nil
	case string:
		*c = compressedString(v)
		return nil
	case []byte:
		if isZstd(v) {
			decoded, err := decompressBlob(v)
			if err != nil {
				return err
			}
			*c = compressedString(bytesToImmutableString(decoded))
			return nil
		}
		*c = compressedString(bytesToImmutableString(v))
		return nil
	default:
		return fmt.Errorf("unexpected text/blob column type %T", src)
	}
}

// Versioned binary headers for workspacechanges Snapshot and Report blobs.
// The leading 0x00 byte guarantees zero ambiguity with legacy JSON records.
var (
	snapshotBinaryMagic = [4]byte{0x00, 'P', 'S', '1'}
	reportBinaryMagic   = [4]byte{0x00, 'P', 'R', '1'}
)

func hasMagic(data []byte, magic [4]byte) bool {
	return len(data) >= 4 &&
		data[0] == magic[0] && data[1] == magic[1] &&
		data[2] == magic[2] && data[3] == magic[3]
}

func appendUvarint(dst []byte, v uint64) []byte {
	return binary.AppendUvarint(dst, v)
}

func appendString(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func readUvarint(data []byte, pos *int) (uint64, error) {
	v, n := binary.Uvarint(data[*pos:])
	if n <= 0 {
		return 0, errors.New("corrupt binary varint")
	}
	*pos += n
	return v, nil
}

func readVarint(data []byte, pos *int) (int64, error) {
	v, n := binary.Varint(data[*pos:])
	if n <= 0 {
		return 0, errors.New("corrupt binary signed varint")
	}
	*pos += n
	return v, nil
}

func readStringSlice(data []byte, backing string, pos *int) (string, error) {
	length, err := readUvarint(data, pos)
	if err != nil {
		return "", err
	}
	end := *pos + int(length)
	if int(length) < 0 || end < *pos || end > len(data) {
		return "", errors.New("corrupt binary string length")
	}
	s := backing[*pos:end]
	*pos = end
	return s, nil
}

var snapshotWriters sync.Pool

// Preserve the PS1 layout while streaming file contents from the original
// snapshot. Staging only metadata gives us the exact zstd content size, so
// DecodeAll can allocate its immutable backing store once.
func encodeSnapshot(snapshot *workspacechanges.Snapshot) ([]byte, error) {
	if snapshot == nil {
		return nil, nil
	}
	type textSpan struct {
		offset int
		text   string
	}
	metadataBytes := 24 + len(snapshot.Files)*48
	for _, note := range snapshot.Notes {
		metadataBytes += len(note) + 2
	}
	var textBytes, textCount int
	for path, f := range snapshot.Files {
		metadataBytes += len(path) + len(f.Hash) + len(f.Omitted)
		if f.Text != "" {
			textCount++
			textBytes += len(f.Text)
		}
	}
	texts := make([]textSpan, 0, textCount)
	buf := make([]byte, 0, metadataBytes)
	buf = appendUvarint(buf, uint64(len(snapshot.Notes)))
	for _, note := range snapshot.Notes {
		buf = appendString(buf, note)
	}
	if snapshot.Files == nil {
		buf = appendUvarint(buf, 0)
	} else {
		buf = appendUvarint(buf, uint64(len(snapshot.Files)+1))
		for path, f := range snapshot.Files {
			buf = appendString(buf, path)
			buf = appendString(buf, f.Hash)
			buf = appendUvarint(buf, uint64(len(f.Text)))
			if f.Text != "" {
				texts = append(texts, textSpan{len(buf), f.Text})
			}
			buf = appendUvarint(buf, uint64(f.Mode))
			buf = binary.AppendVarint(buf, f.Size)
			var flags byte
			if f.Binary {
				flags |= 1
			}
			buf = append(buf, flags)
			buf = appendString(buf, f.Omitted)
		}
	}

	enc, _ := snapshotWriters.Get().(*zstd.Encoder)
	if enc == nil {
		var err error
		enc, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest),
			zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(256<<10), zstd.WithLowerEncoderMem(true))
		if err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	out.Write(snapshotBinaryMagic[:])
	size := len(buf) + textBytes
	enc.ResetContentSize(&out, int64(size))
	start, written := 0, 0
	for _, span := range texts {
		if _, err := enc.Write(buf[start:span.offset]); err != nil {
			return nil, err
		}
		// Write copies into the encoder's bounded block buffer and does not
		// mutate or retain its input.
		if _, err := enc.Write(unsafe.Slice(unsafe.StringData(span.text), len(span.text))); err != nil {
			return nil, err
		}
		written += span.offset - start + len(span.text)
		start = span.offset
		// If even the first eighth is nearly incompressible, avoid repeated
		// large output copies as bytes.Buffer doubles its capacity.
		if written >= size/8 && out.Len() >= written-written/8 && out.Cap() < size {
			out.Grow(len(snapshotBinaryMagic) + enc.MaxEncodedSize(size) - out.Len())
		}
	}
	if _, err := enc.Write(buf[start:]); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	enc.Reset(nil) // Never leave a job's compressed buffer in the pool.
	snapshotWriters.Put(enc)
	return out.Bytes(), nil
}

func decodeSnapshot(data []byte) (*workspacechanges.Snapshot, error) {
	if !hasMagic(data, snapshotBinaryMagic) {
		var snapshot *workspacechanges.Snapshot
		if err := json.Unmarshal(data, &snapshot); err != nil {
			return nil, err
		}
		return snapshot, nil
	}
	if err := initZstd(); err != nil {
		return nil, err
	}
	raw, err := zstdDec.DecodeAll(data[4:], nil)
	if err != nil {
		return nil, err
	}
	backing := bytesToImmutableString(raw)
	pos := 0
	snap := &workspacechanges.Snapshot{}
	noteCount, err := readUvarint(raw, &pos)
	if err != nil {
		return nil, err
	}
	if noteCount > uint64(len(raw)-pos) {
		return nil, errors.New("corrupt binary snapshot note count")
	}
	if noteCount > 0 {
		snap.Notes = make([]string, noteCount)
		for i := range snap.Notes {
			note, err := readStringSlice(raw, backing, &pos)
			if err != nil {
				return nil, err
			}
			// Compare carries notes into reports. Keeping a substring here
			// would pin the entire workspace once the baseline is discarded.
			snap.Notes[i] = strings.Clone(note)
		}
	}
	filesTag, err := readUvarint(raw, &pos)
	if err != nil {
		return nil, err
	}
	if filesTag > 0 {
		// Even an empty PS1 record needs four lengths, a mode, a size and a flag.
		if filesTag-1 > uint64((len(raw)-pos)/7) {
			return nil, errors.New("corrupt binary snapshot file count")
		}
		fileCount := int(filesTag - 1)
		snap.Files = make(map[string]workspacechanges.File, fileCount)
		for range fileCount {
			path, err := readStringSlice(raw, backing, &pos)
			if err != nil {
				return nil, err
			}
			var f workspacechanges.File
			if f.Hash, err = readStringSlice(raw, backing, &pos); err != nil {
				return nil, err
			}
			if f.Text, err = readStringSlice(raw, backing, &pos); err != nil {
				return nil, err
			}
			mode, err := readUvarint(raw, &pos)
			if err != nil {
				return nil, err
			}
			f.Mode = uint32(mode)
			if f.Size, err = readVarint(raw, &pos); err != nil {
				return nil, err
			}
			if pos >= len(raw) {
				return nil, errors.New("corrupt binary file flags")
			}
			f.Binary = raw[pos]&1 != 0
			pos++
			if f.Omitted, err = readStringSlice(raw, backing, &pos); err != nil {
				return nil, err
			}
			snap.Files[path] = f
		}
	}
	if pos != len(raw) {
		return nil, errors.New("trailing bytes in binary snapshot")
	}
	return snap, nil
}

func encodeReport(report workspacechanges.Report) ([]byte, error) {
	est := 16 + len(report.Notes)*32 + len(report.Changes)*64
	for _, c := range report.Changes {
		est += len(c.Path) + len(c.Action) + len(c.Diff) + len(c.Note)
	}
	buf := make([]byte, 0, est)
	buf = appendUvarint(buf, uint64(len(report.Notes)))
	for _, note := range report.Notes {
		buf = appendString(buf, note)
	}
	if report.Changes == nil {
		buf = appendUvarint(buf, 0)
	} else {
		buf = appendUvarint(buf, uint64(len(report.Changes)+1))
		for _, c := range report.Changes {
			buf = appendString(buf, c.Path)
			buf = appendString(buf, c.Action)
			buf = appendString(buf, c.Diff)
			buf = appendString(buf, c.Note)
		}
	}
	if err := initZstd(); err != nil {
		return json.Marshal(report)
	}
	out := make([]byte, 4, 4+len(buf)/4)
	copy(out, reportBinaryMagic[:])
	return zstdEnc.EncodeAll(buf, out), nil
}

func decodeReport(data []byte, dst *workspacechanges.Report) error {
	if !hasMagic(data, reportBinaryMagic) {
		return json.Unmarshal(data, dst)
	}
	if err := initZstd(); err != nil {
		return err
	}
	raw, err := zstdDec.DecodeAll(data[4:], nil)
	if err != nil {
		return err
	}
	backing := bytesToImmutableString(raw)
	pos := 0
	noteCount, err := readUvarint(raw, &pos)
	if err != nil {
		return err
	}
	*dst = workspacechanges.Report{}
	if noteCount > 0 {
		dst.Notes = make([]string, noteCount)
		for i := range dst.Notes {
			dst.Notes[i], err = readStringSlice(raw, backing, &pos)
			if err != nil {
				return err
			}
		}
	}
	changesTag, err := readUvarint(raw, &pos)
	if err != nil {
		return err
	}
	if changesTag > 0 {
		changeCount := int(changesTag - 1)
		dst.Changes = make([]workspacechanges.Change, changeCount)
		for i := range dst.Changes {
			c := &dst.Changes[i]
			if c.Path, err = readStringSlice(raw, backing, &pos); err != nil {
				return err
			}
			if c.Action, err = readStringSlice(raw, backing, &pos); err != nil {
				return err
			}
			if c.Diff, err = readStringSlice(raw, backing, &pos); err != nil {
				return err
			}
			if c.Note, err = readStringSlice(raw, backing, &pos); err != nil {
				return err
			}
		}
	}
	if pos != len(raw) {
		return errors.New("trailing bytes in binary report")
	}
	return nil
}

// Length-prefixed row packing decoders for single-column SQLite result sets.
// Each text field is encoded in SQL as: octet_length(col) || ':' || col.
// This collapses N rows x M columns into 1 CGO transfer and zero per-field
// string allocations by slicing directly from the single immutable backing string.

func readPackedInt(s string, pos *int) (int64, error) {
	i := *pos
	n := len(s)
	if i >= n {
		return 0, errors.New("unexpected end of packed row")
	}
	neg := false
	if s[i] == '-' {
		neg = true
		i++
	}
	start := i
	var v int64
	for i < n && s[i] != ':' {
		d := s[i] - '0'
		if d > 9 {
			return 0, errors.New("invalid integer in packed row")
		}
		v = v*10 + int64(d)
		i++
	}
	if i == start || i >= n || s[i] != ':' {
		return 0, errors.New("missing delimiter in packed int")
	}
	*pos = i + 1
	if neg {
		v = -v
	}
	return v, nil
}

func readPackedField(s string, pos *int) (string, error) {
	length, err := readPackedInt(s, pos)
	if err != nil {
		return "", err
	}
	if length < 0 || *pos+int(length) > len(s) {
		return "", errors.New("packed field length out of bounds")
	}
	end := *pos + int(length)
	out := s[*pos:end]
	*pos = end
	return out, nil
}

func readPackedFlags(s string, pos *int, count int) (string, error) {
	if *pos+count > len(s) {
		return "", errors.New("packed flags out of bounds")
	}
	out := s[*pos : *pos+count]
	*pos += count
	return out, nil
}

// readPackedTypedField reads a 'T'<len>:<text> or 'B'<len>:<hex-blob> field.
func readPackedTypedField(s string, pos *int) (isBlob bool, raw string, err error) {
	if *pos >= len(s) {
		return false, "", errors.New("unexpected end of packed typed field")
	}
	tag := s[*pos]
	*pos++
	raw, err = readPackedField(s, pos)
	if err != nil {
		return false, "", err
	}
	switch tag {
	case 'T':
		return false, raw, nil
	case 'B':
		return true, raw, nil
	default:
		return false, "", fmt.Errorf("unknown packed field tag %q", tag)
	}
}

func parseOptionalPackedTime(raw string, slab *timeSlab) (*time.Time, error) {
	if raw == "" {
		return nil, nil
	}
	parsed, err := parseTimeFast(raw)
	if err != nil {
		return nil, err
	}
	if len(slab.buf) == cap(slab.buf) {
		slab.buf = make([]time.Time, 0, max(16, cap(slab.buf)))
	}
	slab.buf = append(slab.buf, parsed)
	return &slab.buf[len(slab.buf)-1], nil
}

func unpackJobInto(s string, pos *int, job *Job, slab *timeSlab, summary bool) error {
	var err error
	if job.ID, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.Prompt, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.WorkspaceRoot, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.Status, err = readPackedField(s, pos); err != nil {
		return err
	}
	flags, err := readPackedFlags(s, pos, 3)
	if err != nil {
		return err
	}
	job.CancelRequested = flags[0] != '0'
	job.HumanOnly = flags[1] != '0'
	job.UseWorktree = flags[2] != '0'
	if job.Question, err = readPackedField(s, pos); err != nil {
		return err
	}
	created, err := readPackedField(s, pos)
	if err != nil {
		return err
	}
	if job.CreatedAt, err = parseTimeFast(created); err != nil {
		return err
	}
	started, err := readPackedField(s, pos)
	if err != nil {
		return err
	}
	if job.StartedAt, err = parseOptionalPackedTime(started, slab); err != nil {
		return err
	}
	finished, err := readPackedField(s, pos)
	if err != nil {
		return err
	}
	if job.FinishedAt, err = parseOptionalPackedTime(finished, slab); err != nil {
		return err
	}
	archived, err := readPackedField(s, pos)
	if err != nil {
		return err
	}
	if job.ArchivedAt, err = parseOptionalPackedTime(archived, slab); err != nil {
		return err
	}
	if job.Harness, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.Folder, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.Provider, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.Model, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.Verification, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.AssignedProvider, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.AssignedModel, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.MergeStatus, err = readPackedField(s, pos); err != nil {
		return err
	}
	if summary {
		return nil
	}
	if job.Result, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.Error, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.InputToolCallID, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.InputResponse, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.VerificationCommand, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.WorktreeRoot, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.WorktreePath, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.WorktreeBranch, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.MergeCommit, err = readPackedField(s, pos); err != nil {
		return err
	}
	if job.MergeError, err = readPackedField(s, pos); err != nil {
		return err
	}
	return nil
}

func unpackSingleJob(packed string) (Job, error) {
	var job Job
	slab := newTimeSlab(3)
	pos := 0
	if err := unpackJobInto(packed, &pos, &job, &slab, false); err != nil {
		return Job{}, err
	}
	return job, nil
}

func unpackJobs(packed string, capHint int, summary bool) ([]Job, error) {
	if packed == "" {
		return nil, nil
	}
	jobs := make([]Job, 0, capHint)
	slab := newTimeSlab(max(16, capHint*3))
	pos := 0
	for pos < len(packed) {
		jobs = append(jobs, Job{})
		if err := unpackJobInto(packed, &pos, &jobs[len(jobs)-1], &slab, summary); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

func decodeHexBlobInto(hexStr string, scratch *[]byte, arena *[]byte) (off, n int, err error) {
	binLen := len(hexStr) / 2
	if cap(*scratch) < binLen {
		*scratch = make([]byte, binLen)
	}
	bin := (*scratch)[:binLen]
	if _, err := hex.Decode(bin, unsafe.Slice(unsafe.StringData(hexStr), len(hexStr))); err != nil {
		return 0, 0, err
	}
	off = len(*arena)
	if isZstd(bin) {
		if err := initZstd(); err != nil {
			return 0, 0, err
		}
		*arena, err = zstdDec.DecodeAll(bin, *arena)
		if err != nil {
			return 0, 0, err
		}
	} else {
		*arena = append(*arena, bin...)
	}
	return off, len(*arena) - off, nil
}

func zstdDecodedSizeFromHex(hexStr string, scratch *[]byte) int {
	// Zstd frame header is at most 18 bytes (36 hex chars).
	prefixHex := min(len(hexStr), 36)
	prefixHex &^= 1
	binLen := prefixHex / 2
	if cap(*scratch) < binLen {
		*scratch = make([]byte, binLen)
	}
	bin := (*scratch)[:binLen]
	if _, err := hex.Decode(bin, unsafe.Slice(unsafe.StringData(hexStr), prefixHex)); err != nil {
		return len(hexStr) / 2
	}
	if !isZstd(bin) {
		return len(hexStr) / 2
	}
	var hdr zstd.Header
	if err := hdr.Decode(bin); err == nil && hdr.HasFCS && hdr.FrameContentSize < 1<<30 {
		return int(hdr.FrameContentSize)
	}
	return len(hexStr)
}

func unpackEvents(packed, fixedJobID, fixedType string, capHint int) ([]Event, error) {
	if packed == "" {
		return nil, nil
	}
	events := make([]Event, 0, capHint)
	type blobFixup struct {
		idx int
		off int
		n   int
	}
	var fixups []blobFixup
	var scratch []byte
	var arena []byte
	pos := 0
	for pos < len(packed) {
		seq, err := readPackedInt(packed, &pos)
		if err != nil {
			return nil, err
		}
		jobID := fixedJobID
		if jobID == "" {
			if jobID, err = readPackedField(packed, &pos); err != nil {
				return nil, err
			}
		}
		evType := fixedType
		if evType == "" {
			if evType, err = readPackedField(packed, &pos); err != nil {
				return nil, err
			}
		}
		isBlob, rawData, err := readPackedTypedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		createdStr, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		createdAt, err := parseTimeFast(createdStr)
		if err != nil {
			return nil, err
		}
		events = append(events, Event{
			Sequence:  seq,
			JobID:     jobID,
			Type:      evType,
			CreatedAt: createdAt,
		})
		if isBlob {
			off, n, err := decodeHexBlobInto(rawData, &scratch, &arena)
			if err != nil {
				return nil, err
			}
			fixups = append(fixups, blobFixup{idx: len(events) - 1, off: off, n: n})
		} else {
			events[len(events)-1].Data = rawData
		}
	}
	if len(fixups) > 0 {
		backing := bytesToImmutableString(arena)
		for _, f := range fixups {
			events[f.idx].Data = backing[f.off : f.off+f.n]
		}
	}
	return events, nil
}

func unpackToolExecutions(packed, jobID string) ([]ToolExecution, error) {
	if packed == "" {
		return nil, nil
	}
	// Pass 1: parse fixed fields and measure exact decompressed arena capacity
	// from zstd frame headers so arena is allocated once with zero growth copies.
	type pendingBlob struct {
		idx      int
		isArgs   bool
		hexSlice string
	}
	executions := make([]ToolExecution, 0, 32)
	var pending []pendingBlob
	var hdrScratch [32]byte
	scratchSlice := hdrScratch[:0]
	totalArena := 0
	pos := 0
	for pos < len(packed) {
		callID, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		toolName, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		argsBlob, argsRaw, err := readPackedTypedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		resBlob, resRaw, err := readPackedTypedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		createdStr, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		createdAt, err := parseTimeFast(createdStr)
		if err != nil {
			return nil, err
		}
		idx := len(executions)
		executions = append(executions, ToolExecution{
			JobID:      jobID,
			ToolCallID: callID,
			ToolName:   toolName,
			CreatedAt:  createdAt,
		})
		if argsBlob {
			totalArena += zstdDecodedSizeFromHex(argsRaw, &scratchSlice)
			pending = append(pending, pendingBlob{idx: idx, isArgs: true, hexSlice: argsRaw})
		} else {
			executions[idx].Arguments = argsRaw
		}
		if resBlob {
			totalArena += zstdDecodedSizeFromHex(resRaw, &scratchSlice)
			pending = append(pending, pendingBlob{idx: idx, isArgs: false, hexSlice: resRaw})
		} else {
			executions[idx].Result = resRaw
		}
	}
	if len(pending) > 0 {
		arena := make([]byte, 0, totalArena)
		var binScratch []byte
		type span struct {
			off int
			n   int
		}
		spans := make([]span, len(pending))
		for i, p := range pending {
			off, n, err := decodeHexBlobInto(p.hexSlice, &binScratch, &arena)
			if err != nil {
				return nil, err
			}
			spans[i] = span{off: off, n: n}
		}
		backing := bytesToImmutableString(arena)
		for i, p := range pending {
			val := backing[spans[i].off : spans[i].off+spans[i].n]
			if p.isArgs {
				executions[p.idx].Arguments = val
			} else {
				executions[p.idx].Result = val
			}
		}
	}
	return executions, nil
}

func unpackAutonomousSession(packed string) (AutonomousSession, error) {
	var session AutonomousSession
	var err error
	pos := 0
	if session.ID, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.Goal, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.WorkspaceRoot, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.Status, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.Summary, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.Error, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.Orchestrator.Provider, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.Orchestrator.ID, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	if session.Orchestrator.Name, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	allowed, err := readPackedField(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	if allowed != "" {
		if err := json.Unmarshal(unsafe.Slice(unsafe.StringData(allowed), len(allowed)), &session.AllowedModels); err != nil {
			return AutonomousSession{}, fmt.Errorf("read allowed models: %w", err)
		}
	}
	flags, err := readPackedFlags(packed, &pos, 2)
	if err != nil {
		return AutonomousSession{}, err
	}
	session.AllModels = flags[0] != '0'
	session.WorktreesEnabled = flags[1] != '0'
	maxSub, err := readPackedInt(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	maxJobs, err := readPackedInt(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	maxTokens, err := readPackedInt(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	session.MaxSubagents = int(maxSub)
	session.MaxJobs = int(maxJobs)
	session.MaxTokens = maxTokens
	costStr, err := readPackedField(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	if costStr != "" && costStr != "0" && costStr != "0.0" {
		if session.MaxCostUSD, err = strconv.ParseFloat(costStr, 64); err != nil {
			return AutonomousSession{}, err
		}
	}
	if session.Plan, err = readPackedField(packed, &pos); err != nil {
		return AutonomousSession{}, err
	}
	created, err := readPackedField(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	if session.CreatedAt, err = parseTimeFast(created); err != nil {
		return AutonomousSession{}, err
	}
	updated, err := readPackedField(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	if session.UpdatedAt, err = parseTimeFast(updated); err != nil {
		return AutonomousSession{}, err
	}
	finished, err := readPackedField(packed, &pos)
	if err != nil {
		return AutonomousSession{}, err
	}
	if finished != "" {
		parsed, err := parseTimeFast(finished)
		if err != nil {
			return AutonomousSession{}, err
		}
		session.FinishedAt = &parsed
	}
	return session, nil
}

func unpackAutonomousTurns(packed string) ([]AutonomousTurn, error) {
	if packed == "" {
		return nil, nil
	}
	turns := make([]AutonomousTurn, 0, 32)
	slab := newTimeSlab(64)
	pos := 0
	for pos < len(packed) {
		turnNum, err := readPackedInt(packed, &pos)
		if err != nil {
			return nil, err
		}
		trigger, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		reasoning, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		decisionBytes, err := readPackedInt(packed, &pos)
		if err != nil {
			return nil, err
		}
		outcome, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		updatedStr, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		startedStr, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		finishedStr, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		updatedAt, err := parseOptionalPackedTime(updatedStr, &slab)
		if err != nil {
			return nil, err
		}
		startedAt, err := parseTimeFast(startedStr)
		if err != nil {
			return nil, err
		}
		finishedAt, err := parseOptionalPackedTime(finishedStr, &slab)
		if err != nil {
			return nil, err
		}
		turns = append(turns, AutonomousTurn{
			Turn:          int(turnNum),
			Trigger:       trigger,
			Reasoning:     reasoning,
			DecisionBytes: int(decisionBytes),
			Outcome:       outcome,
			UpdatedAt:     updatedAt,
			StartedAt:     startedAt,
			FinishedAt:    finishedAt,
		})
	}
	slices.Reverse(turns)
	return turns, nil
}

func unpackAutonomousActivity(packed string) (map[string]string, error) {
	activity := make(map[string]string, 16)
	if packed == "" {
		return activity, nil
	}
	var scratch []byte
	var arena []byte
	pos := 0
	for pos < len(packed) {
		jobID, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		kind, err := readPackedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		isBlob, rawData, err := readPackedTypedField(packed, &pos)
		if err != nil {
			return nil, err
		}
		var data string
		if isBlob {
			arena = arena[:0]
			off, n, err := decodeHexBlobInto(rawData, &scratch, &arena)
			if err != nil {
				return nil, err
			}
			data = truncateHeadRunes(string(arena[off:off+n]), 400)
			if kind == "reasoning" {
				data = "thinking: " + data
			}
		} else {
			data = rawData
		}
		activity[jobID] = data
	}
	return activity, nil
}

// truncateHeadRunes returns the prefix of s containing at most maxRunes UTF-8
// runes (matching SQLite substr(text, 1, maxRunes)).
func truncateHeadRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}

// parseTimeFast parses RFC3339Nano UTC timestamps ("2006-01-02T15:04:05[.999999999]Z")
// without the reflection/layout overhead of time.Parse, falling back to
// time.Parse for non-UTC offsets or edge formats.
func parseTimeFast(s string) (time.Time, error) {
	n := len(s)
	if n >= 20 && n <= 30 && s[n-1] == 'Z' &&
		s[4] == '-' && s[7] == '-' && s[10] == 'T' && s[13] == ':' && s[16] == ':' {
		year, ok1 := parseDigits4(s[0], s[1], s[2], s[3])
		month, ok2 := parseDigits2(s[5], s[6])
		day, ok3 := parseDigits2(s[8], s[9])
		hour, ok4 := parseDigits2(s[11], s[12])
		minute, ok5 := parseDigits2(s[14], s[15])
		second, ok6 := parseDigits2(s[17], s[18])
		if ok1 && ok2 && ok3 && ok4 && ok5 && ok6 &&
			month >= 1 && month <= 12 &&
			day >= 1 && day <= daysInMonth(year, month) &&
			hour <= 23 && minute <= 59 && second <= 59 {
			nsec := 0
			okFrac := true
			if n > 20 {
				if s[19] != '.' || n == 21 {
					okFrac = false
				} else {
					scale := 100_000_000
					for i := 20; i < n-1; i++ {
						d := s[i] - '0'
						if d > 9 || scale == 0 {
							okFrac = false
							break
						}
						nsec += int(d) * scale
						scale /= 10
					}
				}
			}
			if okFrac {
				return time.Date(year, time.Month(month), day, hour, minute, second, nsec, time.UTC), nil
			}
		}
	}
	return time.Parse(time.RFC3339Nano, s)
}

func parseDigits2(a, b byte) (int, bool) {
	d0, d1 := a-'0', b-'0'
	if d0 > 9 || d1 > 9 {
		return 0, false
	}
	return int(d0)*10 + int(d1), true
}

func parseDigits4(a, b, c, d byte) (int, bool) {
	d0, d1, d2, d3 := a-'0', b-'0', c-'0', d-'0'
	if d0 > 9 || d1 > 9 || d2 > 9 || d3 > 9 {
		return 0, false
	}
	return int(d0)*1000 + int(d1)*100 + int(d2)*10 + int(d3), true
}

func daysInMonth(year, month int) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			return 29
		}
		return 28
	default:
		return 31
	}
}
