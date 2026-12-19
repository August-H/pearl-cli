package workspacechanges

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unsafe"
)

const (
	diffContextLines = 3
	diffMaxSmallD    = 128
	diffMaxLinearD   = 1024
	diffMaxBudget    = 500000
	diffMaxDepth     = 32

	// Local byte-resync parameters: when edits are separated by >= 7 unchanged
	// lines (guaranteed separate hunks) and >= 128 identical bytes, we skip
	// indexing/hashing the unchanged spans entirely.
	resyncMaxWindow = 10
	resyncMinLines  = 2*diffContextLines + 1 // 7 lines guarantees separate hunks
	resyncMinBytes  = 128

	// Pool retention limits keep memory bounded after large or adversarial inputs.
	poolMaxLines  = 32768
	poolMaxHT     = 65536
	poolMaxEdits  = 8192
	poolMaxChunks = 4096

	// anchorSlot packs a 24-bit line index and 8-bit count into a uint32.
	maxAnchorLines = 1<<24 - 1
)

type lineSpan struct {
	start uint32
	end   uint32
	hash  uint64
}

type editSpan struct {
	aStart int32
	aEnd   int32
	bStart int32
	bEnd   int32
}

// syncChunk represents a small localized differing region found by byte-level
// resyncing. Adjacent syncChunks are guaranteed to be separated by >= 7
// unchanged lines so their hunks never overlap or merge.
type syncChunk struct {
	a0, a1       int
	b0, b1       int
	aLine, bLine int
	da, db       int
	leadCount    int
	trailCount   int
	leadOffs     [diffContextLines + 1]int
	trailOffs    [diffContextLines + 1]int
}

// anchorSlot is 16 bytes (4 slots per 64-byte cache line) and stores the full
// 64-bit hash so probing never touches aLines or line text.
// aVal packs (aIdx << 8) | aCount (0 means empty slot).
// bVal packs (bIdx << 8) | bCount (0 means not yet seen in b).
type anchorSlot struct {
	hash uint64
	aVal uint32
	bVal uint32
}

type anchorMatch struct {
	aIdx    int32
	bIdx    int32
	slotIdx int32
}

type diffScratch struct {
	aLines      []lineSpan
	bLines      []lineSpan
	ht          []anchorSlot
	matches     []anchorMatch
	lisTails    []int32
	lisIdx      []int32
	lisPrev     []int32
	anchors     []anchorMatch
	v           []int32
	trace       []int32
	vf          []int32
	vb          []int32
	revEdits    []editSpan
	edits       []editSpan
	chunks      []syncChunk
	chunkALines []lineSpan
	chunkBLines []lineSpan
	chunkEdits  []editSpan
}

var diffScratchPool = sync.Pool{
	New: func() any {
		return &diffScratch{}
	},
}

func getDiffScratch() *diffScratch {
	s := diffScratchPool.Get().(*diffScratch)
	s.aLines = s.aLines[:0]
	s.bLines = s.bLines[:0]
	s.edits = s.edits[:0]
	s.chunks = s.chunks[:0]
	return s
}

func putDiffScratch(s *diffScratch) {
	if cap(s.aLines) > poolMaxLines {
		s.aLines = nil
	}
	if cap(s.bLines) > poolMaxLines {
		s.bLines = nil
	}
	if cap(s.ht) > poolMaxHT {
		s.ht = nil
	}
	if cap(s.matches) > poolMaxLines {
		s.matches = nil
	}
	if cap(s.lisTails) > poolMaxLines {
		s.lisTails = nil
	}
	if cap(s.lisIdx) > poolMaxLines {
		s.lisIdx = nil
	}
	if cap(s.lisPrev) > poolMaxLines {
		s.lisPrev = nil
	}
	if cap(s.anchors) > poolMaxLines {
		s.anchors = nil
	}
	if cap(s.v) > 2*diffMaxSmallD+3 {
		s.v = nil
	}
	if cap(s.trace) > (diffMaxSmallD+1)*(diffMaxSmallD+2)/2 {
		s.trace = nil
	}
	if cap(s.vf) > 2*diffMaxLinearD+3 {
		s.vf = nil
	}
	if cap(s.vb) > 2*diffMaxLinearD+3 {
		s.vb = nil
	}
	if cap(s.revEdits) > poolMaxEdits {
		s.revEdits = nil
	}
	if cap(s.edits) > poolMaxEdits {
		s.edits = nil
	}
	if cap(s.chunks) > poolMaxChunks {
		s.chunks = nil
	}
	if cap(s.chunkALines) > 64 {
		s.chunkALines = nil
	}
	if cap(s.chunkBLines) > 64 {
		s.chunkBLines = nil
	}
	if cap(s.chunkEdits) > 64 {
		s.chunkEdits = nil
	}
	diffScratchPool.Put(s)
}

// unifiedDiff produces a git-apply compatible unified diff using byte-level
// prefix/suffix trimming, local byte-resyncing across unchanged spans,
// Patience/Histogram anchoring, and bounded Myers diff.
func unifiedDiff(name, before, after string, had, has bool) string {
	diff, _ := unifiedDiffLimited(name, before, after, had, has, math.MaxInt)
	return diff
}

// Apply the byte limit only during emission. Matching and hunk selection must
// see the complete inputs, even when only a prefix of the patch will be kept.
func unifiedDiffLimited(name, before, after string, had, has bool, limit int) (string, bool) {
	out := diffOutput{limit: limit}
	out.generate(name, before, after, had, has)
	return bytesToString(out.buf), out.truncated
}

func (out *diffOutput) generate(name, before, after string, had, has bool) {
	if before == after {
		return
	}
	// Fast path for pure creation, deletion, or truncation.
	if before == "" || after == "" {
		out.unifiedDiffSingleSide(name, before, after, had, has)
		return
	}

	// 1. Byte-level common prefix trimmed back to a line boundary.
	p := commonPrefixBytes(before, after)
	prefixEnd := strings.LastIndexByte(before[:p], '\n') + 1

	// 2. Byte-level common suffix trimmed forward to a line boundary in both texts.
	remA := before[prefixEnd:]
	remB := after[prefixEnd:]
	s := commonSuffixBytes(remA, remB)
	if s > 0 {
		aSuf := len(remA) - s
		bSuf := len(remB) - s
		aAtBoundary := aSuf == 0 || remA[aSuf-1] == '\n'
		bAtBoundary := bSuf == 0 || remB[bSuf-1] == '\n'
		if !aAtBoundary || !bAtBoundary {
			nl := strings.IndexByte(remA[aSuf:], '\n')
			if nl < 0 {
				s = 0
			} else {
				s -= nl + 1
			}
		}
	}

	midA := remA[:len(remA)-s]
	midB := remB[:len(remB)-s]
	sufText := remA[len(remA)-s:]

	// Count prefix lines and locate up to 3 lines of leading and trailing context
	// directly in byte slices without splitting the unchanged regions.
	prefixLines := 0
	prefixCtxStart := prefixEnd
	prefixCtxCount := 0
	if prefixEnd > 0 {
		prefixLines = strings.Count(before[:prefixEnd], "\n")
		prefixCtxStart, prefixCtxCount = lastNLinesStart(before, prefixEnd, diffContextLines)
	}

	suffixCtxEnd, suffixCtxCount := firstNLinesEnd(sufText, diffContextLines)
	prefixCtx := before[prefixCtxStart:prefixEnd]
	suffixCtx := sufText[:suffixCtxEnd]

	// Fast path when one middle side is empty (pure insertion or deletion).
	if len(midA) == 0 || len(midB) == 0 {
		out.emitSingleMiddleEdit(name, had, has, prefixLines, prefixCtx, prefixCtxCount, midA, midB, suffixCtx, suffixCtxCount)
		return
	}

	sc := getDiffScratch()
	defer putDiffScratch(sc)

	// 3. Local byte-resync fast path for large middle regions: zip across
	// byte-identical spans separated by small localized edits without indexing
	// or hashing unchanged lines.
	posA, posB := 0, 0
	aLine, bLine := prefixLines, prefixLines
	if len(midA) >= 256 && len(midB) >= 256 {
		posA, posB, aLine, bLine = scanLocalResyncChunks(midA, midB, prefixLines, sc)
	}

	// If the entire middle was resolved by local resync, emit directly.
	if posA == len(midA) && posB == len(midB) {
		out.emitSyncedAndTail(
			name, had, has,
			prefixCtx, prefixCtxCount,
			midA, midB, sc,
			0, 0, "", "", nil, nil, nil,
			suffixCtx, suffixCtxCount,
		)
		return
	}

	// 4. Diff the remaining tail (or entire middle if resync did not apply)
	// using Patience/Histogram anchoring + bounded Myers.
	tailA := midA[posA:]
	tailB := midB[posB:]
	sc.aLines = indexLines(tailA, sc.aLines[:0])
	sc.bLines = indexLines(tailB, sc.bLines[:0])

	eng := diffEngine{
		midA:   tailA,
		midB:   tailB,
		a:      sc.aLines,
		b:      sc.bLines,
		s:      sc,
		budget: diffMaxBudget,
	}
	eng.diffRange(0, len(sc.aLines), 0, len(sc.bLines), 0)
	eng.shiftEdits()

	if len(sc.chunks) == 0 {
		est := len(name)*2 + 48 + estimateHunksBytes(prefixCtx, prefixCtxCount, tailA, tailB, sc.aLines, sc.bLines, sc.edits, suffixCtx, suffixCtxCount)
		out.start(est, name, had, has)
		out.appendHunks(aLine, bLine, prefixCtx, prefixCtxCount, tailA, tailB, sc.aLines, sc.bLines, sc.edits, suffixCtx, suffixCtxCount)
		return
	}

	out.emitSyncedAndTail(
		name, had, has,
		prefixCtx, prefixCtxCount,
		midA, midB, sc,
		aLine, bLine, tailA, tailB, sc.aLines, sc.bLines, sc.edits,
		suffixCtx, suffixCtxCount,
	)
}

