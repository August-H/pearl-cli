// Package workspacechanges records bounded filesystem snapshots and reviewable
// diffs independently of the tools an agent uses.
package workspacechanges

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/August-H/pearl-cli/agent_functions"
	"github.com/August-H/pearl-cli/internal/workspacepath"
)

const (
	maxFiles          = 10000
	maxFileBytes      = 1 << 20
	maxSnapshotBytes  = 32 << 20
	maxDiscoveryBytes = 2 << 20

	racyWindowNanos = int64(2 * time.Second)
	maxWorkers      = 8
	fileChunkSize   = 128

	omitHardLinked       = "hard-linked file; contents not read"
	omitExceedsFileLimit = "file exceeds 1 MiB; contents not captured"
	omitSnapshotLimit    = "32 MiB snapshot limit reached; contents not captured"
	omitPermissionDenied = "permission denied; contents not read"
	omitFileGrew         = "file grew past the capture limit; contents not captured"
)

var (
	errGitUnavailable = errors.New("Git is unavailable or this folder is not a Git repository")
	errLinkNotAllowed = errors.New("links and junctions are not allowed")
	errNotDir         = errors.New("not a directory")
	errFileTooLarge   = errors.New("file too large")
	errTooManyFiles   = errors.New("workspace exceeds the 10000-file snapshot limit")
)

type File struct {
	Hash               string `json:"hash,omitempty"`
	Text               string `json:"text,omitempty"`
	Omitted            string `json:"omitted,omitempty"`
	Size               int64  `json:"size"`
	ModTimeUnixNano    int64  `json:"mod_time_unix_nano,omitempty"`
	ChangeTimeUnixNano int64  `json:"change_time_unix_nano,omitempty"`
	Inode              uint64 `json:"inode,omitempty"`
	Device             uint64 `json:"device,omitempty"`
	Mode               uint32 `json:"mode"`
	Binary             bool   `json:"binary,omitempty"`
}

type Snapshot struct {
	Files              map[string]File `json:"files"`
	Notes              []string        `json:"notes,omitempty"`
	CapturedAtUnixNano int64           `json:"captured_at_unix_nano,omitempty"`
}

type Change struct {
	Path   string `json:"path"`
	Action string `json:"action"`
	Diff   string `json:"diff,omitempty"`
	Note   string `json:"note,omitempty"`
}

type Report struct {
	Changes []Change `json:"changes"`
	Notes   []string `json:"notes,omitempty"`
}

type entryKind uint8

const (
	kindSkip entryKind = iota
	kindRegular
	kindDir
)

const (
	resultSkip uint8 = iota
	resultOK
	resultDeferred
	resultErr
)

type fileResult struct {
	file       File
	err        error
	contentLen int
	status     uint8
}

// stringSlab packs small immutable strings (file text, hashes, relative paths)
// into contiguous chunks to avoid thousands of per-file heap allocations.
type stringSlab struct {
	buf       []byte
	allocated bool
}

func (s *stringSlab) grow(need int) {
	size := 32 << 10
	if !s.allocated && need <= 8<<10 {
		size = 8 << 10
	}
	if need > size {
		size = need
	}
	s.buf = make([]byte, 0, size)
	s.allocated = true
}

func (s *stringSlab) allocString(b []byte) string {
	n := len(b)
	if n == 0 {
		return ""
	}
	if n > 16<<10 {
		return string(b)
	}
	if n > cap(s.buf)-len(s.buf) {
		s.grow(n)
	}
	start := len(s.buf)
	s.buf = append(s.buf, b...)
	return unsafe.String(&s.buf[start], n)
}

// A restored baseline may lack stat-cache metadata. After a fresh read, share
// its immutable text only if every byte matches. The hash and metadata still
// come from this capture.
func (s *stringSlab) captureText(data []byte, prev *File) string {
	if prev != nil && prev.Text == string(data) {
		return prev.Text
	}
	return s.allocString(data)
}

func (s *stringSlab) allocHex(sum [32]byte) string {
	const hexLen = 64
	if hexLen > cap(s.buf)-len(s.buf) {
		s.grow(hexLen)
	}
	start := len(s.buf)
	s.buf = s.buf[:start+hexLen]
	hex.Encode(s.buf[start:start+hexLen], sum[:])
	return unsafe.String(&s.buf[start], hexLen)
}

func (s *stringSlab) joinSlash(dir, base string) string {
	if dir == "" {
		return s.allocStringFromStr(base)
	}
	n := len(dir) + 1 + len(base)
	if n > 16<<10 {
		return dir + "/" + base
	}
	if n > cap(s.buf)-len(s.buf) {
		s.grow(n)
	}
	start := len(s.buf)
	s.buf = append(s.buf, dir...)
	s.buf = append(s.buf, '/')
	s.buf = append(s.buf, base...)
	return unsafe.String(&s.buf[start], n)
}

func (s *stringSlab) allocStringFromStr(str string) string {
	n := len(str)
	if n == 0 {
		return ""
	}
	if n > 16<<10 {
		return strings.Clone(str)
	}
	if n > cap(s.buf)-len(s.buf) {
		s.grow(n)
	}
	start := len(s.buf)
	s.buf = append(s.buf, str...)
	return unsafe.String(&s.buf[start], n)
}

