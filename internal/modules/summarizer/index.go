package summarizer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultSearchLimit  = 10
	defaultExcerptRunes = 240
)

// IndexEntry is a sanitized, searchable descriptor stored inside an immutable
// IndexPage and used for both prompt index selection and full-text search.
type IndexEntry struct {
	SegmentID     string      `json:"segment_id"`
	Kind          SegmentKind `json:"kind"`
	Title         string      `json:"title"`
	StartOrdinal  int         `json:"start_ordinal"`
	EndOrdinal    int         `json:"end_ordinal"`
	Terms         []string    `json:"terms,omitempty"`
	OperationRefs []string    `json:"operation_refs,omitempty"`
	TokenCount    int64       `json:"token_count"`
	ByteSize      int64       `json:"byte_size"`
	HasImages     bool        `json:"has_images,omitempty"`
	Digest        string      `json:"digest"`
	CreatedAt     time.Time   `json:"created_at"`
}

// IndexEntryFromSegment derives a sanitized IndexEntry from an immutable Segment.
func IndexEntryFromSegment(seg Segment) IndexEntry {
	return IndexEntry{
		SegmentID:     seg.ID,
		Kind:          seg.Kind,
		Title:         SanitizeSegmentText(seg.Title),
		StartOrdinal:  seg.StartOrdinal,
		EndOrdinal:    seg.EndOrdinal,
		Terms:         slices.Clone(seg.Terms),
		OperationRefs: slices.Clone(seg.OperationRefs),
		TokenCount:    seg.TokenCount,
		ByteSize:      seg.ByteSize,
		HasImages:     seg.HasImages,
		Digest:        seg.Digest,
		CreatedAt:     seg.CreatedAt,
	}
}

// IndexPage is an immutable page of sanitized IndexEntry descriptors for a
// ContextScope and revision.
type IndexPage struct {
	ID         string       `json:"id"`
	ScopeKey   string       `json:"scope_key"`
	PageNumber int          `json:"page_number"`
	Revision   uint64       `json:"revision"`
	Entries    []IndexEntry `json:"entries"`
	Digest     string       `json:"digest"`
	CreatedAt  time.Time    `json:"created_at"`
}