func lastNLinesStart(s string, end, maxLines int) (start, count int) {
	pos := end
	for count < maxLines && pos > 0 {
		prev := strings.LastIndexByte(s[:pos-1], '\n')
		pos = prev + 1
		count++
	}
	return pos, count
}

func firstNLinesEnd(s string, maxLines int) (end, count int) {
	pos := 0
	for count < maxLines && pos < len(s) {
		nl := strings.IndexByte(s[pos:], '\n')
		if nl < 0 {
			return len(s), count + 1
		}
		pos += nl + 1
		count++
	}
	return pos, count
}

func lastNLineOffsets(s string, end, maxLines int, offs *[diffContextLines + 1]int) int {
	if end == 0 {
		offs[0] = 0
		return 0
	}
	var rev [diffContextLines + 1]int
	rev[0] = end
	pos := end
	count := 0
	for count < maxLines && pos > 0 {
		prev := strings.LastIndexByte(s[:pos-1], '\n')
		pos = prev + 1
		count++
		rev[count] = pos
	}
	for i := 0; i <= count; i++ {
		offs[i] = rev[count-i]
	}
	return count
}

func firstNLineOffsets(s string, start, maxLines int, offs *[diffContextLines + 1]int) int {
	offs[0] = start
	pos := start
	count := 0
	for count < maxLines && pos < len(s) {
		nl := strings.IndexByte(s[pos:], '\n')
		if nl < 0 {
			count++
			offs[count] = len(s)
			return count
		}
		pos += nl + 1
		count++
		offs[count] = pos
	}
	return count
}

func (out *diffOutput) appendPrefixedOffsets(prefix byte, s string, offs []int, count int) {
	for i := 0; i < count && !out.truncated; i++ {
		out.appendLine(prefix, s[offs[i]:offs[i+1]])
	}
}

func smallChunkLinesDisjoint(a string, da int, b string, db int, aOff, bOff *[5]int) bool {
	if da > 4 || db > 4 {
		return false
	}
	aOff[0] = 0
	pos := 0
	for i := 0; i < da; i++ {
		nl := strings.IndexByte(a[pos:], '\n')
		if nl < 0 {
			pos = len(a)
		} else {
			pos += nl + 1
		}
		aOff[i+1] = pos
	}
	bOff[0] = 0
	pos = 0
	for j := 0; j < db; j++ {
		nl := strings.IndexByte(b[pos:], '\n')
		if nl < 0 {
			pos = len(b)
		} else {
			pos += nl + 1
		}
		bOff[j+1] = pos
	}
	for i := 0; i < da; i++ {
		as, ae := aOff[i], aOff[i+1]
		alen := ae - as
		for j := 0; j < db; j++ {
			bs, be := bOff[j], bOff[j+1]
			if be-bs == alen && (alen == 0 || (a[as] == b[bs] && a[as:ae] == b[bs:be])) {
				return false
			}
		}
	}
	return true
}

// extendLineOffsets extends an existing offset table offs[0..cur] up to
// maxLines lines in s.
func extendLineOffsets(s string, offs *[resyncMaxWindow + 2]int, cur, maxLines int) int {
	pos := offs[cur]
	k := cur
	for k < maxLines && pos < len(s) {
		nl := strings.IndexByte(s[pos:], '\n')
		if nl < 0 {
			k++
			offs[k] = len(s)
			return k
		}
		pos += nl + 1
		k++
		offs[k] = pos
	}
	return k
}

// scanLocalResyncChunks scans midA and midB looking for localized edits
// (<= resyncMaxWindow lines) followed by long byte-identical runs (>= 7 lines
// and >= 128 bytes, or EOF). Stops and returns the current byte/line cursor if
// a non-local change is encountered so the caller can hand the remainder to
// Patience/Histogram + Myers.
func scanLocalResyncChunks(midA, midB string, prefixLines int, sc *diffScratch) (posA, posB, aLine, bLine int) {
	aLine, bLine = prefixLines, prefixLines
	var aOff, bOff [resyncMaxWindow + 2]int

	for posA < len(midA) || posB < len(midB) {
		remA := midA[posA:]
		remB := midB[posB:]

		aOff[0], bOff[0] = 0, 0
		// Start with a 3-line lookahead (covers 1-2 line edits without scanning
		// ahead unnecessarily), expanding lazily as sum grows.
		const fastLookahead = 3
		kA := extendLineOffsets(remA, &aOff, 0, fastLookahead)
		kB := extendLineOffsets(remB, &bOff, 0, fastLookahead)

		// If the entire remaining middle fits within the local window, record it
		// as the final chunk and finish!
		if aOff[kA] == len(remA) && bOff[kB] == len(remB) && kA <= resyncMaxWindow && kB <= resyncMaxWindow {
			sc.chunks = append(sc.chunks, syncChunk{
				a0:    posA,
				a1:    len(midA),
				b0:    posB,
				b1:    len(midB),
				aLine: aLine,
				bLine: bLine,
				da:    kA,
				db:    kB,
			})
			return len(midA), len(midB), aLine + kA, bLine + kB
		}

		// Search (da, db) in order of increasing da+db for a clean byte-identical
		// resync point.
		found := false
		var bestDA, bestDB, bestSyncBytes, bestSyncLines int

		for sum := 1; sum <= resyncMaxWindow*2 && !found; sum++ {
			need := min(sum+1, resyncMaxWindow+1)
			if kA < need && aOff[kA] < len(remA) {
				kA = extendLineOffsets(remA, &aOff, kA, need)
			}
			if kB < need && bOff[kB] < len(remB) {
				kB = extendLineOffsets(remB, &bOff, kB, need)
			}
			if aOff[kA] == len(remA) && bOff[kB] == len(remB) && kA <= resyncMaxWindow && kB <= resyncMaxWindow {
				sc.chunks = append(sc.chunks, syncChunk{
					a0:    posA,
					a1:    len(midA),
					b0:    posB,
					b1:    len(midB),
					aLine: aLine,
					bLine: bLine,
					da:    kA,
					db:    kB,
				})
				return len(midA), len(midB), aLine + kA, bLine + kB
			}
			if sum > kA+kB && aOff[kA] == len(remA) && bOff[kB] == len(remB) {
				break
			}
			daMin := max(0, sum-resyncMaxWindow)
			daMax := min(sum, resyncMaxWindow)
			if daMax > kA {
				daMax = kA
			}
			for da := daMin; da <= daMax; da++ {
				db := sum - da
				if db > kB {
					continue
				}
				// Both at EOF?
				if aOff[da] == len(remA) && bOff[db] == len(remB) {
					bestDA, bestDB, bestSyncBytes, bestSyncLines = da, db, 0, 0
					found = true
					break
				}
				// Must have at least 1 line available on both sides to compare.
				if da >= kA || db >= kB {
					continue
				}
				aLineStart, aLineEnd := aOff[da], aOff[da+1]
				bLineStart, bLineEnd := bOff[db], bOff[db+1]
				if aLineEnd-aLineStart != bLineEnd-bLineStart || remA[aLineStart] != remB[bLineStart] {
					continue
				}
				if remA[aLineStart:aLineEnd] != remB[bLineStart:bLineEnd] {
					continue
				}

				// First line matches! Measure full byte-identical run from here.
				tailRemA := remA[aLineStart:]
				tailRemB := remB[bLineStart:]
				m := (aLineEnd - aLineStart) + commonPrefixBytes(tailRemA[aLineEnd-aLineStart:], tailRemB[bLineEnd-bLineStart:])

				if m == len(tailRemA) && m == len(tailRemB) {
					bestDA, bestDB, bestSyncBytes = da, db, m
					bestSyncLines = countLines(tailRemA[:m])
					found = true
					break
				}
				syncBytes := strings.LastIndexByte(tailRemA[:m], '\n') + 1
				if syncBytes >= resyncMinBytes {
					if nlCount := strings.Count(tailRemA[:syncBytes], "\n"); nlCount >= resyncMinLines {
						bestDA, bestDB, bestSyncBytes, bestSyncLines = da, db, syncBytes, nlCount
						found = true
						break
					}
				}
			}
		}

		if !found {
			return posA, posB, aLine, bLine
		}

		chunkA1 := posA + aOff[bestDA]
		chunkB1 := posB + bOff[bestDB]
		sc.chunks = append(sc.chunks, syncChunk{
			a0:    posA,
			a1:    chunkA1,
			b0:    posB,
			b1:    chunkB1,
			aLine: aLine,
			bLine: bLine,
			da:    bestDA,
			db:    bestDB,
		})

		aLine += bestDA + bestSyncLines
		bLine += bestDB + bestSyncLines
		posA = chunkA1 + bestSyncBytes
		posB = chunkB1 + bestSyncBytes
	}

	return posA, posB, aLine, bLine
}