var scratchPool = sync.Pool{
	New: func() any {
		b := make([]byte, 8<<10)
		return &b
	},
}

func getScratch() *[]byte {
	return scratchPool.Get().(*[]byte)
}

func putScratch(b *[]byte) {
	if cap(*b) <= 64<<10 {
		scratchPool.Put(b)
	}
}

var dirBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 8<<10)
		return &b
	},
}

func getDirBuf() *[]byte {
	return dirBufPool.Get().(*[]byte)
}

func putDirBuf(b *[]byte) {
	dirBufPool.Put(b)
}

type stackFrame struct {
	part string
	dir  verifiedDir
}

// dirStack caches the currently open chain of verified ancestor directories,
// bounding open file descriptors to O(directory depth) per worker.
type dirStack struct {
	root      verifiedDir
	frames    []stackFrame
	failedDir string
}

func (s *dirStack) close() {
	for i := len(s.frames) - 1; i >= 0; i-- {
		s.frames[i].dir.close()
	}
	s.frames = s.frames[:0]
}

func (s *dirStack) cd(dirPath string) (*verifiedDir, bool) {
	if dirPath == "" {
		return &s.root, true
	}
	if s.failedDir != "" && (dirPath == s.failedDir || (len(dirPath) > len(s.failedDir) && dirPath[len(s.failedDir)] == '/' && strings.HasPrefix(dirPath, s.failedDir))) {
		return nil, false
	}

	// Find how many leading frames already match dirPath.
	common := 0
	pos := 0
	for common < len(s.frames) && pos < len(dirPath) {
		end := strings.IndexByte(dirPath[pos:], '/')
		var part string
		if end < 0 {
			part = dirPath[pos:]
		} else {
			part = dirPath[pos : pos+end]
		}
		if s.frames[common].part != part {
			break
		}
		common++
		if end < 0 {
			pos = len(dirPath)
		} else {
			pos += end + 1
		}
	}

	for i := len(s.frames) - 1; i >= common; i-- {
		s.frames[i].dir.close()
	}
	s.frames = s.frames[:common]

	var cur *verifiedDir
	if len(s.frames) == 0 {
		cur = &s.root
	} else {
		cur = &s.frames[len(s.frames)-1].dir
	}

	for pos < len(dirPath) {
		end := strings.IndexByte(dirPath[pos:], '/')
		var part string
		var nextPos int
		if end < 0 {
			part = dirPath[pos:]
			nextPos = len(dirPath)
		} else {
			part = dirPath[pos : pos+end]
			nextPos = pos + end + 1
		}
		if isProtectedOrUnsafe(part) {
			s.failedDir = dirPath[:pos+len(part)]
			return nil, false
		}
		child, err := openChildDir(cur, part)
		if err != nil {
			s.failedDir = dirPath[:pos+len(part)]
			return nil, false
		}
		s.frames = append(s.frames, stackFrame{part: part, dir: child})
		cur = &s.frames[len(s.frames)-1].dir
		pos = nextPos
	}
	return cur, true
}

func isProtectedOrUnsafe(part string) bool {
	return workspacepath.Protected(part) || isWindowsUnsafeSegment(part)
}

func validateRelPath(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	// Fast path for normal clean ASCII slash-separated relative paths.
	allSpace := true
	segStart := 0
	for i := 0; i <= len(name); i++ {
		if i < len(name) {
			c := name[i]
			if c == 0 {
				return "", false
			}
			if c == '\\' || c >= 0x80 || c == '\v' || c == '\f' {
				return validateRelPathSlow(name)
			}
			if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
				allSpace = false
			}
			if c != '/' {
				continue
			}
		}
		seg := name[segStart:i]
		if seg == "" || seg == "." || seg == ".." {
			return validateRelPathSlow(name)
		}
		if isProtectedOrUnsafe(seg) {
			return "", false
		}
		segStart = i + 1
	}
	if allSpace {
		return "", false
	}
	if isWindowsOS && !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", false
	}
	return name, true
}

func validateRelPathSlow(name string) (string, bool) {
	if strings.IndexByte(name, 0) >= 0 || strings.TrimSpace(name) == "" {
		return "", false
	}
	native := filepath.FromSlash(name)
	if !filepath.IsLocal(native) {
		return "", false
	}
	clean := filepath.Clean(native)
	if clean == "." {
		return "", false
	}
	cleanSlash := filepath.ToSlash(clean)
	segStart := 0
	for i := 0; i <= len(cleanSlash); i++ {
		if i < len(cleanSlash) && cleanSlash[i] != '/' {
			continue
		}
		seg := cleanSlash[segStart:i]
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
		if isProtectedOrUnsafe(seg) {
			return "", false
		}
		segStart = i + 1
	}
	return cleanSlash, true
}

