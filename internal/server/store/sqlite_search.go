package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultSearchLimit          = 20
	maxSearchLimit              = 50
	defaultSearchHitsPerSession = 3
	maxSearchHitsPerSession     = 10
	defaultMaxFTSCandidates     = 1000
	defaultMaxLikePerTable      = 500
	defaultMaxOutputScanRows    = 500
	defaultMaxOutputScanBytes   = 32 * 1024 * 1024 // 32 MiB
	defaultMaxOutputHits        = 200
	defaultOutputScanBatchSize  = 50
	defaultOutputScanTimeout    = 1500 * time.Millisecond
	defaultSnippetMaxRunes      = 160
	defaultSnippetLeadRunes     = 45
)

const combinedCommandSQLExpr = `CASE
	WHEN c.final_command != '' AND c.final_command != c.original_command
	THEN c.original_command || char(10) || c.final_command
	ELSE COALESCE(NULLIF(c.final_command, ''), c.original_command)
END`

// EscapeLikePattern escapes \, %, and _ in term and wraps it for SQL LIKE ... ESCAPE '\'.
func EscapeLikePattern(term string) string {
	var b strings.Builder
	b.Grow(len(term) + 4)
	b.WriteByte('%')
	for i := 0; i < len(term); i++ {
		ch := term[i]
		if ch == '\\' || ch == '%' || ch == '_' {
			b.WriteByte('\\')
		}
		b.WriteByte(ch)
	}
	b.WriteByte('%')
	return b.String()
}

// QuoteFTS5Phrase quotes term as a literal FTS5 phrase, disabling all FTS5 query operators.
func QuoteFTS5Phrase(term string) string {
	escaped := strings.ReplaceAll(term, `"`, `""`)
	return `"` + escaped + `"`
}

// ParseSearchTerms splits raw by whitespace and deduplicates case-insensitively while
// preserving first-seen order.
func ParseSearchTerms(raw string) []string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		key := strings.ToLower(f)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, f)
	}
	return out
}