func (out *diffOutput) emitSyncedAndTail(
	name string, had, has bool,
	prefixCtx string, prefixCtxCount int,
	midA, midB string,
	sc *diffScratch,
	tailALine, tailBLine int,
	tailA, tailB string,
	tailALines, tailBLines []lineSpan,
	tailEdits []editSpan,
	suffixCtx string, suffixCtxCount int,
) {
	chunks := sc.chunks

	// Locate exact leading/trailing context line offsets for each chunk once and
	// calculate a tight total byte estimate for a single Grow allocation.
	est := len(name)*2 + 32
	for i := range chunks {
		c := &chunks[i]
		if c.a0 > 0 {
			c.leadCount = lastNLineOffsets(midA, c.a0, diffContextLines, &c.leadOffs)
			est += (c.a0 - c.leadOffs[0]) + c.leadCount
		} else {
			c.leadOffs[0] = 0
			c.leadCount = 0
		}
		if c.leadCount < diffContextLines && prefixCtxCount > 0 {
			est += len(prefixCtx) + min(diffContextLines-c.leadCount, prefixCtxCount)
		}
		if c.a1 < len(midA) {
			c.trailCount = firstNLineOffsets(midA, c.a1, diffContextLines, &c.trailOffs)
			est += (c.trailOffs[c.trailCount] - c.a1) + c.trailCount
		} else {
			c.trailOffs[0] = c.a1
			c.trailCount = 0
		}
		if c.trailCount < diffContextLines && suffixCtxCount > 0 {
			est += len(suffixCtx) + min(diffContextLines-c.trailCount, suffixCtxCount)
		}
		est += 22 + (c.a1 - c.a0) + (c.b1 - c.b0) + c.da + c.db
	}
	if len(tailEdits) > 0 {
		tailPreStart, tailPreCount := lastNLinesStart(midA, len(midA)-len(tailA), diffContextLines)
		tailPreCtx := midA[tailPreStart : len(midA)-len(tailA)]
		est += estimateHunksBytes(tailPreCtx, tailPreCount, tailA, tailB, tailALines, tailBLines, tailEdits, suffixCtx, suffixCtxCount)
	}
	if len(midA) > 0 && midA[len(midA)-1] != '\n' {
		est += 32
	}
	if len(midB) > 0 && midB[len(midB)-1] != '\n' {
		est += 32
	}
	if len(suffixCtx) > 0 && suffixCtx[len(suffixCtx)-1] != '\n' {
		est += 32
	}

	out.start(est, name, had, has)

	// Save tailEdits slice header if present so we can temporarily reuse sc.edits
	// for each chunk's small Myers diff without any heap allocations.
	savedEdits := sc.edits

	var smallAOff, smallBOff [5]int
	for i := range chunks {
		if out.truncated {
			break
		}
		c := &chunks[i]

		leadMidCount := c.leadCount
		leadPreCount := 0
		var leadPreStr string
		if leadMidCount < diffContextLines && prefixCtxCount > 0 {
			leadPreCount = min(diffContextLines-leadMidCount, prefixCtxCount)
			leadPreStr = suffixLinesOf(prefixCtx, prefixCtxCount, leadPreCount)
		}

		trailMidCount := c.trailCount
		trailSufCount := 0
		var trailSufStr string
		if trailMidCount < diffContextLines && suffixCtxCount > 0 {
			trailSufCount = min(diffContextLines-trailMidCount, suffixCtxCount)
			trailSufStr = prefixLinesOf(suffixCtx, suffixCtxCount, trailSufCount)
		}

		chunkA := midA[c.a0:c.a1]
		chunkB := midB[c.b0:c.b1]

		// Fast path: pure insert, pure delete, single-line replace, or small
		// disjoint modification chunk (no indexLines / hashing / Myers needed!).
		direct := c.da == 0 || c.db == 0
		useSmallOffs := false
		if !direct {
			if c.da == 1 && c.db == 1 {
				smallAOff[0], smallAOff[1] = 0, len(chunkA)
				smallBOff[0], smallBOff[1] = 0, len(chunkB)
				direct = true
				useSmallOffs = true
			} else if c.da <= 4 && c.db <= 4 && smallChunkLinesDisjoint(chunkA, c.da, chunkB, c.db, &smallAOff, &smallBOff) {
				direct = true
				useSmallOffs = true
			}
		}
		if direct {
			leadCtx := leadPreCount + leadMidCount
			trailCtx := trailMidCount + trailSufCount
			oldCount := leadCtx + c.da + trailCtx
			newCount := leadCtx + c.db + trailCtx
			oldStart := c.aLine - leadCtx + 1
			newStart := c.bLine - leadCtx + 1
			if oldCount == 0 {
				oldStart--
			}
			if newCount == 0 {
				newStart--
			}
			out.appendHunkHeader(oldStart, oldCount, newStart, newCount)
			if leadPreCount > 0 {
				out.appendPrefixedLines(' ', leadPreStr)
			}
			if leadMidCount > 0 {
				out.appendPrefixedOffsets(' ', midA, c.leadOffs[:], leadMidCount)
			}
			if c.da > 0 {
				if useSmallOffs {
					out.appendPrefixedOffsets('-', chunkA, smallAOff[:], c.da)
				} else {
					out.appendPrefixedLines('-', chunkA)
				}
			}
			if c.db > 0 {
				if useSmallOffs {
					out.appendPrefixedOffsets('+', chunkB, smallBOff[:], c.db)
				} else {
					out.appendPrefixedLines('+', chunkB)
				}
			}
			if trailMidCount > 0 {
				out.appendPrefixedOffsets(' ', midA, c.trailOffs[:], trailMidCount)
			}
			if trailSufCount > 0 {
				out.appendPrefixedLines(' ', trailSufStr)
			}
			continue
		}

		// Small modification chunk with internal matching lines: reuse pooled
		// scratch buffers (zero allocs).
		leadMidStr := midA[c.leadOffs[0]:c.a0]
		trailMidStr := midA[c.a1:c.trailOffs[c.trailCount]]
		sc.chunkALines = indexLines(chunkA, sc.chunkALines[:0])
		sc.chunkBLines = indexLines(chunkB, sc.chunkBLines[:0])
		sc.edits = sc.chunkEdits[:0]
		eng := diffEngine{
			midA:   chunkA,
			midB:   chunkB,
			a:      sc.chunkALines,
			b:      sc.chunkBLines,
			s:      sc,
			budget: diffMaxBudget,
		}
		if !eng.myersSmall(0, len(sc.chunkALines), 0, len(sc.chunkBLines), len(sc.chunkALines)+len(sc.chunkBLines)) {
			eng.addEdit(0, len(sc.chunkALines), 0, len(sc.chunkBLines))
		}
		eng.shiftEdits()
		sc.chunkEdits = sc.edits

		out.appendChunkHunks(
			c.aLine, c.bLine,
			leadPreStr, leadPreCount,
			leadMidStr, leadMidCount,
			chunkA, chunkB, sc.chunkALines, sc.chunkBLines, sc.chunkEdits,
			trailMidStr, trailMidCount,
			trailSufStr, trailSufCount,
		)
	}
	sc.edits = savedEdits

	if !out.truncated && len(tailEdits) > 0 {
		tailPreStart, tailPreCount := lastNLinesStart(midA, len(midA)-len(tailA), diffContextLines)
		tailPreCtx := midA[tailPreStart : len(midA)-len(tailA)]
		out.appendHunks(tailALine, tailBLine, tailPreCtx, tailPreCount, tailA, tailB, tailALines, tailBLines, tailEdits, suffixCtx, suffixCtxCount)
	}
}