// hasGitAncestor reports whether directory or any ancestor contains a .git
// entry (file, directory, or symlink). If uncertain (e.g. permission error),
// it conservatively returns true so git decides.
func hasGitAncestor(directory string) bool {
	canon, err := workspacepath.Canonical(directory)
	if err != nil {
		return true
	}
	dir := canon
	for {
		_, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil {
			return true
		}
		if !errors.Is(err, fs.ErrNotExist) && !isENOTDIR(err) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// Capture includes tracked and nonignored untracked Git files. Without Git it
// uses the agent browser's project exclusions. Previously captured paths are
// also inspected, so changing ignore rules cannot invent deletions.
func Capture(ctx context.Context, directory string, previous *Snapshot) (Snapshot, error) {
	if err := workspacepath.CheckJobDirectory(directory); err != nil {
		return Snapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	captureStart := time.Now().UnixNano()
	root, err := os.OpenRoot(directory)
	if err != nil {
		return Snapshot{}, err
	}
	defer root.Close()

	rootDir, err := openRootDir(root, directory)
	if err != nil {
		return Snapshot{}, err
	}
	defer rootDir.close()

	if hasGitAncestor(directory) {
		paths, gitErr := gitFiles(ctx, directory)
		if gitErr == nil {
			return capturePathList(ctx, rootDir, paths, previous, true, captureStart)
		}
		if !errors.Is(gitErr, errGitUnavailable) {
			return Snapshot{}, gitErr
		}
	}
	return captureNonGitWalk(ctx, root, rootDir, previous, captureStart)
}

type pathItem struct {
	key  string
	dir  string
	base string
}

type dirTask struct {
	dir   string
	start int
	end   int
}

func splitDirBase(cleanSlash string) (dir, base string) {
	idx := strings.LastIndexByte(cleanSlash, '/')
	if idx < 0 {
		return "", cleanSlash
	}
	return cleanSlash[:idx], cleanSlash[idx+1:]
}

func mergeAndSortPaths(gitPaths []string, previous *Snapshot) []string {
	if previous == nil || len(previous.Files) == 0 {
		if len(gitPaths) <= 1 {
			return gitPaths
		}
		strictlySorted := true
		for i := 1; i < len(gitPaths); i++ {
			if gitPaths[i] <= gitPaths[i-1] {
				strictlySorted = false
				break
			}
		}
		if strictlySorted {
			return gitPaths
		}
		slices.Sort(gitPaths)
		return dedupSorted(gitPaths)
	}

	// Fast path: if gitPaths is already strictly sorted and contains every key
	// in previous.Files (typical for unchanged tracked repos), skip sorting.
	strictlySorted := true
	inPrev := 0
	for i, p := range gitPaths {
		if i > 0 && p <= gitPaths[i-1] {
			strictlySorted = false
		}
		if _, ok := previous.Files[p]; ok {
			inPrev++
		}
	}
	if strictlySorted && inPrev == len(previous.Files) {
		return gitPaths
	}

	paths := make([]string, len(gitPaths), len(gitPaths)+len(previous.Files))
	copy(paths, gitPaths)
	for name := range previous.Files {
		paths = append(paths, name)
	}
	slices.Sort(paths)
	return dedupSorted(paths)
}

func dedupSorted(paths []string) []string {
	if len(paths) <= 1 {
		return paths
	}
	w := 1
	for i := 1; i < len(paths); i++ {
		if paths[i] != paths[w-1] {
			paths[w] = paths[i]
			w++
		}
	}
	return paths[:w]
}

func capturePathList(ctx context.Context, rootDir verifiedDir, gitPaths []string, previous *Snapshot, mergePrevious bool, captureStart int64) (Snapshot, error) {
	var paths []string
	if mergePrevious {
		paths = mergeAndSortPaths(gitPaths, previous)
	} else {
		paths = mergeAndSortPaths(gitPaths, nil)
	}
	if len(paths) == 0 {
		return Snapshot{Files: make(map[string]File), CapturedAtUnixNano: captureStart}, nil
	}

	items := make([]pathItem, 0, len(paths))
	var tasks []dirTask
	for _, name := range paths {
		cleanSlash, ok := validateRelPath(name)
		if !ok {
			continue
		}
		dir, base := splitDirBase(cleanSlash)
		idx := len(items)
		items = append(items, pathItem{key: name, dir: dir, base: base})
		if len(tasks) > 0 && tasks[len(tasks)-1].dir == dir && tasks[len(tasks)-1].end-tasks[len(tasks)-1].start < fileChunkSize {
			tasks[len(tasks)-1].end = idx + 1
		} else {
			tasks = append(tasks, dirTask{dir: dir, start: idx, end: idx + 1})
		}
	}
	if len(items) == 0 {
		return Snapshot{Files: make(map[string]File), CapturedAtUnixNano: captureStart}, nil
	}

	results := make([]fileResult, len(items))
	var prevFiles map[string]File
	var prevCapturedAt int64
	if previous != nil {
		prevFiles = previous.Files
		prevCapturedAt = previous.CapturedAtUnixNano
	}

	workers := min(runtime.GOMAXPROCS(0), maxWorkers)
	if len(tasks) < workers {
		workers = len(tasks)
	}
	if len(items) < 64 {
		workers = 1
	}

	var approxUsed atomic.Int64
	runWorker := func(taskStart, taskEnd int, nextTask *atomic.Int64, batchSize int) {
		scratch := getScratch()
		defer putScratch(scratch)
		var slab stringSlab
		stack := dirStack{root: rootDir}
		defer stack.close()

		processRange := func(lo, hi int) {
			for t := lo; t < hi; t++ {
				if ctx.Err() != nil {
					return
				}
				task := tasks[t]
				dir, ok := stack.cd(task.dir)
				if !ok {
					// Ancestor missing, protected, symlink, or inaccessible: skip all items in task.
					continue
				}
				for i := task.start; i < task.end; i++ {
					if i&63 == 0 && ctx.Err() != nil {
						return
					}
					item := items[i]
					var prevPtr *File
					if prevFiles != nil {
						if pf, ok := prevFiles[item.key]; ok {
							prevPtr = &pf
						}
					}
					deferRead := approxUsed.Load() > maxSnapshotBytes+maxFileBytes
					res := inspectAndCaptureFile(dir, item.base, prevPtr, prevCapturedAt, maxFileBytes, deferRead, scratch, &slab)
					if res.status == resultOK && res.contentLen > 0 {
						approxUsed.Add(int64(res.contentLen))
					}
					results[i] = res
				}
			}
		}

		if nextTask == nil {
			processRange(taskStart, taskEnd)
			return
		}
		for {
			lo := int(nextTask.Add(int64(batchSize))) - batchSize
			if lo >= len(tasks) || ctx.Err() != nil {
				return
			}
			hi := min(lo+batchSize, len(tasks))
			processRange(lo, hi)
		}
	}

	if workers <= 1 {
		runWorker(0, len(tasks), nil, 0)
	} else {
		var nextTask atomic.Int64
		batchSize := max(1, len(tasks)/(workers*4))
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				runWorker(0, 0, &nextTask, batchSize)
			}()
		}
		wg.Wait()
	}

	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}

	return finalizeOrderedResults(ctx, rootDir, items, results, captureStart)
}