func dedupeNonEmptyStrings(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func containsAllTermsFold(text string, terms []string) bool {
	if len(terms) == 0 {
		return false
	}
	lowerText := strings.ToLower(text)
	for _, term := range terms {
		if term == "" {
			continue
		}
		if !strings.Contains(lowerText, strings.ToLower(term)) {
			return false
		}
	}
	return true
}

// ClassifyCommandFieldMatch determines whether a command_executions record matches all
// search terms and identifies which command field matched ("original", "final", or "both")
// together with the preferred display text for snippet extraction. Both FTS5 and <3-char
// LIKE fallback paths share this helper to guarantee identical semantics.
func ClassifyCommandFieldMatch(orig, final string, terms []string) (matched bool, field string, displayText string) {
	origTrim := orig
	finalTrim := final

	if finalTrim != "" && origTrim != "" && finalTrim != origTrim {
		origMatch := containsAllTermsFold(origTrim, terms)
		finalMatch := containsAllTermsFold(finalTrim, terms)
		switch {
		case origMatch && finalMatch:
			return true, "both", finalTrim
		case finalMatch:
			return true, "final", finalTrim
		case origMatch:
			return true, "original", origTrim
		default:
			combined := origTrim + "\n" + finalTrim
			if containsAllTermsFold(combined, terms) {
				return true, "both", combined
			}
			return false, "", ""
		}
	}

	if finalTrim != "" {
		if containsAllTermsFold(finalTrim, terms) {
			return true, "final", finalTrim
		}
		return false, "", ""
	}
	if origTrim != "" {
		if containsAllTermsFold(origTrim, terms) {
			return true, "original", origTrim
		}
	}
	return false, "", ""
}

// BuildSnippetSegments normalizes whitespace, locates the first match window of at most
// maxRunes Unicode code points, and splits it into plain-text / matched segments so callers
// never rely on raw HTML or cross-encoding byte/UTF-16 offsets.
func BuildSnippetSegments(raw string, terms []string, maxRunes int) (string, []SnippetSegment) {
	if maxRunes <= 0 {
		maxRunes = defaultSnippetMaxRunes
	}
	normalized := collapseWhitespace(raw)
	if normalized == "" {
		return "", []SnippetSegment{}
	}

	runes := []rune(normalized)
	lowerRunes := make([]rune, len(runes))
	for i, r := range runes {
		lowerRunes[i] = unicode.ToLower(r)
	}

	lowerTerms := make([][]rune, 0, len(terms))
	for _, t := range terms {
		trimmed := collapseWhitespace(t)
		if trimmed == "" {
			continue
		}
		tr := []rune(trimmed)
		lt := make([]rune, len(tr))
		for i, r := range tr {
			lt[i] = unicode.ToLower(r)
		}
		lowerTerms = append(lowerTerms, lt)
	}

	type span struct{ start, end int }
	var spans []span
	for _, lt := range lowerTerms {
		tLen := len(lt)
		if tLen == 0 || tLen > len(lowerRunes) {
			continue
		}
		for i := 0; i <= len(lowerRunes)-tLen; i++ {
			ok := true
			for j := 0; j < tLen; j++ {
				if lowerRunes[i+j] != lt[j] {
					ok = false
					break
				}
			}
			if ok {
				spans = append(spans, span{start: i, end: i + tLen})
				i += tLen - 1
			}
		}
	}

	merged := make([]span, 0, len(spans))
	if len(spans) > 0 {
		sort.Slice(spans, func(i, j int) bool {
			if spans[i].start != spans[j].start {
				return spans[i].start < spans[j].start
			}
			return spans[i].end > spans[j].end
		})
		curr := spans[0]
		for _, sp := range spans[1:] {
			if sp.start <= curr.end {
				if sp.end > curr.end {
					curr.end = sp.end
				}
			} else {
				merged = append(merged, curr)
				curr = sp
			}
		}
		merged = append(merged, curr)
	}

	winStart := 0
	winEnd := len(runes)
	if len(runes) > maxRunes {
		firstStart := 0
		if len(merged) > 0 {
			firstStart = merged[0].start
		}
		winStart = firstStart - defaultSnippetLeadRunes
		if winStart < 0 {
			winStart = 0
		}
		winEnd = winStart + maxRunes
		if winEnd > len(runes) {
			winEnd = len(runes)
			winStart = winEnd - maxRunes
			if winStart < 0 {
				winStart = 0
			}
		}
	}

	prefixEllipsis := winStart > 0
	suffixEllipsis := winEnd < len(runes)

	segments := make([]SnippetSegment, 0, 8)
	appendSeg := func(text string, match bool) {
		if text == "" {
			return
		}
		if len(segments) > 0 && segments[len(segments)-1].Match == match {
			segments[len(segments)-1].Text += text
			return
		}
		segments = append(segments, SnippetSegment{Text: text, Match: match})
	}

	if prefixEllipsis {
		appendSeg("…", false)
	}

	cursor := winStart
	for _, sp := range merged {
		if sp.end <= winStart {
			continue
		}
		if sp.start >= winEnd {
			break
		}
		s := sp.start
		if s < cursor {
			s = cursor
		}
		e := sp.end
		if e > winEnd {
			e = winEnd
		}
		if s > cursor {
			appendSeg(string(runes[cursor:s]), false)
		}
		if e > s {
			appendSeg(string(runes[s:e]), true)
			cursor = e
		}
	}
	if cursor < winEnd {
		appendSeg(string(runes[cursor:winEnd]), false)
	}
	if suffixEllipsis {
		appendSeg("…", false)
	}

	var plain strings.Builder
	for _, seg := range segments {
		plain.WriteString(seg.Text)
	}
	return plain.String(), segments
}

func collapseWhitespace(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true // trim leading whitespace
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	out := b.String()
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out = out[:len(out)-1]
	}
	return out
}

// fallbackStripANSI strips common ANSI CSI/OSC escape sequences and non-printable control
// bytes when the caller does not inject ai.StripANSI.
func fallbackStripANSI(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		ch := s[i]
		if ch == 0x1b {
			i++
			if i >= len(s) {
				break
			}
			switch s[i] {
			case '[': // CSI
				i++
				for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
					i++
				}
				if i < len(s) {
					i++
				}
			case ']': // OSC
				i++
				for i < len(s) {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			default:
				i++
			}
			continue
		}
		if ch == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				b.WriteByte('\n')
				i += 2
			} else {
				i++
			}
			continue
		}
		if ch == '\n' || ch == '\t' || (ch >= 0x20 && ch < 0x7f) {
			b.WriteByte(ch)
			i++
			continue
		}
		if ch < 0x20 || ch == 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

type searchCandidate struct {
	hit              SessionSearchHit
	sessionTitle     string
	sessionUpdatedAt time.Time
	rawText          string // non-empty only for deferred hot-text snippet generation; empty for output hits (trimmed in-place)
	entityKey        string
}

func computeFieldWeight(mt SearchMatchType) float64 {
	switch mt {
	case SearchMatchTitle:
		return 10.0
	case SearchMatchUser:
		return 4.0
	case SearchMatchCommand:
		return 3.0
	case SearchMatchAssistant:
		return 2.5
	case SearchMatchOutput:
		return 1.5
	default:
		return 1.0
	}
}