// ComputeIndexPageDigest computes the canonical SHA-256 digest of entries.
func ComputeIndexPageDigest(entries []IndexEntry) string {
	raw, _ := json.Marshal(entries)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// BuildIndexPage creates a deterministic, digest-verified immutable IndexPage.
func BuildIndexPage(scopeKey string, pageNumber int, revision uint64, entries []IndexEntry, createdAt time.Time) IndexPage {
	cloned := make([]IndexEntry, len(entries))
	for i, e := range entries {
		e.Title = SanitizeSegmentText(e.Title)
		e.Terms = slices.Clone(e.Terms)
		e.OperationRefs = slices.Clone(e.OperationRefs)
		cloned[i] = e
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	digest := ComputeIndexPageDigest(cloned)
	idSum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d:%s", scopeKey, pageNumber, revision, digest)))
	return IndexPage{
		ID:         fmt.Sprintf("idx_%d_%x", pageNumber, idSum[:6]),
		ScopeKey:   scopeKey,
		PageNumber: pageNumber,
		Revision:   revision,
		Entries:    cloned,
		Digest:     digest,
		CreatedAt:  createdAt,
	}
}

// VerifyDigest reports whether p.Digest matches the canonical digest of p.Entries.
func (p IndexPage) VerifyDigest() bool {
	return p.Digest != "" && p.Digest == ComputeIndexPageDigest(p.Entries)
}

// PromptIndexSelection holds the budgeted subset of index entries chosen for
// Layer 3c in the prompt along with counts for omitted segments.
type PromptIndexSelection struct {
	Entries      []IndexEntry `json:"entries"`
	TotalCount   int          `json:"total_count"`
	OmittedCount int          `json:"omitted_count"`
	Tokens       int64        `json:"tokens"`
}

// FormatPromptIndexLine renders a concise Layer 3c line for an IndexEntry.
func FormatPromptIndexLine(entry IndexEntry) string {
	endInclusive := max(entry.StartOrdinal, entry.EndOrdinal-1)
	return fmt.Sprintf("- %s · %s (msgs %d..%d)", entry.SegmentID, SanitizeSegmentText(entry.Title), entry.StartOrdinal, endInclusive)
}

// FormatOmittedNotice returns the human/model-readable count of omitted archive segments.
func FormatOmittedNotice(omitted int) string {
	if omitted <= 0 {
		return ""
	}
	return fmt.Sprintf("Outros %d segmentos disponíveis para consulta", omitted)
}

// SelectPromptIndex selects entries most relevant to queryTerms plus the most
// recent entries within maxEntries and maxTokens, reporting TotalCount and
// OmittedCount so the prompt can advertise remaining archived segments.
func SelectPromptIndex(entries []IndexEntry, queryTerms []string, maxEntries int, maxTokens int64, counter Counter) PromptIndexSelection {
	total := len(entries)
	if total == 0 {
		return PromptIndexSelection{}
	}
	if counter == nil {
		counter = NewLocalCounter("", DefaultBudgetPolicy())
	}
	if maxEntries <= 0 {
		maxEntries = total
	}

	normalizedQuery := normalizeQueryTerms(queryTerms)

	type scoredEntry struct {
		idx       int
		entry     IndexEntry
		relevance int
		lineCost  int64
	}
	scored := make([]scoredEntry, total)
	for i, e := range entries {
		rel := scoreEntryTerms(e, normalizedQuery)
		scored[i] = scoredEntry{
			idx:       i,
			entry:     e,
			relevance: rel,
			lineCost:  counter.CountText(FormatPromptIndexLine(e)),
		}
	}

	// Order candidates: relevant entries first (by score desc, then recency desc),
	// followed by most recent entries (by EndOrdinal desc, CreatedAt desc, idx desc).
	sort.SliceStable(scored, func(i, j int) bool {
		a, b := scored[i], scored[j]
		if a.relevance != b.relevance {
			return a.relevance > b.relevance
		}
		if a.entry.EndOrdinal != b.entry.EndOrdinal {
			return a.entry.EndOrdinal > b.entry.EndOrdinal
		}
		if !a.entry.CreatedAt.Equal(b.entry.CreatedAt) {
			return a.entry.CreatedAt.After(b.entry.CreatedAt)
		}
		return a.idx > b.idx
	})

	selected := make([]IndexEntry, 0, min(maxEntries, total))
	var usedTokens int64
	for _, cand := range scored {
		if len(selected) >= maxEntries {
			break
		}
		if maxTokens > 0 && usedTokens+cand.lineCost > maxTokens {
			continue
		}
		selected = append(selected, cand.entry)
		usedTokens += cand.lineCost
	}

	return PromptIndexSelection{
		Entries:      selected,
		TotalCount:   total,
		OmittedCount: total - len(selected),
		Tokens:       usedTokens,
	}
}

// SearchResult describes a single matched or listed segment from SearchIndexEntries.
type SearchResult struct {
	SegmentID     string      `json:"segment_id"`
	Kind          SegmentKind `json:"kind"`
	Title         string      `json:"title"`
	StartOrdinal  int         `json:"start_ordinal"`
	EndOrdinal    int         `json:"end_ordinal"`
	Excerpt       string      `json:"excerpt"`
	Score         int         `json:"score"`
	HasImages     bool        `json:"has_images,omitempty"`
	OperationRefs []string    `json:"operation_refs,omitempty"`
}

// SearchResponse holds paginated search or index listing results.
type SearchResponse struct {
	Results    []SearchResult `json:"results"`
	TotalCount int            `json:"total_count"`
	Offset     int            `json:"offset"`
	Limit      int            `json:"limit"`
	HasMore    bool           `json:"has_more"`
}

// SearchIndexEntries searches authorized index entries (and their full
// sanitized payloads via payloadLoader when provided) supporting quoted phrase
// matching, multi-term matching, empty-query paginated listing, match excerpt
// extraction (including at the end of long segments), and credential redaction.
func SearchIndexEntries(
	entries []IndexEntry,
	payloadLoader func(segID string) (string, error),
	query string,
	offset, limit int,
) (SearchResponse, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}

	trimmedQuery := strings.TrimSpace(query)
	if trimmedQuery == "" {
		ordered := slices.Clone(entries)
		sort.SliceStable(ordered, func(i, j int) bool {
			if ordered[i].EndOrdinal != ordered[j].EndOrdinal {
				return ordered[i].EndOrdinal > ordered[j].EndOrdinal
			}
			if !ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
				return ordered[i].CreatedAt.After(ordered[j].CreatedAt)
			}
			return ordered[i].SegmentID > ordered[j].SegmentID
		})
		total := len(ordered)
		if offset >= total {
			return SearchResponse{
				Results:    []SearchResult{},
				TotalCount: total,
				Offset:     offset,
				Limit:      limit,
				HasMore:    false,
			}, nil
		}
		end := min(total, offset+limit)
		page := ordered[offset:end]
		results := make([]SearchResult, len(page))
		for i, e := range page {
			title := SanitizeSegmentText(e.Title)
			results[i] = SearchResult{
				SegmentID:     e.SegmentID,
				Kind:          e.Kind,
				Title:         title,
				StartOrdinal:  e.StartOrdinal,
				EndOrdinal:    e.EndOrdinal,
				Excerpt:       title,
				HasImages:     e.HasImages,
				OperationRefs: slices.Clone(e.OperationRefs),
			}
		}
		return SearchResponse{
			Results:    results,
			TotalCount: total,
			Offset:     offset,
			Limit:      limit,
			HasMore:    end < total,
		}, nil
	}

	phrases, terms := parseSearchQuery(trimmedQuery)
	if len(phrases) == 0 && len(terms) == 0 {
		return SearchIndexEntries(entries, payloadLoader, "", offset, limit)
	}

	type matchedItem struct {
		result    SearchResult
		createdAt time.Time
	}
	matches := make([]matchedItem, 0)

	for _, e := range entries {
		metaScore := scoreMetadataMatch(e, phrases, terms)
		var (
			payload      string
			payloadScore int
			excerpt      string
		)
		if payloadLoader != nil {
			loaded, err := payloadLoader(e.SegmentID)
			if err != nil {
				return SearchResponse{}, err
			}
			payload = SanitizeSegmentText(loaded)
			payloadScore, excerpt = matchPayload(payload, phrases, terms)
		} else if metaScore > 0 {
			excerpt = SanitizeSegmentText(e.Title)
		}

		// Require all phrases and all terms to match across payload or metadata.
		if payloadLoader != nil {
			if payloadScore == 0 && !metadataMatchesAll(e, phrases, terms) {
				continue
			}
		} else if !metadataMatchesAll(e, phrases, terms) {
			continue
		}

		totalScore := metaScore + payloadScore
		if totalScore <= 0 {
			continue
		}
		if excerpt == "" {
			excerpt = SanitizeSegmentText(e.Title)
		}
		matches = append(matches, matchedItem{
			result: SearchResult{
				SegmentID:     e.SegmentID,
				Kind:          e.Kind,
				Title:         SanitizeSegmentText(e.Title),
				StartOrdinal:  e.StartOrdinal,
				EndOrdinal:    e.EndOrdinal,
				Excerpt:       excerpt,
				Score:         totalScore,
				HasImages:     e.HasImages,
				OperationRefs: slices.Clone(e.OperationRefs),
			},
			createdAt: e.CreatedAt,
		})
	}

	sort.SliceStable(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		if a.result.Score != b.result.Score {
			return a.result.Score > b.result.Score
		}
		if a.result.EndOrdinal != b.result.EndOrdinal {
			return a.result.EndOrdinal > b.result.EndOrdinal
		}
		return a.createdAt.After(b.createdAt)
	})

	total := len(matches)
	if offset >= total {
		return SearchResponse{
			Results:    []SearchResult{},
			TotalCount: total,
			Offset:     offset,
			Limit:      limit,
			HasMore:    false,
		}, nil
	}
	end := min(total, offset+limit)
	out := make([]SearchResult, end-offset)
	for i := offset; i < end; i++ {
		out[i-offset] = matches[i].result
	}
	return SearchResponse{
		Results:    out,
		TotalCount: total,
		Offset:     offset,
		Limit:      limit,
		HasMore:    end < total,
	}, nil
}