func finalizeOrderedResults(ctx context.Context, rootDir verifiedDir, items []pathItem, results []fileResult, captureStart int64) (Snapshot, error) {
	snapshot := Snapshot{
		Files:              make(map[string]File, min(len(items), maxFiles)),
		CapturedAtUnixNano: captureStart,
	}
	used := 0
	var deferStack *dirStack
	var deferScratch *[]byte
	var deferSlab stringSlab
	defer func() {
		if deferStack != nil {
			deferStack.close()
		}
		if deferScratch != nil {
			putScratch(deferScratch)
		}
	}()

	for i, item := range items {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return Snapshot{}, err
			}
		}
		res := results[i]
		if res.status == resultSkip {
			continue
		}
		if res.status == resultErr {
			return Snapshot{}, fmt.Errorf("capture %s: %w", item.key, res.err)
		}
		if len(snapshot.Files) == maxFiles {
			return Snapshot{}, errTooManyFiles
		}

		if res.file.Omitted != "" {
			if res.file.Omitted == omitPermissionDenied && res.file.Size > int64(maxSnapshotBytes-used) {
				res.file.Omitted = omitSnapshotLimit
			}
			snapshot.Notes = append(snapshot.Notes, item.key+": "+res.file.Omitted)
			snapshot.Files[item.key] = res.file
			continue
		}

		remaining := int64(maxSnapshotBytes - used)
		if res.file.Size > remaining {
			file := File{
				Mode:    res.file.Mode,
				Size:    res.file.Size,
				Omitted: omitSnapshotLimit,
			}
			snapshot.Notes = append(snapshot.Notes, item.key+": "+file.Omitted)
			snapshot.Files[item.key] = file
			continue
		}

		if res.status == resultDeferred {
			if deferStack == nil {
				deferStack = &dirStack{root: rootDir}
				deferScratch = getScratch()
			}
			dir, ok := deferStack.cd(item.dir)
			if !ok {
				continue
			}
			res = inspectAndCaptureFile(dir, item.base, nil, 0, min(maxFileBytes, remaining), false, deferScratch, &deferSlab)
			if res.status == resultSkip {
				continue
			}
			if res.status == resultErr {
				return Snapshot{}, fmt.Errorf("capture %s: %w", item.key, res.err)
			}
			if res.file.Omitted != "" {
				snapshot.Notes = append(snapshot.Notes, item.key+": "+res.file.Omitted)
				snapshot.Files[item.key] = res.file
				continue
			}
		}

		if int64(res.contentLen) > remaining {
			file := File{
				Mode:    res.file.Mode,
				Size:    res.file.Size,
				Omitted: omitFileGrew,
			}
			snapshot.Notes = append(snapshot.Notes, item.key+": "+file.Omitted)
			snapshot.Files[item.key] = file
			continue
		}

		used += res.contentLen
		snapshot.Files[item.key] = res.file
	}
	return snapshot, nil
}

type ignorePattern struct {
	pattern  string
	dirOnly  bool
	hasSlash bool
}