func computeHitScore(mt SearchMatchType, rawText, normalizedQuery string, bm25Val float64, hasBM25 bool, hitTime, now time.Time) float64 {
	score := computeFieldWeight(mt)
	if hasBM25 {
		neg := -bm25Val
		if neg < 0 {
			neg = 0
		}
		score += 2.0 * (1.0 - 1.0/(1.0+neg))
	}
	if mt == SearchMatchTitle && normalizedQuery != "" {
		lt := strings.ToLower(strings.TrimSpace(rawText))
		lq := strings.ToLower(normalizedQuery)
		if lt == lq {
			score += 3.0
		} else if strings.HasPrefix(lt, lq) {
			score += 1.5
		}
	}
	ageDays := now.Sub(hitTime).Hours() / 24.0
	if ageDays < 0 {
		ageDays = 0
	}
	score += 1.0 / (1.0 + ageDays/30.0)
	return math.Round(score*100) / 100
}

func (r *sqliteSessionRepo) Search(ctx context.Context, filter SessionSearchFilter) (*SessionSearchPage, error) {
	trimmedQuery := strings.TrimSpace(filter.Query)
	terms := filter.Terms
	if len(terms) == 0 {
		terms = ParseSearchTerms(trimmedQuery)
	}
	if len(terms) == 0 {
		return nil, fmt.Errorf("search sessions: empty query: %w", ErrInvalidInput)
	}

	sortMode := filter.Sort
	if sortMode == "" {
		sortMode = SearchSortRelevance
	}
	if !sortMode.IsValid() {
		return nil, fmt.Errorf("search sessions: invalid sort %q: %w", sortMode, ErrInvalidInput)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	hitsPerSession := filter.HitsPerSession
	if hitsPerSession <= 0 {
		hitsPerSession = defaultSearchHitsPerSession
	}
	if hitsPerSession > maxSearchHitsPerSession {
		hitsPerSession = maxSearchHitsPerSession
	}
	now := filter.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	maxFTS := filter.MaxFTSCandidates
	if maxFTS <= 0 {
		maxFTS = defaultMaxFTSCandidates
	}
	maxLike := filter.MaxLikePerTable
	if maxLike <= 0 {
		maxLike = defaultMaxLikePerTable
	}

	var ftsTerms, likeTerms []string
	for _, t := range terms {
		if utf8.RuneCountInString(t) >= 3 {
			ftsTerms = append(ftsTerms, t)
		} else {
			likeTerms = append(likeTerms, t)
		}
	}

	var (
		candidates       []searchCandidate
		candidatesCapped bool
	)

	// Path 1: Hot text (title / user / assistant / optional command)
	if len(ftsTerms) > 0 {
		hot, capped, err := r.searchHotTextFTS(ctx, filter, trimmedQuery, terms, ftsTerms, likeTerms, sortMode, maxFTS, now)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, hot...)
		if capped {
			candidatesCapped = true
		}
	} else {
		hot, capped, err := r.searchHotTextLikeFallback(ctx, filter, trimmedQuery, terms, maxLike, now)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, hot...)
		if capped {
			candidatesCapped = true
		}
	}

	// Path 2: Opt-in command_executions.output_text bounded batched scan (snippets trimmed in-place)
	var (
		outputScanTruncated   bool
		outputScanLimitReason string
	)
	if filter.IncludeOutput {
		outHits, truncated, reason, err := r.searchCommandOutputBatched(ctx, filter, terms, now)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, outHits...)
		outputScanTruncated = truncated
		outputScanLimitReason = reason
	}

	// Aggregate by session_id
	type groupBuilder struct {
		sessionID        string
		sessionTitle     string
		sessionUpdatedAt time.Time
		candidates       []searchCandidate
		maxScore         float64
		groupScore       float64
	}
	bySession := make(map[string]*groupBuilder)
	for _, cand := range candidates {
		sid := cand.hit.SessionID
		gb, ok := bySession[sid]
		if !ok {
			gb = &groupBuilder{
				sessionID:        sid,
				sessionTitle:     cand.sessionTitle,
				sessionUpdatedAt: cand.sessionUpdatedAt,
				maxScore:         cand.hit.Score,
			}
			bySession[sid] = gb
		} else if cand.hit.Score > gb.maxScore {
			gb.maxScore = cand.hit.Score
		}
		gb.candidates = append(gb.candidates, cand)
	}

	groups := make([]*groupBuilder, 0, len(bySession))
	totalHits := 0
	for _, gb := range bySession {
		totalHits += len(gb.candidates)
		gb.groupScore = math.Round((gb.maxScore+0.35*math.Log1p(float64(len(gb.candidates)-1)))*100) / 100
		groups = append(groups, gb)
	}

	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if sortMode == SearchSortUpdatedAt {
			if !a.sessionUpdatedAt.Equal(b.sessionUpdatedAt) {
				return a.sessionUpdatedAt.After(b.sessionUpdatedAt)
			}
			if a.groupScore != b.groupScore {
				return a.groupScore > b.groupScore
			}
			return a.sessionID < b.sessionID
		}
		if a.groupScore != b.groupScore {
			return a.groupScore > b.groupScore
		}
		if !a.sessionUpdatedAt.Equal(b.sessionUpdatedAt) {
			return a.sessionUpdatedAt.After(b.sessionUpdatedAt)
		}
		return a.sessionID < b.sessionID
	})

	totalSessions := len(groups)
	if offset > totalSessions {
		offset = totalSessions
	}
	end := offset + limit
	if end > totalSessions {
		end = totalSessions
	}
	pageGroups := groups[offset:end]
	hasMore := end < totalSessions

	items := make([]SessionSearchGroup, 0, len(pageGroups))
	for _, gb := range pageGroups {
		sort.Slice(gb.candidates, func(i, j int) bool {
			a, b := gb.candidates[i], gb.candidates[j]
			if a.hit.Score != b.hit.Score {
				return a.hit.Score > b.hit.Score
			}
			if !a.hit.CreatedAt.Equal(b.hit.CreatedAt) {
				return a.hit.CreatedAt.After(b.hit.CreatedAt)
			}
			return a.entityKey < b.entityKey
		})

		topN := minInt(hitsPerSession, len(gb.candidates))
		matches := make([]SessionSearchHit, 0, topN)
		for i := 0; i < topN; i++ {
			cand := gb.candidates[i]
			// Hot-text hits defer snippet extraction until final page selection;
			// output hits already have Snippet & SnippetSegments populated in-place.
			if cand.hit.MatchType != SearchMatchOutput && cand.hit.Snippet == "" {
				snippet, segs := BuildSnippetSegments(cand.rawText, terms, defaultSnippetMaxRunes)
				cand.hit.Snippet = snippet
				cand.hit.SnippetSegments = segs
			}
			matches = append(matches, cand.hit)
		}

		items = append(items, SessionSearchGroup{
			SessionID:        gb.sessionID,
			SessionTitle:     gb.sessionTitle,
			SessionUpdatedAt: gb.sessionUpdatedAt,
			MatchCount:       len(gb.candidates),
			BestScore:        gb.groupScore,
			Matches:          matches,
		})
	}

	return &SessionSearchPage{
		Query:                 trimmedQuery,
		Terms:                 terms,
		Sort:                  sortMode,
		IncludeCommands:       filter.IncludeCommands,
		IncludeOutput:         filter.IncludeOutput,
		Items:                 items,
		TotalSessions:         totalSessions,
		TotalHits:             totalHits,
		Limit:                 limit,
		Offset:                offset,
		HasMore:               hasMore,
		CandidatesCapped:      candidatesCapped,
		OutputScanTruncated:   outputScanTruncated,
		OutputScanLimitReason: outputScanLimitReason,
	}, nil
}