func normalizeQueryTerms(terms []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(terms))
	for _, raw := range terms {
		for _, tok := range tokenizeAll(raw) {
			if _, ok := seen[tok]; ok {
				continue
			}
			seen[tok] = struct{}{}
			out = append(out, tok)
		}
	}
	return out
}

func scoreEntryTerms(entry IndexEntry, queryTerms []string) int {
	if len(queryTerms) == 0 {
		return 0
	}
	titleLower := strings.ToLower(entry.Title)
	idLower := strings.ToLower(entry.SegmentID)
	termSet := make(map[string]struct{}, len(entry.Terms))
	for _, t := range entry.Terms {
		termSet[strings.ToLower(t)] = struct{}{}
	}
	score := 0
	for _, qt := range queryTerms {
		if idLower == qt {
			score += 10
			continue
		}
		if strings.Contains(titleLower, qt) {
			score += 4
		}
		if _, ok := termSet[qt]; ok {
			score += 2
		}
		for _, op := range entry.OperationRefs {
			if strings.EqualFold(op, qt) {
				score += 5
				break
			}
		}
	}
	return score
}

func parseSearchQuery(query string) (phrases []string, terms []string) {
	var (
		inQuote bool
		buf     strings.Builder
	)
	flush := func(asPhrase bool) {
		val := strings.TrimSpace(buf.String())
		buf.Reset()
		if val == "" {
			return
		}
		lower := strings.ToLower(val)
		if asPhrase {
			phrases = appendUniqueString(phrases, lower)
			return
		}
		for _, f := range strings.Fields(lower) {
			cleaned := strings.Trim(f, `"'`)
			if cleaned != "" {
				terms = appendUniqueString(terms, cleaned)
			}
		}
	}
	for _, r := range query {
		if r == '"' {
			if inQuote {
				flush(true)
				inQuote = false
			} else {
				flush(false)
				inQuote = true
			}
			continue
		}
		buf.WriteRune(r)
	}
	flush(false)
	return phrases, terms
}