func loadIgnorePatterns(root *os.Root) []ignorePattern {
	var patterns []ignorePattern
	for _, name := range []string{".gitignore", ".pearlignore"} {
		info, err := root.Lstat(name)
		if err != nil || workspacepath.IsLink(info) || !info.Mode().IsRegular() || workspacepath.LinkCount(info) != 1 {
			continue
		}
		contents, err := agent_functions.ReadFileIn(root, name, 64<<10)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(strings.NewReader(contents))
		for scanner.Scan() {
			raw := strings.TrimSpace(scanner.Text())
			if raw == "" || raw[0] == '#' || raw[0] == '!' {
				continue
			}
			dirOnly := strings.HasSuffix(raw, "/")
			cleaned := strings.TrimSuffix(strings.TrimPrefix(raw, "/"), "/")
			patterns = append(patterns, ignorePattern{
				pattern:  cleaned,
				dirOnly:  dirOnly,
				hasSlash: strings.Contains(cleaned, "/"),
			})
		}
	}
	return patterns
}

func ignoredWalkEntry(rel, name string, isDir bool, patterns []ignorePattern) bool {
	if strings.TrimSpace(name) == "" || isProtectedOrUnsafe(name) {
		return true
	}
	if isDir {
		switch name {
		case "node_modules", "vendor", ".venv", "venv", "__pycache__", "dist", "build", "target", ".next", "coverage":
			return true
		}
	}
	for _, p := range patterns {
		if p.dirOnly && !isDir {
			continue
		}
		target := name
		if p.hasSlash {
			target = rel
		}
		if match, _ := path.Match(p.pattern, target); match {
			return true
		}
	}
	return false
}

type walkedEntry struct {
	key string
	res fileResult
}

const walkedChunkSize = 32

type walkedChunk struct {
	items [walkedChunkSize]walkedEntry
	n     int
}

type walkedList struct {
	chunks []*walkedChunk
	total  int
}

func (l *walkedList) append(e walkedEntry) {
	var ch *walkedChunk
	if len(l.chunks) == 0 || l.chunks[len(l.chunks)-1].n == walkedChunkSize {
		ch = new(walkedChunk)
		l.chunks = append(l.chunks, ch)
	} else {
		ch = l.chunks[len(l.chunks)-1]
	}
	ch.items[ch.n] = e
	ch.n++
	l.total++
}

type walkQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	dirs   []string
	active int
	closed bool
}

func newWalkQueue(initial []string) *walkQueue {
	q := &walkQueue{
		dirs:   make([]string, len(initial)),
		active: len(initial),
	}
	copy(q.dirs, initial)
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *walkQueue) pop() (string, bool) {
	q.mu.Lock()
	for len(q.dirs) == 0 && q.active > 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.dirs) == 0 || q.closed {
		q.mu.Unlock()
		return "", false
	}
	n := len(q.dirs) - 1
	dir := q.dirs[n]
	q.dirs = q.dirs[:n]
	q.mu.Unlock()
	return dir, true
}