func (r *sqliteSessionRepo) searchHotTextFTS(
	ctx context.Context,
	filter SessionSearchFilter,
	normalizedQuery string,
	allTerms []string,
	ftsTerms []string,
	likeTerms []string,
	sortMode SearchSortMode,
	maxFTS int,
	now time.Time,
) ([]searchCandidate, bool, error) {
	quoted := make([]string, len(ftsTerms))
	for i, t := range ftsTerms {
		quoted[i] = QuoteFTS5Phrase(t)
	}
	matchExpr := strings.Join(quoted, " ")

	entityTypes := []string{"'title'", "'user'", "'assistant'"}
	if filter.IncludeCommands {
		entityTypes = append(entityTypes, "'command'")
	}

	var (
		clauses []string
		args    []any
	)
	clauses = append(clauses, `search_documents_fts MATCH ?`)
	args = append(args, matchExpr)
	clauses = append(clauses, `d.entity_type IN (`+strings.Join(entityTypes, ",")+`)`)

	for _, lt := range likeTerms {
		clauses = append(clauses, `f.body LIKE ? ESCAPE '\'`)
		args = append(args, EscapeLikePattern(lt))
	}
	if sid := strings.TrimSpace(filter.SessionID); sid != "" {
		clauses = append(clauses, `d.session_id = ?`)
		args = append(args, sid)
	}
	if filter.OnlyCompleteNodeHistory {
		clauses = append(clauses, `s.node_history_complete = 1`)
	}
	if nid := strings.TrimSpace(filter.NodeID); nid != "" {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM session_nodes sn WHERE sn.session_id = s.id AND sn.node_id = ?)`)
		args = append(args, nid)
		clauses = append(clauses, `(d.entity_type != 'command' OR d.node_id = ?)`)
		args = append(args, nid)
	}
	if filter.From != nil {
		clauses = append(clauses, `s.updated_at >= ?`)
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		clauses = append(clauses, `s.updated_at <= ?`)
		args = append(args, filter.To.UTC().UnixMilli())
	}

	// Explicit ORDER BY before LIMIT 1001 so high-frequency terms never truncate newest hits by rowid.
	effectiveDocTime := `CASE WHEN d.entity_type = 'title' THEN s.updated_at ELSE d.created_at END`
	orderBy := `bm25(search_documents_fts) ASC, ` + effectiveDocTime + ` DESC`
	if sortMode == SearchSortUpdatedAt {
		orderBy = `s.updated_at DESC, ` + effectiveDocTime + ` DESC`
	}

	cmdJoin := ""
	cmdCols := `'' AS orig_cmd, '' AS final_cmd`
	if filter.IncludeCommands {
		cmdJoin = ` LEFT JOIN command_executions c ON d.entity_type = 'command' AND c.id = d.entity_id`
		cmdCols = `COALESCE(c.original_command, '') AS orig_cmd, COALESCE(c.final_command, '') AS final_cmd`
	}

	querySQL := `SELECT
		d.entity_type, d.entity_id, d.session_id, d.node_id, d.created_at,
		f.body, bm25(search_documents_fts) AS rank_score,
		s.title, s.updated_at, ` + cmdCols + `
		FROM search_documents_fts f
		JOIN search_documents d ON d.doc_id = f.rowid
		JOIN sessions s ON s.id = d.session_id` + cmdJoin + `
		WHERE ` + strings.Join(clauses, " AND ") + `
		ORDER BY ` + orderBy + `
		LIMIT ?`
	args = append(args, maxFTS+1)

	rows, err := r.store.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, false, fmt.Errorf("search sessions fts: %w", err)
	}
	defer rows.Close()

	var (
		out    []searchCandidate
		capped bool
	)
	for rows.Next() {
		if len(out) >= maxFTS {
			capped = true
			break
		}
		var (
			entityType   string
			entityID     string
			sessionID    string
			nodeID       string
			docCreatedMS int64
			body         string
			rankScore    float64
			sessionTitle string
			sessUpdMS    int64
			origCmd      string
			finalCmd     string
		)
		if scanErr := rows.Scan(
			&entityType, &entityID, &sessionID, &nodeID, &docCreatedMS,
			&body, &rankScore, &sessionTitle, &sessUpdMS, &origCmd, &finalCmd,
		); scanErr != nil {
			return nil, false, fmt.Errorf("scan fts search hit: %w", scanErr)
		}

		mt := SearchMatchType(entityType)
		sessUpdatedAt := time.UnixMilli(sessUpdMS).UTC()
		hitTime := time.UnixMilli(docCreatedMS).UTC()
		if mt == SearchMatchTitle {
			// Title hit timestamp & recency always follow joined sessions.updated_at.
			hitTime = sessUpdatedAt
		}

		cand := searchCandidate{
			sessionTitle:     sessionTitle,
			sessionUpdatedAt: sessUpdatedAt,
			rawText:          body,
			entityKey:        entityType + ":" + entityID,
			hit: SessionSearchHit{
				MatchType: mt,
				SessionID: sessionID,
				NodeID:    nodeID,
				CreatedAt: hitTime,
			},
		}

		switch mt {
		case SearchMatchTitle:
			cand.rawText = sessionTitle
		case SearchMatchUser, SearchMatchAssistant:
			mid := entityID
			cand.hit.MessageID = &mid
		case SearchMatchCommand:
			eid := entityID
			cand.hit.ExecutionID = &eid
			ok, field, displayText := ClassifyCommandFieldMatch(origCmd, finalCmd, allTerms)
			if !ok {
				continue
			}
			cand.hit.CommandField = field
			cand.rawText = displayText
		}

		cand.hit.Score = computeHitScore(mt, cand.rawText, normalizedQuery, rankScore, true, hitTime, now)
		out = append(out, cand)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate fts search hits: %w", err)
	}
	return out, capped, nil
}

func (r *sqliteSessionRepo) searchHotTextLikeFallback(
	ctx context.Context,
	filter SessionSearchFilter,
	normalizedQuery string,
	terms []string,
	maxPerTable int,
	now time.Time,
) ([]searchCandidate, bool, error) {
	var (
		out    []searchCandidate
		capped bool
	)

	appendSessionFilters := func(clauses *[]string, args *[]any) {
		if sid := strings.TrimSpace(filter.SessionID); sid != "" {
			*clauses = append(*clauses, `s.id = ?`)
			*args = append(*args, sid)
		}
		if filter.OnlyCompleteNodeHistory {
			*clauses = append(*clauses, `s.node_history_complete = 1`)
		}
		if nid := strings.TrimSpace(filter.NodeID); nid != "" {
			*clauses = append(*clauses, `EXISTS (SELECT 1 FROM session_nodes sn WHERE sn.session_id = s.id AND sn.node_id = ?)`)
			*args = append(*args, nid)
		}
		if filter.From != nil {
			*clauses = append(*clauses, `s.updated_at >= ?`)
			*args = append(*args, filter.From.UTC().UnixMilli())
		}
		if filter.To != nil {
			*clauses = append(*clauses, `s.updated_at <= ?`)
			*args = append(*args, filter.To.UTC().UnixMilli())
		}
	}

	// 1. Sessions title
	{
		var clauses []string
		var args []any
		for _, t := range terms {
			clauses = append(clauses, `s.title LIKE ? ESCAPE '\'`)
			args = append(args, EscapeLikePattern(t))
		}
		appendSessionFilters(&clauses, &args)
		args = append(args, maxPerTable+1)

		rows, err := r.store.db.QueryContext(
			ctx,
			`SELECT s.id, s.title, s.updated_at
			FROM sessions s
			WHERE `+strings.Join(clauses, " AND ")+`
			ORDER BY s.updated_at DESC, s.id ASC
			LIMIT ?`,
			args...,
		)
		if err != nil {
			return nil, false, fmt.Errorf("search session titles like: %w", err)
		}
		count := 0
		for rows.Next() {
			if count >= maxPerTable {
				capped = true
				break
			}
			var sid, title string
			var updMS int64
			if scanErr := rows.Scan(&sid, &title, &updMS); scanErr != nil {
				_ = rows.Close()
				return nil, false, fmt.Errorf("scan session title like hit: %w", scanErr)
			}
			count++
			updAt := time.UnixMilli(updMS).UTC()
			out = append(out, searchCandidate{
				sessionTitle:     title,
				sessionUpdatedAt: updAt,
				rawText:          title,
				entityKey:        "title:" + sid,
				hit: SessionSearchHit{
					MatchType: SearchMatchTitle,
					SessionID: sid,
					CreatedAt: updAt,
					Score:     computeHitScore(SearchMatchTitle, title, normalizedQuery, 0, false, updAt, now),
				},
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, false, fmt.Errorf("iterate session title like hits: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, false, fmt.Errorf("close session title like rows: %w", err)
		}
	}

	// 2. Messages (user / assistant only, non-empty content)
	{
		clauses := []string{`m.role IN ('user', 'assistant')`, `TRIM(m.content) != ''`}
		var args []any
		for _, t := range terms {
			clauses = append(clauses, `m.content LIKE ? ESCAPE '\'`)
			args = append(args, EscapeLikePattern(t))
		}
		appendSessionFilters(&clauses, &args)
		args = append(args, maxPerTable+1)

		rows, err := r.store.db.QueryContext(
			ctx,
			`SELECT m.id, m.session_id, m.role, m.content, m.created_at, s.title, s.updated_at
			FROM messages m
			JOIN sessions s ON s.id = m.session_id
			WHERE `+strings.Join(clauses, " AND ")+`
			ORDER BY m.created_at DESC, m.id DESC
			LIMIT ?`,
			args...,
		)
		if err != nil {
			return nil, false, fmt.Errorf("search messages like: %w", err)
		}
		count := 0
		for rows.Next() {
			if count >= maxPerTable {
				capped = true
				break
			}
			var mid, sid, role, content, title string
			var createdMS, updMS int64
			if scanErr := rows.Scan(&mid, &sid, &role, &content, &createdMS, &title, &updMS); scanErr != nil {
				_ = rows.Close()
				return nil, false, fmt.Errorf("scan message like hit: %w", scanErr)
			}
			count++
			mt := SearchMatchType(role)
			createdAt := time.UnixMilli(createdMS).UTC()
			updAt := time.UnixMilli(updMS).UTC()
			midCopy := mid
			out = append(out, searchCandidate{
				sessionTitle:     title,
				sessionUpdatedAt: updAt,
				rawText:          content,
				entityKey:        role + ":" + mid,
				hit: SessionSearchHit{
					MatchType: mt,
					SessionID: sid,
					MessageID: &midCopy,
					CreatedAt: createdAt,
					Score:     computeHitScore(mt, content, normalizedQuery, 0, false, createdAt, now),
				},
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, false, fmt.Errorf("iterate message like hits: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, false, fmt.Errorf("close message like rows: %w", err)
		}
	}

	// 3. Optional commands (same combined SQL expression + ClassifyCommandFieldMatch as FTS5 path)
	if filter.IncludeCommands {
		var clauses []string
		var args []any
		for _, t := range terms {
			clauses = append(clauses, `(`+combinedCommandSQLExpr+`) LIKE ? ESCAPE '\'`)
			args = append(args, EscapeLikePattern(t))
		}
		if nid := strings.TrimSpace(filter.NodeID); nid != "" {
			clauses = append(clauses, `c.node_id = ?`)
			args = append(args, nid)
		}
		appendSessionFilters(&clauses, &args)
		args = append(args, maxPerTable+1)

		rows, err := r.store.db.QueryContext(
			ctx,
			`SELECT c.id, c.session_id, c.node_id, c.original_command, c.final_command, c.created_at, s.title, s.updated_at
			FROM command_executions c
			JOIN sessions s ON s.id = c.session_id
			WHERE `+strings.Join(clauses, " AND ")+`
			ORDER BY c.created_at DESC, c.id DESC
			LIMIT ?`,
			args...,
		)
		if err != nil {
			return nil, false, fmt.Errorf("search commands like: %w", err)
		}
		count := 0
		for rows.Next() {
			if count >= maxPerTable {
				capped = true
				break
			}
			var eid, sid, nid, origCmd, finalCmd, title string
			var createdMS, updMS int64
			if scanErr := rows.Scan(&eid, &sid, &nid, &origCmd, &finalCmd, &createdMS, &title, &updMS); scanErr != nil {
				_ = rows.Close()
				return nil, false, fmt.Errorf("scan command like hit: %w", scanErr)
			}
			ok, field, displayText := ClassifyCommandFieldMatch(origCmd, finalCmd, terms)
			if !ok {
				continue
			}
			count++
			createdAt := time.UnixMilli(createdMS).UTC()
			updAt := time.UnixMilli(updMS).UTC()
			eidCopy := eid
			out = append(out, searchCandidate{
				sessionTitle:     title,
				sessionUpdatedAt: updAt,
				rawText:          displayText,
				entityKey:        "command:" + eid,
				hit: SessionSearchHit{
					MatchType:    SearchMatchCommand,
					CommandField: field,
					SessionID:    sid,
					ExecutionID:  &eidCopy,
					NodeID:       nid,
					CreatedAt:    createdAt,
					Score:        computeHitScore(SearchMatchCommand, displayText, normalizedQuery, 0, false, createdAt, now),
				},
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, false, fmt.Errorf("iterate command like hits: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, false, fmt.Errorf("close command like rows: %w", err)
		}
	}

	return out, capped, nil
}

func (r *sqliteSessionRepo) searchCommandOutputBatched(
	ctx context.Context,
	filter SessionSearchFilter,
	terms []string,
	now time.Time,
) ([]searchCandidate, bool, string, error) {
	maxRows := filter.MaxOutputScanRows
	if maxRows <= 0 {
		maxRows = defaultMaxOutputScanRows
	}
	maxBytes := filter.MaxOutputScanBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxOutputScanBytes
	}
	maxHits := filter.MaxOutputHits
	if maxHits <= 0 {
		maxHits = defaultMaxOutputHits
	}
	timeout := filter.OutputScanTimeout
	if timeout <= 0 {
		timeout = defaultOutputScanTimeout
	}
	sanitize := filter.SanitizeOutput
	if sanitize == nil {
		sanitize = fallbackStripANSI
	}

	outCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Build reusable SQL match predicate for output_text
	likeParts := make([]string, len(terms))
	likeArgs := make([]any, len(terms))
	for i, t := range terms {
		likeParts[i] = `c.output_text LIKE ? ESCAPE '\'`
		likeArgs[i] = EscapeLikePattern(t)
	}
	matchPred := strings.Join(likeParts, " AND ")

	var (
		baseClauses = []string{`c.output_text != ''`}
		baseArgs    []any
	)
	if sid := strings.TrimSpace(filter.SessionID); sid != "" {
		baseClauses = append(baseClauses, `c.session_id = ?`)
		baseArgs = append(baseArgs, sid)
	}
	if filter.OnlyCompleteNodeHistory {
		baseClauses = append(baseClauses, `s.node_history_complete = 1`)
	}
	if nid := strings.TrimSpace(filter.NodeID); nid != "" {
		baseClauses = append(baseClauses, `c.node_id = ?`)
		baseArgs = append(baseArgs, nid)
		baseClauses = append(baseClauses, `EXISTS (SELECT 1 FROM session_nodes sn WHERE sn.session_id = s.id AND sn.node_id = ?)`)
		baseArgs = append(baseArgs, nid)
	}
	if filter.From != nil {
		baseClauses = append(baseClauses, `s.updated_at >= ?`)
		baseArgs = append(baseArgs, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		baseClauses = append(baseClauses, `s.updated_at <= ?`)
		baseArgs = append(baseArgs, filter.To.UTC().UnixMilli())
	}

	var (
		results       []searchCandidate
		scannedRows   int
		scannedBytes  int64
		hasCursor     bool
		cursorCreated int64
		cursorID      string
		truncated     bool
		limitReason   string
	)

	for {
		if ctx.Err() != nil {
			return nil, false, "", fmt.Errorf("search command outputs canceled: %w", ctx.Err())
		}
		if outCtx.Err() != nil {
			truncated = true
			limitReason = "timeout"
			break
		}

		clauses := append([]string(nil), baseClauses...)
		whereArgs := append([]any(nil), baseArgs...)
		if hasCursor {
			clauses = append(clauses, `(c.created_at < ? OR (c.created_at = ? AND c.id < ?))`)
			whereArgs = append(whereArgs, cursorCreated, cursorCreated, cursorID)
		}

		batchLimit := defaultOutputScanBatchSize
		// Fetch 1 extra row to know whether more rows remain if we hit row/byte/hit cap inside this batch.
		args := make([]any, 0, len(likeArgs)*2+len(whereArgs)+1)
		args = append(args, likeArgs...)
		args = append(args, likeArgs...)
		args = append(args, whereArgs...)
		args = append(args, batchLimit+1)

		querySQL := `SELECT
			c.id, c.session_id, c.node_id, c.created_at,
			s.title, s.updated_at,
			LENGTH(CAST(c.output_text AS BLOB)) AS byte_len,
			CASE WHEN (` + matchPred + `) THEN 1 ELSE 0 END AS matched,
			CASE WHEN (` + matchPred + `) THEN c.output_text ELSE '' END AS matched_output
			FROM command_executions c
			JOIN sessions s ON s.id = c.session_id
			WHERE ` + strings.Join(clauses, " AND ") + `
			ORDER BY c.created_at DESC, c.id DESC
			LIMIT ?`

		rows, err := r.store.db.QueryContext(outCtx, querySQL, args...)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, "", fmt.Errorf("search command outputs canceled: %w", ctx.Err())
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(outCtx.Err(), context.DeadlineExceeded) {
				truncated = true
				limitReason = "timeout"
				break
			}
			return nil, false, "", fmt.Errorf("search command outputs: %w", err)
		}

		batchProcessed := 0
		moreInDB := false
		stoppedReason := ""

		for rows.Next() {
			if batchProcessed >= batchLimit {
				moreInDB = true
				break
			}
			var (
				eid           string
				sid           string
				nid           string
				createdMS     int64
				sessionTitle  string
				sessUpdMS     int64
				byteLen       int64
				matched       int
				matchedOutput string
			)
			if scanErr := rows.Scan(
				&eid, &sid, &nid, &createdMS,
				&sessionTitle, &sessUpdMS,
				&byteLen, &matched, &matchedOutput,
			); scanErr != nil {
				_ = rows.Close()
				return nil, false, "", fmt.Errorf("scan command output hit: %w", scanErr)
			}

			batchProcessed++
			hasCursor = true
			cursorCreated = createdMS
			cursorID = eid
			scannedRows++
			scannedBytes += byteLen

			if matched != 0 && matchedOutput != "" {
				// Strip ANSI and build rune-safe snippet immediately in-place, then discard
				// raw/clean output_text so large 1 MiB payloads never accumulate in memory.
				clean := sanitize(matchedOutput)
				matchedOutput = ""
				if containsAllTermsFold(clean, terms) {
					snippet, segs := BuildSnippetSegments(clean, terms, defaultSnippetMaxRunes)
					clean = ""
					createdAt := time.UnixMilli(createdMS).UTC()
					updAt := time.UnixMilli(sessUpdMS).UTC()
					eidCopy := eid
					results = append(results, searchCandidate{
						sessionTitle:     sessionTitle,
						sessionUpdatedAt: updAt,
						entityKey:        "output:" + eid,
						hit: SessionSearchHit{
							MatchType:       SearchMatchOutput,
							SessionID:       sid,
							ExecutionID:     &eidCopy,
							NodeID:          nid,
							Snippet:         snippet,
							SnippetSegments: segs,
							CreatedAt:       createdAt,
							Score:           computeHitScore(SearchMatchOutput, snippet, "", 0, false, createdAt, now),
						},
					})
				}
			}

			if len(results) >= maxHits {
				stoppedReason = "row_limit"
				if rows.Next() {
					moreInDB = true
				}
				break
			}
			if scannedRows >= maxRows {
				stoppedReason = "row_limit"
				if rows.Next() {
					moreInDB = true
				}
				break
			}
			if scannedBytes >= maxBytes {
				stoppedReason = "byte_limit"
				if rows.Next() {
					moreInDB = true
				}
				break
			}
		}

		rowsErr := rows.Err()
		_ = rows.Close() // Always close per batch to yield the pooled connection promptly.

		if rowsErr != nil {
			if ctx.Err() != nil {
				return nil, false, "", fmt.Errorf("search command outputs canceled: %w", ctx.Err())
			}
			if errors.Is(rowsErr, context.DeadlineExceeded) || errors.Is(outCtx.Err(), context.DeadlineExceeded) {
				truncated = true
				limitReason = "timeout"
				break
			}
			return nil, false, "", fmt.Errorf("iterate command output batch: %w", rowsErr)
		}

		if stoppedReason != "" {
			if moreInDB {
				truncated = true
				limitReason = stoppedReason
			}
			break
		}
		if !moreInDB || batchProcessed == 0 {
			break
		}
	}

	return results, truncated, limitReason, nil
}