func scoreMetadataMatch(entry IndexEntry, phrases, terms []string) int {
	titleLower := strings.ToLower(entry.Title)
	idLower := strings.ToLower(entry.SegmentID)
	joinedTerms := strings.ToLower(strings.Join(entry.Terms, " "))
	joinedOps := strings.ToLower(strings.Join(entry.OperationRefs, " "))
	score := 0
	for _, p := range phrases {
		if strings.Contains(titleLower, p) {
			score += 12
		}
		if strings.Contains(joinedTerms, p) {
			score += 6
		}
	}
	for _, t := range terms {
		if idLower == t {
			score += 15
			continue
		}
		if strings.Contains(titleLower, t) {
			score += 5
		}
		if strings.Contains(joinedOps, t) {
			score += 6
		}
		for _, et := range entry.Terms {
			etLower := strings.ToLower(et)
			if etLower == t {
				score += 4
				break
			}
			if strings.Contains(etLower, t) {
				score += 2
				break
			}
		}
	}
	return score
}

func metadataMatchesAll(entry IndexEntry, phrases, terms []string) bool {
	haystack := strings.ToLower(strings.Join([]string{
		entry.SegmentID,
		entry.Title,
		strings.Join(entry.Terms, " "),
		strings.Join(entry.OperationRefs, " "),
	}, "\n"))
	for _, p := range phrases {
		if !strings.Contains(haystack, p) {
			return false
		}
	}
	for _, t := range terms {
		if !strings.Contains(haystack, t) {
			return false
		}
	}
	return true
}