func (out *diffOutput) appendChunkHunks(
	aBaseLine, bBaseLine int,
	leadPreStr string, leadPreAvail int,
	leadMidStr string, leadMidAvail int,
	midA, midB string,
	aLines, bLines []lineSpan,
	edits []editSpan,
	trailMidStr string, trailMidAvail int,
	trailSufStr string, trailSufAvail int,
) {
	nA := len(aLines)
	for g := 0; g < len(edits) && !out.truncated; {
		gEnd := g
		for gEnd+1 < len(edits) && int(edits[gEnd+1].aStart-edits[gEnd].aEnd) <= 2*diffContextLines {
			gEnd++
		}
		first := edits[g]
		last := edits[gEnd]

		leadInner := min(diffContextLines, int(first.aStart))
		remLead := diffContextLines - leadInner
		leadFromMid := min(remLead, leadMidAvail)
		leadFromPre := min(remLead-leadFromMid, leadPreAvail)
		leadCtx := leadFromPre + leadFromMid + leadInner

		trailInner := min(diffContextLines, nA-int(last.aEnd))
		remTrail := diffContextLines - trailInner
		trailFromMid := min(remTrail, trailMidAvail)
		trailFromSuf := min(remTrail-trailFromMid, trailSufAvail)
		trailCtx := trailInner + trailFromMid + trailFromSuf

		oldCount := leadCtx + int(last.aEnd-first.aStart) + trailCtx
		newCount := leadCtx + int(last.bEnd-first.bStart) + trailCtx

		oldStart := aBaseLine + int(first.aStart) - leadCtx + 1
		newStart := bBaseLine + int(first.bStart) - leadCtx + 1
		if oldCount == 0 {
			oldStart--
		}
		if newCount == 0 {
			newStart--
		}

		out.appendHunkHeader(oldStart, oldCount, newStart, newCount)

		if leadFromPre > 0 {
			out.appendPrefixedLines(' ', suffixLinesOf(leadPreStr, leadPreAvail, leadFromPre))
		}
		if leadFromMid > 0 {
			out.appendPrefixedLines(' ', suffixLinesOf(leadMidStr, leadMidAvail, leadFromMid))
		}
		if leadInner > 0 {
			out.appendSpanLines(' ', midA, aLines, int(first.aStart)-leadInner, int(first.aStart))
		}

		out.appendEdits(midA, midB, aLines, bLines, edits[g:gEnd+1])

		if trailInner > 0 {
			out.appendSpanLines(' ', midA, aLines, int(last.aEnd), int(last.aEnd)+trailInner)
		}
		if trailFromMid > 0 {
			out.appendPrefixedLines(' ', prefixLinesOf(trailMidStr, trailMidAvail, trailFromMid))
		}
		if trailFromSuf > 0 {
			out.appendPrefixedLines(' ', prefixLinesOf(trailSufStr, trailSufAvail, trailFromSuf))
		}

		g = gEnd + 1
	}
}