func (q *walkQueue) pushMany(dirs []string) {
	q.mu.Lock()
	if !q.closed {
		q.dirs = append(q.dirs, dirs...)
		q.active += len(dirs)
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func (q *walkQueue) doneOne() {
	q.mu.Lock()
	q.active--
	if q.active <= 0 {
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func (q *walkQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func captureNonGitWalk(ctx context.Context, root *os.Root, rootDir verifiedDir, previous *Snapshot, captureStart int64) (Snapshot, error) {
	patterns := loadIgnorePatterns(root)
	hasSlashPatterns := false
	for _, p := range patterns {
		if p.hasSlash {
			hasSlashPatterns = true
			break
		}
	}

	var rootSlab stringSlab
	var rootFiles []string
	var topDirs []string
	rootDirBuf := getDirBuf()
	err := rootDir.forEachEntry(*rootDirBuf, func(nameBytes []byte, kind entryKind) bool {
		nameStr := unsafe.String(unsafe.SliceData(nameBytes), len(nameBytes))
		isDir := kind == kindDir
		if ignoredWalkEntry(nameStr, nameStr, isDir, patterns) {
			return true
		}
		owned := rootSlab.allocString(nameBytes)
		if isDir {
			topDirs = append(topDirs, owned)
		} else if kind == kindRegular {
			rootFiles = append(rootFiles, owned)
		}
		return true
	})
	putDirBuf(rootDirBuf)
	if err != nil {
		return Snapshot{}, err
	}

	var prevFiles map[string]File
	var prevCapturedAt int64
	if previous != nil {
		prevFiles = previous.Files
		prevCapturedAt = previous.CapturedAtUnixNano
	}

	workers := min(runtime.GOMAXPROCS(0), maxWorkers)
	rootChunks := (len(rootFiles) + fileChunkSize - 1) / fileChunkSize
	totalWorkUnits := len(topDirs) + rootChunks
	if totalWorkUnits == 0 && (previous == nil || len(previous.Files) == 0) {
		return Snapshot{Files: make(map[string]File), CapturedAtUnixNano: captureStart}, nil
	}
	if totalWorkUnits < workers && len(topDirs) == 0 {
		workers = max(1, totalWorkUnits)
	}
	if len(topDirs) == 0 && len(rootFiles) < 64 {
		workers = 1
	}

	q := newWalkQueue(topDirs)
	var nextRootChunk atomic.Int64
	var fileCount atomic.Int64
	var approxUsed atomic.Int64
	var maxOmitPermSize atomic.Int64
	var errOnce sync.Once
	var firstErr error
	setErr := func(e error) {
		errOnce.Do(func() {
			firstErr = e
			q.close()
		})
	}

	workerOutputs := make([]walkedList, workers)

	runWorker := func(workerID int) {
		scratch := getScratch()
		defer putScratch(scratch)
		dirBuf := getDirBuf()
		defer putDirBuf(dirBuf)
		var slab stringSlab
		stack := dirStack{root: rootDir}
		defer stack.close()
		var out walkedList
		defer func() { workerOutputs[workerID] = out }()

		captureOne := func(dir *verifiedDir, key, base string) bool {
			var prevPtr *File
			if prevFiles != nil {
				if pf, ok := prevFiles[key]; ok {
					prevPtr = &pf
				}
			}
			deferRead := approxUsed.Load() > maxSnapshotBytes+maxFileBytes
			res := inspectAndCaptureFile(dir, base, prevPtr, prevCapturedAt, maxFileBytes, deferRead, scratch, &slab)
			if res.status == resultSkip {
				return true
			}
			if res.status == resultErr {
				setErr(fmt.Errorf("capture %s: %w", key, res.err))
				return false
			}
			if fileCount.Add(1) > maxFiles {
				setErr(errTooManyFiles)
				return false
			}
			if res.status == resultOK && res.contentLen > 0 {
				approxUsed.Add(int64(res.contentLen))
			} else if res.file.Omitted == omitPermissionDenied {
				for curMax := maxOmitPermSize.Load(); res.file.Size > curMax; curMax = maxOmitPermSize.Load() {
					if maxOmitPermSize.CompareAndSwap(curMax, res.file.Size) {
						break
					}
				}
			}
			out.append(walkedEntry{key: key, res: res})
			return true
		}

		// Process root-level file chunks first.
		for {
			c := int(nextRootChunk.Add(1)) - 1
			if c >= rootChunks {
				break
			}
			if ctx.Err() != nil {
				setErr(ctx.Err())
				return
			}
			lo := c * fileChunkSize
			hi := min(lo+fileChunkSize, len(rootFiles))
			for i := lo; i < hi; i++ {
				if i&63 == 0 && ctx.Err() != nil {
					setErr(ctx.Err())
					return
				}
				name := rootFiles[i]
				if !captureOne(&rootDir, name, name) {
					return
				}
			}
		}

		// Walk directory subtrees from the shared work queue.
		var childDirs []string
		for {
			dirPath, ok := q.pop()
			if !ok {
				return
			}
			for {
				if ctx.Err() != nil {
					q.doneOne()
					setErr(ctx.Err())
					return
				}
				dir, ok := stack.cd(dirPath)
				if !ok {
					break
				}
				childDirs = childDirs[:0]
				entryIdx := 0
				aborted := false
				err := dir.forEachEntry(*dirBuf, func(nameBytes []byte, kind entryKind) bool {
					if entryIdx&63 == 0 && ctx.Err() != nil {
						setErr(ctx.Err())
						aborted = true
						return false
					}
					entryIdx++
					baseTmp := unsafe.String(unsafe.SliceData(nameBytes), len(nameBytes))
					isDir := kind == kindDir
					var rel string
					if hasSlashPatterns {
						rel = slab.joinSlash(dirPath, baseTmp)
					}
					if ignoredWalkEntry(rel, baseTmp, isDir, patterns) {
						return true
					}
					if rel == "" {
						rel = slab.joinSlash(dirPath, baseTmp)
					}
					if isDir {
						childDirs = append(childDirs, rel)
						return true
					}
					if kind == kindRegular {
						baseOwned := rel[len(dirPath)+1:]
						if !captureOne(dir, rel, baseOwned) {
							aborted = true
							return false
						}
					}
					return true
				})
				if aborted {
					q.doneOne()
					return
				}
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						break
					}
					q.doneOne()
					setErr(err)
					return
				}
				if len(childDirs) == 0 {
					break
				}
				if len(childDirs) > 1 {
					q.pushMany(childDirs[1:])
				}
				dirPath = childDirs[0]
			}
			q.doneOne()
		}
	}

	if workers <= 1 {
		runWorker(0)
	} else {
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := range workers {
			go func(id int) {
				defer wg.Done()
				runWorker(id)
			}(w)
		}
		wg.Wait()
	}

	if firstErr != nil {
		return Snapshot{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}

	totalEntries := 0
	for i := range workerOutputs {
		totalEntries += workerOutputs[i].total
	}

	// Fast path: total bytes (including any permission-denied file's size) fit
	// within maxSnapshotBytes and count <= maxFiles, so insertion order cannot
	// affect the 32 MiB snapshot budget or permission-vs-limit omission reason.
	if approxUsed.Load()+maxOmitPermSize.Load() <= maxSnapshotBytes && totalEntries <= maxFiles {
		mapCap := totalEntries
		if previous != nil && len(previous.Files) > mapCap {
			mapCap = len(previous.Files)
		}
		snapshot := Snapshot{
			Files:              make(map[string]File, min(mapCap, maxFiles)),
			CapturedAtUnixNano: captureStart,
		}
		used := 0
		for i := range workerOutputs {
			for _, ch := range workerOutputs[i].chunks {
				for j := 0; j < ch.n; j++ {
					e := ch.items[j]
					if e.res.file.Omitted != "" {
						snapshot.Notes = append(snapshot.Notes, e.key+": "+e.res.file.Omitted)
					} else {
						used += e.res.contentLen
					}
					snapshot.Files[e.key] = e.res.file
				}
			}
		}

		// Inspect any previously-captured paths not seen by the walk (e.g.,
		// newly ignored files that still exist on disk).
		if previous != nil && len(previous.Files) > 0 {
			var missing []string
			for name := range previous.Files {
				if _, ok := snapshot.Files[name]; !ok {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				slices.Sort(missing)
				extraSnap, err := capturePathList(ctx, rootDir, missing, previous, false, captureStart)
				if err != nil {
					return Snapshot{}, err
				}
				if len(extraSnap.Files) > 0 {
					extraBytes := 0
					extraMaxPerm := int64(0)
					for _, f := range extraSnap.Files {
						if f.Omitted == "" {
							extraBytes += int(f.Size)
						} else if f.Omitted == omitPermissionDenied && f.Size > extraMaxPerm {
							extraMaxPerm = f.Size
						}
					}
					maxPerm := max(maxOmitPermSize.Load(), extraMaxPerm)
					if int64(used+extraBytes)+maxPerm <= maxSnapshotBytes && len(snapshot.Files)+len(extraSnap.Files) <= maxFiles {
						for k, f := range extraSnap.Files {
							snapshot.Files[k] = f
						}
						snapshot.Notes = append(snapshot.Notes, extraSnap.Notes...)
					} else {
						return reconcileWalkWithBudget(ctx, rootDir, workerOutputs, missing, previous, captureStart)
					}
				}
			}
		}

		if len(snapshot.Notes) > 1 {
			slices.SortFunc(snapshot.Notes, func(a, b string) int {
				ka, _, _ := strings.Cut(a, ": ")
				kb, _, _ := strings.Cut(b, ": ")
				if c := strings.Compare(ka, kb); c != 0 {
					return c
				}
				return strings.Compare(a, b)
			})
		}
		return snapshot, nil
	}

	var extra []string
	if previous != nil && len(previous.Files) > 0 {
		seen := make(map[string]struct{}, totalEntries)
		for i := range workerOutputs {
			for _, ch := range workerOutputs[i].chunks {
				for j := 0; j < ch.n; j++ {
					seen[ch.items[j].key] = struct{}{}
				}
			}
		}
		for name := range previous.Files {
			if _, ok := seen[name]; !ok {
				extra = append(extra, name)
			}
		}
	}
	return reconcileWalkWithBudget(ctx, rootDir, workerOutputs, extra, previous, captureStart)
}

func reconcileWalkWithBudget(ctx context.Context, rootDir verifiedDir, workerOutputs []walkedList, extra []string, previous *Snapshot, captureStart int64) (Snapshot, error) {
	total := len(extra)
	for i := range workerOutputs {
		total += workerOutputs[i].total
	}
	all := make([]walkedEntry, 0, total)
	for i := range workerOutputs {
		for _, ch := range workerOutputs[i].chunks {
			all = append(all, ch.items[:ch.n]...)
		}
	}

	if len(extra) > 0 {
		slices.Sort(extra)
		scratch := getScratch()
		defer putScratch(scratch)
		var slab stringSlab
		stack := dirStack{root: rootDir}
		defer stack.close()
		var prevFiles map[string]File
		var prevCapturedAt int64
		if previous != nil {
			prevFiles = previous.Files
			prevCapturedAt = previous.CapturedAtUnixNano
		}
		for _, name := range extra {
			cleanSlash, ok := validateRelPath(name)
			if !ok {
				continue
			}
			dirPath, base := splitDirBase(cleanSlash)
			dir, ok := stack.cd(dirPath)
			if !ok {
				continue
			}
			var prevPtr *File
			if prevFiles != nil {
				if pf, ok := prevFiles[name]; ok {
					prevPtr = &pf
				}
			}
			res := inspectAndCaptureFile(dir, base, prevPtr, prevCapturedAt, maxFileBytes, true, scratch, &slab)
			if res.status == resultSkip {
				continue
			}
			all = append(all, walkedEntry{key: name, res: res})
		}
	}

	slices.SortFunc(all, func(a, b walkedEntry) int {
		return strings.Compare(a.key, b.key)
	})

	items := make([]pathItem, 0, len(all))
	results := make([]fileResult, 0, len(all))
	for _, e := range all {
		cleanSlash, ok := validateRelPath(e.key)
		if !ok {
			continue
		}
		dirPath, base := splitDirBase(cleanSlash)
		items = append(items, pathItem{key: e.key, dir: dirPath, base: base})
		results = append(results, e.res)
	}
	return finalizeOrderedResults(ctx, rootDir, items, results, captureStart)
}

type boundedBuffer struct {
	buffer   bytes.Buffer
	exceeded bool
}

func (b *boundedBuffer) String() string { return b.buffer.String() }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > maxDiscoveryBytes-b.buffer.Len() {
		b.exceeded = true
		return 0, errors.New("Git file list exceeds 2 MiB")
	}
	return b.buffer.Write(p)
}

func hasGitEnvPrefix(s string) bool {
	return len(s) >= 4 &&
		(s[0] == 'G' || s[0] == 'g') &&
		(s[1] == 'I' || s[1] == 'i') &&
		(s[2] == 'T' || s[2] == 't') &&
		s[3] == '_'
}

var notGitRepoBytes = []byte("not a git repository")

func gitFiles(parent context.Context, directory string) ([]string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "git", "--no-optional-locks", "-c", "core.fsmonitor=false", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ".")
	command.Dir = directory
	// An inherited GIT_DIR or GIT_WORK_TREE must not point at another project.
	environ := os.Environ()
	env := make([]string, 0, len(environ)+1)
	for _, value := range environ {
		if !hasGitEnvPrefix(value) {
			env = append(env, value)
		}
	}
	env = append(env, "LC_ALL=C")
	command.Env = env
	command.WaitDelay = time.Second
	var output boundedBuffer
	var stderr boundedBuffer
	command.Stdout = &output
	command.Stderr = &stderr
	err := command.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if output.exceeded || stderr.exceeded {
		return nil, errors.New("Git file discovery exceeds the 2 MiB limit")
	}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || bytes.Contains(stderr.buffer.Bytes(), notGitRepoBytes) {
			return nil, errGitUnavailable
		}
		return nil, fmt.Errorf("discover Git files: %w", err)
	}
	raw := output.buffer.Bytes()
	if len(raw) > 0 && raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	if len(raw) == 0 {
		return nil, nil
	}
	count := bytes.Count(raw, []byte{0}) + 1
	if count > maxFiles {
		return nil, errTooManyFiles
	}
	// output is owned exclusively by this call and is never mutated again, so
	// slicing substrings out of a single string view avoids copying every path.
	dataStr := unsafe.String(unsafe.SliceData(raw), len(raw))
	paths := make([]string, 0, count)
	for {
		idx := strings.IndexByte(dataStr, 0)
		if idx < 0 {
			paths = append(paths, dataStr)
			break
		}
		paths = append(paths, dataStr[:idx])
		dataStr = dataStr[idx+1:]
	}
	return paths, nil
}

func Compare(before, after Snapshot) Report {
	report := Report{Changes: []Change{}}
	if len(before.Notes) > 0 || len(after.Notes) > 0 {
		seenNotes := make(map[string]struct{}, len(before.Notes)+len(after.Notes))
		report.Notes = make([]string, 0, len(before.Notes)+len(after.Notes))
		for _, note := range before.Notes {
			if _, ok := seenNotes[note]; !ok {
				seenNotes[note] = struct{}{}
				report.Notes = append(report.Notes, note)
			}
		}
		for _, note := range after.Notes {
			if _, ok := seenNotes[note]; !ok {
				seenNotes[note] = struct{}{}
				report.Notes = append(report.Notes, note)
			}
		}
	}

	var stackChanged [16]string
	changed := stackChanged[:0]
	matched := 0
	for name, old := range before.Files {
		current, has := after.Files[name]
		if !has {
			changed = append(changed, name)
			continue
		}
		matched++
		if old.Hash != current.Hash || old.Mode != current.Mode || old.Size != current.Size || old.Omitted != current.Omitted {
			changed = append(changed, name)
		}
	}
	if matched < len(after.Files) {
		for name := range after.Files {
			if _, had := before.Files[name]; !had {
				changed = append(changed, name)
			}
		}
	}
	if len(changed) == 0 {
		return report
	}

	slices.Sort(changed)
	report.Changes = make([]Change, 0, len(changed))
	remaining := 4 << 20
	for _, name := range changed {
		old, had := before.Files[name]
		current, has := after.Files[name]
		change := Change{Path: strings.Clone(name), Action: "modified"}
		if !had {
			change.Action = "created"
		} else if !has {
			change.Action = "deleted"
		}
		switch {
		case old.Omitted != "" || current.Omitted != "":
			change.Note = "Contents unavailable; see capture notes."
		case old.Binary || current.Binary:
			change.Note = "Binary file changed; text diff unavailable."
		case remaining == 0:
			change.Note = "Diff omitted by the report size limit."
		default:
			limit := min(64<<10, remaining)
			var truncated bool
			change.Diff, truncated = unifiedDiffLimited(name, old.Text, current.Text, had, has, limit)
			if truncated {
				for !utf8.ValidString(change.Diff) {
					change.Diff = change.Diff[:len(change.Diff)-1]
				}
				change.Note = "Diff truncated by the report size limit."
			}
			remaining -= len(change.Diff)
		}
		if had && has && old.Mode != current.Mode {
			change.Note = strings.TrimSpace(fmt.Sprintf("%s Permissions: %04o -> %04o.", change.Note, old.Mode, current.Mode))
		}
		report.Changes = append(report.Changes, change)
	}
	return report
}