func matchPayload(payload string, phrases, terms []string) (int, string) {
	if payload == "" {
		return 0, ""
	}
	lower, spans := caseFoldWithOffsets(payload)
	score := 0
	bestStart := -1
	bestEnd := -1

	for _, p := range phrases {
		foldedP := strings.ToLower(p)
		idx := strings.Index(lower, foldedP)
		if idx < 0 {
			return 0, ""
		}
		score += 15
		if bestStart < 0 {
			bestStart, bestEnd = mapFoldedSpan(spans, idx, idx+len(foldedP), len(payload))
		}
	}
	for _, t := range terms {
		foldedT := strings.ToLower(t)
		idx := strings.Index(lower, foldedT)
		if idx < 0 {
			return 0, ""
		}
		score += 5
		if bestStart < 0 {
			bestStart, bestEnd = mapFoldedSpan(spans, idx, idx+len(foldedT), len(payload))
		}
	}
	if score == 0 || bestStart < 0 {
		return 0, ""
	}
	return score, extractExcerpt(payload, bestStart, max(1, bestEnd-bestStart), defaultExcerptRunes)
}

type foldedSpan struct {
	foldedEnd int
	origStart int
	origEnd   int
}

func caseFoldWithOffsets(s string) (string, []foldedSpan) {
	var b strings.Builder
	b.Grow(len(s))
	spans := make([]foldedSpan, 0, len(s))
	origPos := 0
	for _, r := range s {
		origEnd := origPos + utf8.RuneLen(r)
		fl := strings.ToLower(string(r))
		b.WriteString(fl)
		spans = append(spans, foldedSpan{
			foldedEnd: b.Len(),
			origStart: origPos,
			origEnd:   origEnd,
		})
		origPos = origEnd
	}
	return b.String(), spans
}

func mapFoldedSpan(spans []foldedSpan, start, end, origLen int) (int, int) {
	if len(spans) == 0 {
		return 0, origLen
	}
	lo, hi := 0, len(spans)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if spans[mid].foldedEnd <= start {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= len(spans) {
		return origLen, origLen
	}
	origStart := spans[lo].origStart
	origEnd := spans[lo].origEnd
	for i := lo; i < len(spans); i++ {
		origEnd = spans[i].origEnd
		if spans[i].foldedEnd >= end {
			break
		}
	}
	return origStart, origEnd
}

// extractExcerpt extracts a UTF-8 safe snippet centered around byteOffset in
// text, correctly handling matches near the very beginning, middle, or END of
// arbitrarily long payloads.
func extractExcerpt(text string, byteOffset, matchBytes, maxRunes int) string {
	if text == "" {
		return ""
	}
	if byteOffset < 0 {
		byteOffset = 0
	}
	if byteOffset > len(text) {
		byteOffset = len(text)
	}
	if maxRunes <= 0 {
		maxRunes = defaultExcerptRunes
	}

	// Convert byte offset to rune index safely.
	matchRuneStart := utf8.RuneCountInString(text[:byteOffset])
	matchRuneLen := max(1, utf8.RuneCountInString(text[byteOffset:min(len(text), byteOffset+matchBytes)]))
	runes := []rune(text)
	totalRunes := len(runes)
	if totalRunes <= maxRunes {
		return strings.TrimSpace(collapseExcerptWhitespace(text))
	}

	contextBefore := max(0, (maxRunes-matchRuneLen)/2)
	start := max(0, matchRuneStart-contextBefore)
	end := min(totalRunes, start+maxRunes)
	if end-start < maxRunes {
		start = max(0, end-maxRunes)
	}

	snippet := strings.TrimSpace(collapseExcerptWhitespace(string(runes[start:end])))
	if start > 0 {
		snippet = "..." + snippet
	}
	if end < totalRunes {
		snippet += "..."
	}
	return snippet
}

func collapseExcerptWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