func commonPrefixBytes(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i+256 <= n && a[i:i+256] == b[i:i+256] {
		i += 256
	}
	for i+32 <= n && a[i:i+32] == b[i:i+32] {
		i += 32
	}
	for i+8 <= n && a[i:i+8] == b[i:i+8] {
		i += 8
	}
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func commonSuffixBytes(a, b string) int {
	n := min(len(a), len(b))
	la, lb := len(a), len(b)
	s := 0
	for s+256 <= n && a[la-s-256:la-s] == b[lb-s-256:lb-s] {
		s += 256
	}
	for s+32 <= n && a[la-s-32:la-s] == b[lb-s-32:lb-s] {
		s += 32
	}
	for s+8 <= n && a[la-s-8:la-s] == b[lb-s-8:lb-s] {
		s += 8
	}
	for s < n && a[la-s-1] == b[lb-s-1] {
		s++
	}
	return s
}

// indexLines splits s into lineSpan entries and hashes each line in a single
// SWAR 8-byte-at-a-time pass. The hash depends solely on the exact bytes of
// each line (independent of offset or remaining string length).
func indexLines(s string, dst []lineSpan) []lineSpan {
	n := len(s)
	if n == 0 {
		return dst
	}
	if cap(dst) < n/32+16 {
		est := strings.Count(s, "\n") + 1
		if cap(dst) < est {
			dst = make([]lineSpan, est)
		}
	}
	dst = dst[:cap(dst)]
	k := 0

	const (
		mul1      uint64 = 0x9e3779b185ebca87
		mul2      uint64 = 0xc2b2ae3d27d4eb4f
		seed      uint64 = 0x517cc1b727220a95
		nlMask    uint64 = 0x0a0a0a0a0a0a0a0a
		ones      uint64 = 0x0101010101010101
		highBits  uint64 = 0x8080808080808080
		allOnes64 uint64 = ^uint64(0)
	)

	bs := unsafe.Slice(unsafe.StringData(s), n)
	i := 0
	lineStart := 0
	h := seed

	for i+8 <= n {
		w := binary.LittleEndian.Uint64(bs[i:])
		x := w ^ nlMask
		mask := (x - ones) &^ x & highBits
		if mask == 0 {
			h = (bits.RotateLeft64(h, 5) ^ w) * mul1
			i += 8
			continue
		}

		tz := bits.TrailingZeros64(mask) >> 3
		part := w & (allOnes64 >> (56 - tz*8))
		end := i + tz + 1
		h = (bits.RotateLeft64(h, 5) ^ part ^ uint64(end-lineStart)) * mul1
		h ^= h >> 33
		h *= mul2
		h ^= h >> 29
		if k < len(dst) {
			dst[k] = lineSpan{start: uint32(lineStart), end: uint32(end), hash: h}
		} else {
			dst = append(dst, lineSpan{start: uint32(lineStart), end: uint32(end), hash: h})
			dst = dst[:cap(dst)]
		}
		k++
		i = end
		lineStart = end
		h = seed
	}

	// Tail (< 8 bytes remaining): pack bytes in identical little-endian order so
	// lines near EOF produce the exact same hash as lines in the SWAR loop.
	if i < n {
		var part uint64
		var shift uint
		for i < n {
			b := bs[i]
			part |= uint64(b) << shift
			shift += 8
			i++
			if b == '\n' {
				h = (bits.RotateLeft64(h, 5) ^ part ^ uint64(i-lineStart)) * mul1
				h ^= h >> 33
				h *= mul2
				h ^= h >> 29
				if k < len(dst) {
					dst[k] = lineSpan{start: uint32(lineStart), end: uint32(i), hash: h}
				} else {
					dst = append(dst, lineSpan{start: uint32(lineStart), end: uint32(i), hash: h})
					dst = dst[:cap(dst)]
				}
				k++
				lineStart = i
				h = seed
				part = 0
				shift = 0
			}
		}
		if lineStart < n {
			if shift > 0 {
				h = (bits.RotateLeft64(h, 5) ^ part ^ uint64(n-lineStart)) * mul1
			} else {
				h = (bits.RotateLeft64(h, 5) ^ uint64(n-lineStart)) * mul1
			}
			h ^= h >> 33
			h *= mul2
			h ^= h >> 29
			if k < len(dst) {
				dst[k] = lineSpan{start: uint32(lineStart), end: uint32(n), hash: h}
			} else {
				dst = append(dst, lineSpan{start: uint32(lineStart), end: uint32(n), hash: h})
				dst = dst[:cap(dst)]
			}
			k++
		}
	} else if lineStart < n {
		// Reached exact EOF right after an 8-byte word with no trailing newline.
		h = (bits.RotateLeft64(h, 5) ^ uint64(n-lineStart)) * mul1
		h ^= h >> 33
		h *= mul2
		h ^= h >> 29
		if k < len(dst) {
			dst[k] = lineSpan{start: uint32(lineStart), end: uint32(n), hash: h}
		} else {
			dst = append(dst, lineSpan{start: uint32(lineStart), end: uint32(n), hash: h})
			dst = dst[:cap(dst)]
		}
		k++
	}
	return dst[:k]
}

type diffEngine struct {
	midA   string
	midB   string
	a      []lineSpan
	b      []lineSpan
	s      *diffScratch
	budget int
}

func (d *diffEngine) eq(ai, bi int) bool {
	la := d.a[ai]
	lb := d.b[bi]
	if la.hash != lb.hash || la.end-la.start != lb.end-lb.start {
		return false
	}
	return d.midA[la.start:la.end] == d.midB[lb.start:lb.end]
}

func (d *diffEngine) eqA(i, j int) bool {
	li := d.a[i]
	lj := d.a[j]
	if li.hash != lj.hash || li.end-li.start != lj.end-lj.start {
		return false
	}
	return d.midA[li.start:li.end] == d.midA[lj.start:lj.end]
}

func (d *diffEngine) eqB(i, j int) bool {
	li := d.b[i]
	lj := d.b[j]
	if li.hash != lj.hash || li.end-li.start != lj.end-lj.start {
		return false
	}
	return d.midB[li.start:li.end] == d.midB[lj.start:lj.end]
}

// zoomForward advances (curA, curB) over matching lines using a hash-only scan
// verified by a single batch byte-slice memequal (falling back to line-by-line
// comparison if a hash collision ever occurs).
func (d *diffEngine) zoomForward(curA, a1, curB, b1 int) (int, int) {
	startA, startB := curA, curB
	a, b := d.a, d.b
	for curA < a1 && curB < b1 {
		la := a[curA]
		lb := b[curB]
		if la.hash != lb.hash || la.end-la.start != lb.end-lb.start {
			break
		}
		curA++
		curB++
	}
	if curA == startA {
		return curA, curB
	}
	if d.midA[a[startA].start:a[curA-1].end] == d.midB[b[startB].start:b[curB-1].end] {
		return curA, curB
	}
	// Rare 64-bit hash collision inside the run: fall back to exact line-by-line scan.
	curA, curB = startA, startB
	for curA < a1 && curB < b1 && d.eq(curA, curB) {
		curA++
		curB++
	}
	return curA, curB
}

func (d *diffEngine) addEdit(a0, a1, b0, b1 int) {
	if a0 == a1 && b0 == b1 {
		return
	}
	edits := d.s.edits
	if n := len(edits); n > 0 && int(edits[n-1].aEnd) == a0 && int(edits[n-1].bEnd) == b0 {
		edits[n-1].aEnd = int32(a1)
		edits[n-1].bEnd = int32(b1)
		return
	}
	d.s.edits = append(edits, editSpan{
		aStart: int32(a0),
		aEnd:   int32(a1),
		bStart: int32(b0),
		bEnd:   int32(b1),
	})
}

func (d *diffEngine) diffRange(a0, a1, b0, b1, depth int) {
	// Trim common prefix and suffix on this range.
	a0, b0 = d.zoomForward(a0, a1, b0, b1)
	for a0 < a1 && b0 < b1 && d.eq(a1-1, b1-1) {
		a1--
		b1--
	}
	if a0 == a1 || b0 == b1 {
		d.addEdit(a0, a1, b0, b1)
		return
	}

	n := a1 - a0
	m := b1 - b0

	// Small gaps: run fast small-D Myers directly without hash-table overhead.
	if n+m <= 64 || min(n, m) <= 8 {
		maxD := min(diffMaxSmallD, n+m)
		if d.myersSmall(a0, a1, b0, b1, maxD) {
			return
		}
	}

	// Patience / Histogram anchoring on larger regions.
	if depth < diffMaxDepth && n+m > 64 && a1 <= maxAnchorLines && b1 <= maxAnchorLines {
		if d.tryAnchors(a0, a1, b0, b1, depth) {
			return
		}
	}

	// Try small-D Myers (handles repetitive files with modest edit distance).
	if d.budget > 0 {
		maxD := min(diffMaxSmallD, n+m)
		if d.myersSmall(a0, a1, b0, b1, maxD) {
			return
		}
	}

	// Linear-space bidirectional Myers with strict work budget.
	if d.budget > 0 && depth < diffMaxDepth {
		d.myersLinear(a0, a1, b0, b1, depth)
		return
	}

	// Bounded fallback: emit replacement block for genuinely dissimilar regions.
	d.addEdit(a0, a1, b0, b1)
}

func nextPow2(n int) int {
	if n <= 16 {
		return 16
	}
	return 1 << bits.Len(uint(n-1))
}

func (d *diffEngine) allocHT(size int) []anchorSlot {
	s := d.s
	if len(s.ht) < size {
		s.ht = make([]anchorSlot, size)
		return s.ht[:size]
	}
	ht := s.ht[:size]
	clear(ht)
	return ht
}

// tryAnchors finds Patience unique matching anchors (or a low-frequency
// Histogram anchor when no unique lines exist) and splits the range around them.
// Probing operates purely on 64-bit hashes stored inline in the 16-byte slots;
// exact string equality is verified before accepting any anchor so hash
// collisions can never corrupt the diff.
func (d *diffEngine) tryAnchors(a0, a1, b0, b1, depth int) bool {
	n := a1 - a0
	htSize := nextPow2(n + n/3)
	ht := d.allocHT(htSize)
	mask := uint64(htSize - 1)

	a := d.a
	b := d.b

	// Populate hash table with lines from a[a0:a1].
	for i := a0; i < a1; i++ {
		h := a[i].hash
		idx := h & mask
		for {
			slot := &ht[idx]
			av := slot.aVal
			if av == 0 {
				slot.hash = h
				slot.aVal = (uint32(i) << 8) | 1
				break
			}
			if slot.hash == h {
				if av&0xff < 255 {
					slot.aVal = av + 1
				}
				break
			}
			idx = (idx + 1) & mask
		}
	}

	// Probe b[b0:b1] and collect unique candidate matches in b-order.
	matches := d.s.matches[:0]
	var lowCandidates [16]int32
	lowCandCount := 0
	bestLowFreq := uint32(17)

	for j := b0; j < b1; j++ {
		h := b[j].hash
		idx := h & mask
		for {
			slot := &ht[idx]
			av := slot.aVal
			if av == 0 {
				break
			}
			if slot.hash == h {
				bv := slot.bVal
				if bv == 0 {
					slot.bVal = (uint32(j) << 8) | 1
					ac := av & 0xff
					if ac == 1 {
						matches = append(matches, anchorMatch{
							aIdx:    int32(av >> 8),
							bIdx:    int32(j),
							slotIdx: int32(idx),
						})
					} else if ac < bestLowFreq {
						bestLowFreq = ac
						lowCandidates[0] = int32(idx)
						lowCandCount = 1
					} else if ac == bestLowFreq && lowCandCount < len(lowCandidates) {
						lowCandidates[lowCandCount] = int32(idx)
						lowCandCount++
					}
				} else if bv&0xff < 255 {
					slot.bVal = bv + 1
				}
				break
			}
			idx = (idx + 1) & mask
		}
	}
	d.s.matches = matches

	// Filter to truly unique (aCount == 1 && bCount == 1) and check monotonicity.
	validCount := 0
	monotone := true
	lastA := int32(-1)
	for i := range matches {
		m := matches[i]
		if ht[m.slotIdx].bVal&0xff == 1 {
			if m.aIdx <= lastA {
				monotone = false
			}
			lastA = m.aIdx
			matches[validCount] = m
			validCount++
		}
	}
	matches = matches[:validCount]
	d.s.matches = matches

	if validCount > 0 {
		var chosen []anchorMatch
		if monotone {
			if depth == 0 {
				d.s.anchors = append(d.s.anchors[:0], matches...)
				chosen = d.s.anchors
			} else {
				chosen = make([]anchorMatch, validCount)
				copy(chosen, matches)
			}
		} else {
			chosen = d.computeLIS(matches, depth == 0)
		}

		curA, curB := a0, b0
		matchedAny := false
		for _, anc := range chosen {
			curA, curB = d.zoomForward(curA, a1, curB, b1)
			aa := int(anc.aIdx)
			bb := int(anc.bIdx)
			if aa < curA || bb < curB {
				continue
			}
			if !d.eq(aa, bb) {
				continue
			}
			matchedAny = true
			gapEndA, gapEndB := aa, bb
			for gapEndA > curA && gapEndB > curB && d.eq(gapEndA-1, gapEndB-1) {
				gapEndA--
				gapEndB--
			}
			if curA < gapEndA || curB < gapEndB {
				d.diffRange(curA, gapEndA, curB, gapEndB, depth+1)
			}
			curA = aa + 1
			curB = bb + 1
		}
		if !matchedAny {
			return false
		}
		if curA < a1 || curB < b1 {
			d.diffRange(curA, a1, curB, b1, depth+1)
		}
		return true
	}

	// Histogram fallback: no unique lines exist; pick the longest contiguous
	// match expanded around low-frequency matching lines.
	if lowCandCount > 0 {
		bestLen := 0
		bestA0, bestA1, bestB0, bestB1 := 0, 0, 0, 0
		for i := range lowCandCount {
			slot := ht[lowCandidates[i]]
			if slot.bVal&0xff > 16 {
				continue
			}
			la0 := int(slot.aVal >> 8)
			lb0 := int(slot.bVal >> 8)
			if !d.eq(la0, lb0) {
				continue
			}
			la1 := la0 + 1
			lb1 := lb0 + 1
			for la0 > a0 && lb0 > b0 && d.eq(la0-1, lb0-1) {
				la0--
				lb0--
			}
			la1, lb1 = d.zoomForward(la1, a1, lb1, b1)
			if run := la1 - la0; run > bestLen {
				bestLen = run
				bestA0, bestA1, bestB0, bestB1 = la0, la1, lb0, lb1
			}
		}
		if bestLen >= 2 {
			if a0 < bestA0 || b0 < bestB0 {
				d.diffRange(a0, bestA0, b0, bestB0, depth+1)
			}
			if bestA1 < a1 || bestB1 < b1 {
				d.diffRange(bestA1, a1, bestB1, b1, depth+1)
			}
			return true
		}
	}

	return false
}

// computeLIS computes the Longest Increasing Subsequence of matches by aIdx
// (matches are already strictly increasing in bIdx).
func (d *diffEngine) computeLIS(matches []anchorMatch, reuseScratch bool) []anchorMatch {
	k := len(matches)
	s := d.s
	tails := s.lisTails[:0]
	tailIdx := s.lisIdx[:0]
	if cap(s.lisPrev) < k {
		s.lisPrev = make([]int32, k)
	}
	prev := s.lisPrev[:k]

	for i, m := range matches {
		x := m.aIdx
		if len(tails) == 0 || x > tails[len(tails)-1] {
			if len(tails) > 0 {
				prev[i] = tailIdx[len(tails)-1]
			} else {
				prev[i] = -1
			}
			tails = append(tails, x)
			tailIdx = append(tailIdx, int32(i))
			continue
		}
		lo, hi := 0, len(tails)-1
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if tails[mid] < x {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		tails[lo] = x
		tailIdx[lo] = int32(i)
		if lo > 0 {
			prev[i] = tailIdx[lo-1]
		} else {
			prev[i] = -1
		}
	}
	s.lisTails = tails
	s.lisIdx = tailIdx

	lisLen := len(tails)
	var out []anchorMatch
	if reuseScratch {
		if cap(s.anchors) < lisLen {
			s.anchors = make([]anchorMatch, lisLen)
		}
		out = s.anchors[:lisLen]
	} else {
		out = make([]anchorMatch, lisLen)
	}
	cur := tailIdx[lisLen-1]
	for p := lisLen - 1; p >= 0; p-- {
		out[p] = matches[cur]
		cur = prev[cur]
	}
	return out
}

// myersSmall runs forward Myers O(ND) up to edit distance maxD using compact
// parity-packed trace storage. Returns true if an exact shortest edit script
// was found and emitted; false if edit distance exceeds maxD or budget.
func (d *diffEngine) myersSmall(a0, a1, b0, b1, maxD int) bool {
	n := a1 - a0
	m := b1 - b0
	if n == 0 || m == 0 {
		d.addEdit(a0, a1, b0, b1)
		return true
	}

	s := d.s
	vSize := 2*maxD + 3
	if len(s.v) < vSize {
		s.v = make([]int32, vSize)
	}
	v := s.v
	offset := maxD + 1

	traceNeed := (maxD + 1) * (maxD + 2) / 2
	if len(s.trace) < traceNeed {
		s.trace = make([]int32, traceNeed)
	}
	trace := s.trace

	// d = 0 snake.
	x := 0
	for x < n && x < m && d.eq(a0+x, b0+x) {
		x++
	}
	v[offset] = int32(x)
	trace[0] = int32(x)
	if x == n && x == m {
		return true
	}

	foundD := -1
	for step := 1; step <= maxD; step++ {
		d.budget -= step + 1
		if d.budget < 0 {
			return false
		}
		base := step * (step + 1) / 2
		for k := -step; k <= step; k += 2 {
			var curX int
			if k == -step || (k != step && v[offset+k-1] < v[offset+k+1]) {
				curX = int(v[offset+k+1])
			} else {
				curX = int(v[offset+k-1]) + 1
			}
			curY := curX - k
			for curX < n && curY < m && d.eq(a0+curX, b0+curY) {
				curX++
				curY++
			}
			v[offset+k] = int32(curX)
			trace[base+((k+step)>>1)] = int32(curX)
			if curX == n && curY == m {
				foundD = step
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}
	if foundD < 0 {
		return false
	}

	// Backtrack from (n, m) to (0, 0), coalescing contiguous edits in reverse.
	rev := s.revEdits[:0]
	cx, cy := n, m
	for step := foundD; step > 0; step-- {
		k := cx - cy
		prevBase := (step - 1) * step / 2
		var prevK int
		if k == -step || (k != step && trace[prevBase+((k-1+step-1)>>1)] < trace[prevBase+((k+1+step-1)>>1)]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := int(trace[prevBase+((prevK+step-1)>>1)])
		prevY := prevX - prevK

		var ea0, ea1, eb0, eb1 int32
		if prevK == k+1 {
			ea0, ea1 = int32(a0+prevX), int32(a0+prevX)
			eb0, eb1 = int32(b0+prevY), int32(b0+prevY+1)
		} else {
			ea0, ea1 = int32(a0+prevX), int32(a0+prevX+1)
			eb0, eb1 = int32(b0+prevY), int32(b0+prevY)
		}
		if rn := len(rev); rn > 0 && rev[rn-1].aStart == ea1 && rev[rn-1].bStart == eb1 {
			rev[rn-1].aStart = ea0
			rev[rn-1].bStart = eb0
		} else {
			rev = append(rev, editSpan{aStart: ea0, aEnd: ea1, bStart: eb0, bEnd: eb1})
		}
		cx, cy = prevX, prevY
	}
	s.revEdits = rev

	for i := len(rev) - 1; i >= 0; i-- {
		e := rev[i]
		d.addEdit(int(e.aStart), int(e.aEnd), int(e.bStart), int(e.bEnd))
	}
	return true
}

// myersLinear runs bounded linear-space bidirectional Myers (middle snake
// divide-and-conquer). Falls back to a replacement span if budget is exhausted.
func (d *diffEngine) myersLinear(a0, a1, b0, b1, depth int) {
	a0, b0 = d.zoomForward(a0, a1, b0, b1)
	for a0 < a1 && b0 < b1 && d.eq(a1-1, b1-1) {
		a1--
		b1--
	}
	if a0 == a1 || b0 == b1 {
		d.addEdit(a0, a1, b0, b1)
		return
	}
	n := a1 - a0
	m := b1 - b0
	if n+m <= 64 || min(n, m) <= 8 {
		if d.myersSmall(a0, a1, b0, b1, min(diffMaxSmallD, n+m)) {
			return
		}
	}
	if depth >= diffMaxDepth || d.budget <= 0 {
		d.addEdit(a0, a1, b0, b1)
		return
	}

	delta := n - m
	odd := (delta & 1) != 0
	maxD := min((n+m+1)/2, diffMaxLinearD)

	s := d.s
	vSize := 2*maxD + 3
	if len(s.vf) < vSize {
		s.vf = make([]int32, vSize)
	}
	if len(s.vb) < vSize {
		s.vb = make([]int32, vSize)
	}
	vf := s.vf
	vb := s.vb
	offset := maxD + 1

	vf[offset] = 0
	vb[offset] = 0

	for step := 1; step <= maxD; step++ {
		d.budget -= 2*step + 2
		if d.budget < 0 {
			d.addEdit(a0, a1, b0, b1)
			return
		}

		// Forward step.
		for k := -step; k <= step; k += 2 {
			var prevX, x int
			var isInsert bool
			if k == -step || (k != step && vf[offset+k-1] < vf[offset+k+1]) {
				prevX = int(vf[offset+k+1])
				x = prevX
				isInsert = true
			} else {
				prevX = int(vf[offset+k-1])
				x = prevX + 1
				isInsert = false
			}
			y := x - k
			for x < n && y < m && d.eq(a0+x, b0+y) {
				x++
				y++
			}
			vf[offset+k] = int32(x)

			if odd {
				c := delta - k
				if c >= -(step-1) && c <= step-1 {
					u := int(vb[offset+c])
					v := u - c
					if x <= n && y <= m && u <= n && v <= m && x+u >= n {
						var prevY int
						if isInsert {
							prevY = prevX - (k + 1)
						} else {
							prevY = prevX - (k - 1)
						}
						if prevX >= 0 && prevY >= 0 && prevX <= n && prevY <= m {
							d.myersLinear(a0, a0+prevX, b0, b0+prevY, depth+1)
							if isInsert {
								d.addEdit(a0+prevX, a0+prevX, b0+prevY, b0+prevY+1)
							} else {
								d.addEdit(a0+prevX, a0+prevX+1, b0+prevY, b0+prevY)
							}
							d.myersLinear(a0+x, a1, b0+y, b1, depth+1)
							return
						}
					}
				}
			}
		}

		// Backward step in symmetric coordinates (u = n - x, v = m - y, c = u - v).
		for c := -step; c <= step; c += 2 {
			var prevU, u int
			var isInsert bool
			if c == -step || (c != step && vb[offset+c-1] < vb[offset+c+1]) {
				prevU = int(vb[offset+c+1])
				u = prevU
				isInsert = true
			} else {
				prevU = int(vb[offset+c-1])
				u = prevU + 1
				isInsert = false
			}
			v := u - c
			for u < n && v < m && d.eq(a1-1-u, b1-1-v) {
				u++
				v++
			}
			vb[offset+c] = int32(u)

			if !odd {
				k := delta - c
				if k >= -step && k <= step {
					x := int(vf[offset+k])
					y := x - k
					if x <= n && y <= m && u <= n && v <= m && x+u >= n {
						var prevV int
						if isInsert {
							prevV = prevU - (c + 1)
						} else {
							prevV = prevU - (c - 1)
						}
						xStart, yStart := n-u, m-v
						xEnd, yEnd := n-prevU, m-prevV
						if prevU >= 0 && prevV >= 0 && prevU <= n && prevV <= m {
							d.myersLinear(a0, a0+xStart, b0, b0+yStart, depth+1)
							if isInsert {
								d.addEdit(a0+xEnd, a0+xEnd, b0+yEnd-1, b0+yEnd)
							} else {
								d.addEdit(a0+xEnd-1, a0+xEnd, b0+yEnd, b0+yEnd)
							}
							d.myersLinear(a0+xEnd, a1, b0+yEnd, b1, depth+1)
							return
						}
					}
				}
			}
		}
	}

	d.addEdit(a0, a1, b0, b1)
}

// shiftEdits slides pure insertions and deletions forward to cleaner structural
// boundaries (blank lines or closing braces) and merges any adjacent edits that
// meet after sliding.
func (d *diffEngine) shiftEdits() {
	edits := d.s.edits
	if len(edits) == 0 {
		return
	}
	nA := int32(len(d.a))
	nB := int32(len(d.b))

	for i := range edits {
		e := &edits[i]
		limitA := nA
		limitB := nB
		if i+1 < len(edits) {
			limitA = edits[i+1].aStart
			limitB = edits[i+1].bStart
		}
		if e.aStart == e.aEnd && e.bStart < e.bEnd {
			origA, origB0, origB1 := e.aStart, e.bStart, e.bEnd
			bestA, bestB0, bestB1 := origA, origB0, origB1
			bestScore := d.boundaryScoreB(int(origB1 - 1))
			curA, curB0, curB1 := origA, origB0, origB1
			for curA < limitA && curB1 < limitB && d.eqB(int(curB0), int(curB1)) {
				curA++
				curB0++
				curB1++
				score := d.boundaryScoreB(int(curB1 - 1))
				if score >= bestScore {
					bestScore = score
					bestA, bestB0, bestB1 = curA, curB0, curB1
				}
			}
			e.aStart, e.aEnd = bestA, bestA
			e.bStart, e.bEnd = bestB0, bestB1
		} else if e.bStart == e.bEnd && e.aStart < e.aEnd {
			origA0, origA1, origB := e.aStart, e.aEnd, e.bStart
			bestA0, bestA1, bestB := origA0, origA1, origB
			bestScore := d.boundaryScoreA(int(origA1 - 1))
			curA0, curA1, curB := origA0, origA1, origB
			for curA1 < limitA && curB < limitB && d.eqA(int(curA0), int(curA1)) {
				curA0++
				curA1++
				curB++
				score := d.boundaryScoreA(int(curA1 - 1))
				if score >= bestScore {
					bestScore = score
					bestA0, bestA1, bestB = curA0, curA1, curB
				}
			}
			e.aStart, e.aEnd = bestA0, bestA1
			e.bStart, e.bEnd = bestB, bestB
		}
	}

	w := 0
	for i := range edits {
		if w > 0 && edits[w-1].aEnd == edits[i].aStart && edits[w-1].bEnd == edits[i].bStart {
			edits[w-1].aEnd = edits[i].aEnd
			edits[w-1].bEnd = edits[i].bEnd
		} else {
			edits[w] = edits[i]
			w++
		}
	}
	d.s.edits = edits[:w]
}

func (d *diffEngine) boundaryScoreA(idx int) int {
	sp := d.a[idx]
	return lineBoundaryScore(d.midA[sp.start:sp.end])
}

func (d *diffEngine) boundaryScoreB(idx int) int {
	sp := d.b[idx]
	return lineBoundaryScore(d.midB[sp.start:sp.end])
}

func lineBoundaryScore(line string) int {
	if line == "\n" || line == "\r\n" {
		return 2
	}
	if len(line) >= 2 && (line[0] == '}' || line[0] == ')' || line[0] == ']') {
		return 1
	}
	return 0
}

// bytesToString converts an exclusively owned byte slice to a string with zero
// allocation, matching strings.Builder.String().
func bytesToString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// diffOutput owns its byte slice. Once a write would exceed the budget, keep
// the exact prefix and stop emitting. Filling the budget exactly is allowed.
type diffOutput struct {
	buf       []byte
	limit     int
	truncated bool
}

// start writes the file headers with Go %q quoting and unquoted /dev/null.
func (out *diffOutput) start(estimate int, name string, had, has bool) {
	buf := make([]byte, 0, min(estimate, out.limit))
	buf = append(buf, "--- "...)
	if !had {
		buf = append(buf, "/dev/null"...)
	} else {
		buf = appendQuotedPrefixed(buf, "a/", name)
	}
	buf = append(buf, "\n+++ "...)
	if !has {
		buf = append(buf, "/dev/null"...)
	} else {
		buf = appendQuotedPrefixed(buf, "b/", name)
	}
	out.finishHeader(append(buf, '\n'))
}

// Headers use strconv's append functions. A long quoted filename can exceed
// the remaining budget on its own, so detach the retained prefix in that case.
func (out *diffOutput) finishHeader(buf []byte) {
	if len(buf) > out.limit {
		out.truncated = true
		buf = slices.Clone(buf[:out.limit])
	}
	out.buf = buf
}

func appendQuotedPrefixed(dst []byte, prefix, name string) []byte {
	dst = append(dst, '"')
	dst = append(dst, prefix...)
	start := len(dst)
	dst = strconv.AppendQuote(dst, name)
	copy(dst[start:], dst[start+1:])
	return dst[:len(dst)-1]
}

func (out *diffOutput) appendHunkHeader(oldStart, oldCount, newStart, newCount int) {
	if out.truncated {
		return
	}
	buf := append(out.buf, "@@ -"...)
	buf = strconv.AppendInt(buf, int64(oldStart), 10)
	buf = append(buf, ',')
	buf = strconv.AppendInt(buf, int64(oldCount), 10)
	buf = append(buf, " +"...)
	buf = strconv.AppendInt(buf, int64(newStart), 10)
	buf = append(buf, ',')
	buf = strconv.AppendInt(buf, int64(newCount), 10)
	out.finishHeader(append(buf, " @@\n"...))
}

func (out *diffOutput) appendText(text string) {
	if remaining := out.limit - len(out.buf); len(text) > remaining {
		text = text[:remaining]
		out.truncated = true
	}
	out.buf = append(out.buf, text...)
}

func (out *diffOutput) appendLine(prefix byte, line string) {
	if len(out.buf) == out.limit {
		out.truncated = true
		return
	}
	out.buf = append(out.buf, prefix)
	out.appendText(line)
	if len(line) == 0 || line[len(line)-1] != '\n' {
		out.appendText("\n\\ No newline at end of file\n")
	}
}

func (out *diffOutput) appendPrefixedLines(prefix byte, text string) {
	if out.truncated {
		return
	}
	for line := range strings.Lines(text) {
		out.appendLine(prefix, line)
		if out.truncated {
			return
		}
	}
}

func (out *diffOutput) appendSpanLines(prefix byte, text string, spans []lineSpan, start, end int) {
	for i := start; i < end && !out.truncated; i++ {
		sp := spans[i]
		out.appendLine(prefix, text[sp.start:sp.end])
	}
}

func (out *diffOutput) appendEdits(midA, midB string, aLines, bLines []lineSpan, edits []editSpan) {
	for i, e := range edits {
		if out.truncated {
			return
		}
		if i > 0 {
			out.appendSpanLines(' ', midA, aLines, int(edits[i-1].aEnd), int(e.aStart))
		}
		out.appendSpanLines('-', midA, aLines, int(e.aStart), int(e.aEnd))
		out.appendSpanLines('+', midB, bLines, int(e.bStart), int(e.bEnd))
	}
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	c := strings.Count(s, "\n")
	if s[len(s)-1] != '\n' {
		c++
	}
	return c
}

func (out *diffOutput) unifiedDiffSingleSide(name, before, after string, had, has bool) {
	var body string
	var prefix byte
	var oldStart, oldCount, newStart, newCount int

	if before == "" {
		body = after
		prefix = '+'
		newCount = countLines(after)
		oldStart, oldCount = 0, 0
		newStart = 1
	} else {
		body = before
		prefix = '-'
		oldCount = countLines(before)
		oldStart = 1
		newStart, newCount = 0, 0
	}

	est := len(name)*2 + 80 + len(body) + max(oldCount, newCount) + 32
	out.start(est, name, had, has)
	out.appendHunkHeader(oldStart, oldCount, newStart, newCount)
	out.appendPrefixedLines(prefix, body)
}

func (out *diffOutput) emitSingleMiddleEdit(
	name string, had, has bool,
	prefixLines int,
	prefixCtx string, prefixCtxCount int,
	midA, midB string,
	suffixCtx string, suffixCtxCount int,
) {
	oldMidCount := countLines(midA)
	newMidCount := countLines(midB)

	oldCount := prefixCtxCount + oldMidCount + suffixCtxCount
	newCount := prefixCtxCount + newMidCount + suffixCtxCount
	oldStart := prefixLines - prefixCtxCount + 1
	newStart := prefixLines - prefixCtxCount + 1
	if oldCount == 0 {
		oldStart--
	}
	if newCount == 0 {
		newStart--
	}

	est := len(name)*2 + 128 + len(prefixCtx) + len(midA) + len(midB) + len(suffixCtx) + oldCount + newCount + 64
	out.start(est, name, had, has)
	out.appendHunkHeader(oldStart, oldCount, newStart, newCount)
	out.appendPrefixedLines(' ', prefixCtx)
	if len(midA) > 0 {
		out.appendPrefixedLines('-', midA)
	}
	if len(midB) > 0 {
		out.appendPrefixedLines('+', midB)
	}
	out.appendPrefixedLines(' ', suffixCtx)
}

// suffixLinesOf returns the last want lines of prefixCtx (which has total lines
// and ends with '\n').
func suffixLinesOf(prefixCtx string, total, want int) string {
	if want <= 0 {
		return ""
	}
	if want >= total {
		return prefixCtx
	}
	pos := len(prefixCtx)
	for range want {
		prev := strings.LastIndexByte(prefixCtx[:pos-1], '\n')
		pos = prev + 1
	}
	return prefixCtx[pos:]
}

// prefixLinesOf returns the first want lines of suffixCtx (which has total lines).
func prefixLinesOf(suffixCtx string, total, want int) string {
	if want <= 0 {
		return ""
	}
	if want >= total {
		return suffixCtx
	}
	pos := 0
	for range want {
		nl := strings.IndexByte(suffixCtx[pos:], '\n')
		if nl < 0 {
			return suffixCtx
		}
		pos += nl + 1
	}
	return suffixCtx[:pos]
}

func estimateHunksBytes(
	prefixCtx string, prefixCtxCount int,
	midA, midB string,
	aLines, bLines []lineSpan,
	edits []editSpan,
	suffixCtx string, suffixCtxCount int,
) int {
	est := 0
	nA := len(aLines)
	for g := 0; g < len(edits); {
		gEnd := g
		for gEnd+1 < len(edits) && int(edits[gEnd+1].aStart-edits[gEnd].aEnd) <= 2*diffContextLines {
			gEnd++
		}
		first := edits[g]
		last := edits[gEnd]

		leadMid := min(diffContextLines, int(first.aStart))
		leadPre := min(diffContextLines-leadMid, prefixCtxCount)
		trailMid := min(diffContextLines, nA-int(last.aEnd))
		trailSuf := min(diffContextLines-trailMid, suffixCtxCount)

		est += 24 // @@ header
		if leadPre > 0 {
			est += len(prefixCtx) + leadPre
		}
		if leadMid > 0 {
			est += int(aLines[first.aStart-1].end-aLines[int(first.aStart)-leadMid].start) + leadMid
		}
		for i := g; i <= gEnd; i++ {
			e := edits[i]
			if i > g {
				prevEnd := int(edits[i-1].aEnd)
				curStart := int(e.aStart)
				if curStart > prevEnd {
					est += int(aLines[curStart-1].end-aLines[prevEnd].start) + (curStart - prevEnd)
				}
			}
			if e.aEnd > e.aStart {
				est += int(aLines[e.aEnd-1].end-aLines[e.aStart].start) + int(e.aEnd-e.aStart)
			}
			if e.bEnd > e.bStart {
				est += int(bLines[e.bEnd-1].end-bLines[e.bStart].start) + int(e.bEnd-e.bStart)
			}
		}
		if trailMid > 0 {
			est += int(aLines[int(last.aEnd)+trailMid-1].end-aLines[last.aEnd].start) + trailMid
		}
		if trailSuf > 0 {
			est += len(suffixCtx) + trailSuf
		}
		g = gEnd + 1
	}
	if len(midA) > 0 && midA[len(midA)-1] != '\n' {
		est += 32
	}
	if len(midB) > 0 && midB[len(midB)-1] != '\n' {
		est += 32
	}
	if len(suffixCtx) > 0 && suffixCtx[len(suffixCtx)-1] != '\n' {
		est += 32
	}
	return est
}

func (out *diffOutput) appendHunks(
	aBaseLine, bBaseLine int,
	prefixCtx string, prefixCtxCount int,
	midA, midB string,
	aLines, bLines []lineSpan,
	edits []editSpan,
	suffixCtx string, suffixCtxCount int,
) {
	nA := len(aLines)
	for g := 0; g < len(edits) && !out.truncated; {
		gEnd := g
		for gEnd+1 < len(edits) && int(edits[gEnd+1].aStart-edits[gEnd].aEnd) <= 2*diffContextLines {
			gEnd++
		}
		first := edits[g]
		last := edits[gEnd]

		leadMid := min(diffContextLines, int(first.aStart))
		leadPre := min(diffContextLines-leadMid, prefixCtxCount)
		leadCtx := leadPre + leadMid

		trailMid := min(diffContextLines, nA-int(last.aEnd))
		trailSuf := min(diffContextLines-trailMid, suffixCtxCount)
		trailCtx := trailMid + trailSuf

		oldCount := leadCtx + int(last.aEnd-first.aStart) + trailCtx
		newCount := leadCtx + int(last.bEnd-first.bStart) + trailCtx

		oldStart := aBaseLine + int(first.aStart) - leadCtx + 1
		newStart := bBaseLine + int(first.bStart) - leadCtx + 1
		if oldCount == 0 {
			oldStart--
		}
		if newCount == 0 {
			newStart--
		}

		out.appendHunkHeader(oldStart, oldCount, newStart, newCount)

		if leadPre > 0 {
			out.appendPrefixedLines(' ', suffixLinesOf(prefixCtx, prefixCtxCount, leadPre))
		}
		if leadMid > 0 {
			out.appendSpanLines(' ', midA, aLines, int(first.aStart)-leadMid, int(first.aStart))
		}

		out.appendEdits(midA, midB, aLines, bLines, edits[g:gEnd+1])

		if trailMid > 0 {
			out.appendSpanLines(' ', midA, aLines, int(last.aEnd), int(last.aEnd)+trailMid)
		}
		if trailSuf > 0 {
			out.appendPrefixedLines(' ', prefixLinesOf(suffixCtx, suffixCtxCount, trailSuf))
		}

		g = gEnd + 1
	}
}
