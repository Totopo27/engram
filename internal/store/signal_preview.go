package store

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultPreviewMaxRunes matches Engram's 300-rune preview cap (#864 NOT_PLANNED).
	DefaultPreviewMaxRunes = 300
)

type previewSectionKind uint8

const (
	prevSecNone previewSectionKind = iota
	prevSecWhat
	prevSecWhy
	prevSecWhere
	prevSecLearned
	prevSecGoal
	prevSecAccomplished
	prevSecDiscoveries
	prevSecNextSteps
	prevSecOther
)

// BuildSignalPreview produces a deterministic, UTF-8-safe preview bounded strictly
// to maxRunes runes. For Engram's structured formats (What/Why/Where/Learned and
// Goal/.../Next Steps), it prioritizes the highest-signal fields instead of blindly
// truncating the prefix. Short or unstructured content fails open safely.
func BuildSignalPreview(content string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if !utf8.ValidString(content) {
		content = strings.ToValidUTF8(content, "\uFFFD")
	}

	cleaned := stripPrivatePreviewDefense(content)
	if strings.TrimSpace(cleaned) == "" {
		return ""
	}
	if utf8.RuneCountInString(cleaned) <= maxRunes {
		return cleaned
	}

	parsed := parsePreviewSections(cleaned)
	secs := parsed.sections

	what := cleanPreviewSection(secs[prevSecWhat])
	learned := cleanPreviewSection(secs[prevSecLearned])
	where := cleanPreviewSection(secs[prevSecWhere])
	why := cleanPreviewSection(secs[prevSecWhy])

	goal := cleanPreviewSection(secs[prevSecGoal])
	nextSteps := cleanPreviewSection(secs[prevSecNextSteps])
	accomplished := cleanPreviewSection(secs[prevSecAccomplished])
	discoveries := cleanPreviewSection(secs[prevSecDiscoveries])

	// Priority 1: Observation format — What + bounded Where (when present) + Learned (Signal-First).
	if what != "" && learned != "" {
		if where != "" {
			return formatPreviewTriple("What: ", what, " | Where: ", where, " | Learned: ", learned, maxRunes, 35, 22, 60)
		}
		return formatPreviewPair("What: ", what, " | Learned: ", learned, maxRunes, 45)
	}
	// Priority 2: Session summary format — Goal + Next Steps.
	if goal != "" && nextSteps != "" {
		return formatPreviewPair("Goal: ", goal, " | Next: ", nextSteps, maxRunes, 45)
	}
	// Priority 3: Observation with Learned only (no explicit What).
	if learned != "" {
		lead := cleanPreviewSection(parsed.lead)
		if lead != "" && lead != learned {
			if where != "" {
				return formatPreviewTriple("", lead, " | Where: ", where, " | Learned: ", learned, maxRunes, 35, 22, 60)
			}
			return formatPreviewPair("", lead, " | Learned: ", learned, maxRunes, 40)
		}
		if where != "" {
			return formatPreviewPair("Where: ", where, " | Learned: ", learned, maxRunes, 35)
		}
		if why != "" {
			return formatPreviewPair("Why: ", why, " | Learned: ", learned, maxRunes, 40)
		}
		return truncatePreviewRunes("Learned: "+learned, maxRunes)
	}
	// Priority 4: Session summary where Next Steps is absent or "None" -> Goal + Accomplished/Discoveries.
	if goal != "" && accomplished != "" {
		return formatPreviewPair("Goal: ", goal, " | Done: ", accomplished, maxRunes, 45)
	}
	if goal != "" && discoveries != "" {
		return formatPreviewPair("Goal: ", goal, " | Found: ", discoveries, maxRunes, 45)
	}
	// Priority 5: Observation with What but no Learned -> What + Where (or Why).
	if what != "" && where != "" {
		return formatPreviewPair("What: ", what, " | Where: ", where, maxRunes, 60)
	}
	if what != "" && why != "" {
		return formatPreviewPair("What: ", what, " | Why: ", why, maxRunes, 55)
	}
	if what != "" {
		return truncatePreviewRunes("What: "+what, maxRunes)
	}
	if goal != "" {
		return truncatePreviewRunes("Goal: "+goal, maxRunes)
	}

	// Fail-open fallback for unstructured content.
	return truncatePreviewRunes(cleaned, maxRunes)
}

// stripPrivatePreviewDefense removes <private>...</private> blocks case-insensitively
// using ASCII-only case folding so byte offsets never drift on Unicode case-expansion
// characters (e.g., U+0130 'İ'). Nested tags are tracked with depth so inner closing
// tags never expose trailing outer secrets, and unclosed <private> tags redact through
// EOF (fail-closed, #1558).
func stripPrivatePreviewDefense(s string) string {
	if indexASCIIFold(s, "<private>") < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for {
		rel := indexASCIIFold(s[pos:], "<private>")
		if rel < 0 {
			b.WriteString(s[pos:])
			break
		}
		start := pos + rel
		b.WriteString(s[pos:start])
		b.WriteString("[REDACTED]")
		pos = start + len("<private>")
		depth := 1
		for depth > 0 {
			nextOpen := indexASCIIFold(s[pos:], "<private>")
			nextClose := indexASCIIFold(s[pos:], "</private>")
			if nextClose < 0 {
				return b.String()
			}
			if nextOpen >= 0 && nextOpen < nextClose {
				depth++
				pos += nextOpen + len("<private>")
			} else {
				depth--
				pos += nextClose + len("</private>")
			}
		}
	}
	return b.String()
}

func indexASCIIFold(s, lowerNeedle string) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	first := lowerNeedle[0]
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			cj := s[i+j]
			if cj >= 'A' && cj <= 'Z' {
				cj += 'a' - 'A'
			}
			if cj != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

type previewSections struct {
	sections [10]string
	lead     string
}

func parsePreviewSections(s string) previewSections {
	var builders [10]strings.Builder
	var leadBuilder strings.Builder
	current := prevSecNone
	seenHeader := false
	inFence := false
	fenceMarker := ""

	start := 0
	for start <= len(s) {
		var line string
		if nl := strings.IndexByte(s[start:], '\n'); nl >= 0 {
			line = s[start : start+nl]
			start += nl + 1
		} else {
			line = s[start:]
			start = len(s) + 1
		}

		trimmed := strings.TrimSpace(line)
		if inFence {
			if strings.HasPrefix(trimmed, fenceMarker) {
				inFence = false
				fenceMarker = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[:3]
			if start <= len(s) && hasClosingFence(s[start:], marker) {
				inFence = true
				fenceMarker = marker
			}
			continue
		}
		if trimmed == "" {
			continue
		}
		if trimmed == "---" || trimmed == "***" {
			current = prevSecNone
			continue
		}

		if kind, rest, ok := matchPreviewHeader(trimmed); ok {
			current = kind
			seenHeader = true
			if rest != "" {
				parsePreviewInline(rest, &current, &seenHeader, &builders, &leadBuilder, false)
			}
			continue
		}

		parsePreviewInline(trimmed, &current, &seenHeader, &builders, &leadBuilder, true)
	}

	var out previewSections
	for i := range builders {
		out.sections[i] = builders[i].String()
	}
	out.lead = leadBuilder.String()
	return out
}

func hasClosingFence(rest, marker string) bool {
	start := 0
	for start <= len(rest) {
		var line string
		if nl := strings.IndexByte(rest[start:], '\n'); nl >= 0 {
			line = rest[start : start+nl]
			start += nl + 1
		} else {
			line = rest[start:]
			start = len(rest) + 1
		}
		if strings.HasPrefix(strings.TrimSpace(line), marker) {
			return true
		}
	}
	return false
}

func parsePreviewInline(
	text string,
	current *previewSectionKind,
	seenHeader *bool,
	builders *[10]strings.Builder,
	leadBuilder *strings.Builder,
	lineStart bool,
) {
	segStart := 0
	isLineLead := lineStart

	flush := func(end int) {
		if end <= segStart {
			return
		}
		seg := strings.TrimSpace(text[segStart:end])
		if seg == "" {
			return
		}
		if isLineLead && segStart == 0 {
			seg = stripPreviewBullet(seg)
		}
		if *current != prevSecNone && *current != prevSecOther {
			appendPreviewLine(&builders[*current], seg)
		} else if *current == prevSecNone && !*seenHeader {
			appendPreviewLine(leadBuilder, seg)
		}
	}

	i := 0
	for i < len(text) {
		if text[i] == '`' {
			if closeRel := strings.IndexByte(text[i+1:], '`'); closeRel >= 0 {
				i += closeRel + 2
				continue
			}
			i++
			continue
		}

		atCandidatePos := (i == segStart && *current != prevSecNone) || (i > segStart && (text[i-1] == ' ' || text[i-1] == '\t'))
		if atCandidatePos {
			j := i - 1
			for j >= segStart && (text[j] == ' ' || text[j] == '\t') {
				j--
			}
			hasBoundary := j < segStart || text[j] == '.' || text[j] == '!' || text[j] == '?' || text[j] == ';' || text[j] == '|' || text[j] == ')'
			trimEnd := j + 1
			if j >= segStart && (text[j] == ';' || text[j] == '|') {
				trimEnd = j
			}

			if kind, nextPos, ok := matchInlinePreviewHeader(text[i:], hasBoundary); ok {
				flush(trimEnd)
				*current = kind
				*seenHeader = true
				segStart = i + nextPos
				i = segStart
				isLineLead = false
				continue
			}
		}

		i++
	}

	flush(len(text))
}

func matchInlinePreviewHeader(s string, hasBoundary bool) (previewSectionKind, int, bool) {
	if s == "" {
		return prevSecNone, 0, false
	}

	if strings.HasPrefix(s, "**") {
		end := strings.Index(s[2:], "**")
		if end <= 0 || end > 32 {
			return prevSecNone, 0, false
		}
		inner := s[2 : 2+end]
		afterPos := 2 + end + 2
		var label string
		if strings.HasSuffix(inner, ":") {
			label = strings.TrimSpace(strings.TrimSuffix(inner, ":"))
		} else if afterPos < len(s) && s[afterPos] == ':' {
			label = strings.TrimSpace(inner)
			afterPos++
		} else {
			return prevSecNone, 0, false
		}
		if afterPos < len(s) && s[afterPos] != ' ' && s[afterPos] != '\t' {
			return prevSecNone, 0, false
		}
		k, ok := classifyPreviewLabel(label)
		if !ok {
			return prevSecNone, 0, false
		}
		for afterPos < len(s) && (s[afterPos] == ' ' || s[afterPos] == '\t') {
			afterPos++
		}
		return k, afterPos, true
	}

	if s[0] < 'A' || s[0] > 'Z' {
		return prevSecNone, 0, false
	}
	limit := min(len(s), 25)
	colon := strings.IndexByte(s[:limit], ':')
	if colon <= 0 {
		return prevSecNone, 0, false
	}
	afterPos := colon + 1
	if afterPos < len(s) && s[afterPos] != ' ' && s[afterPos] != '\t' {
		return prevSecNone, 0, false
	}
	label := s[:colon]
	k, ok := classifyPreviewLabel(label)
	if !ok {
		return prevSecNone, 0, false
	}
	if !hasBoundary && !isInlineCoreLabel(label) {
		return prevSecNone, 0, false
	}
	for afterPos < len(s) && (s[afterPos] == ' ' || s[afterPos] == '\t') {
		afterPos++
	}
	return k, afterPos, true
}

func isInlineCoreLabel(label string) bool {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "what", "qué", "que",
		"why", "por qué", "por que",
		"where", "dónde", "donde",
		"learned", "learning", "learnings", "key learnings", "aprendido", "aprendizajes", "gotchas":
		return true
	default:
		return false
	}
}

func appendPreviewLine(b *strings.Builder, text string) {
	if b.Len() > 0 {
		b.WriteString("; ")
	}
	b.WriteString(text)
}

func matchPreviewHeader(trimmed string) (previewSectionKind, string, bool) {
	if trimmed == "" {
		return prevSecNone, "", false
	}

	isHeading := false
	work := trimmed
	if work[0] == '#' {
		i := 0
		for i < len(work) && work[i] == '#' {
			i++
		}
		if i <= 3 && i < len(work) && work[i] == ' ' {
			isHeading = true
			work = strings.TrimSpace(work[i+1:])
		}
	}

	if !isHeading && len(work) >= 2 && (work[0] == '-' || work[0] == '*') && work[1] == ' ' {
		work = strings.TrimSpace(work[2:])
	}

	isBold := false
	if strings.HasPrefix(work, "**") {
		if end := strings.Index(work[2:], "**"); end > 0 {
			isBold = true
			inner := work[2 : 2+end]
			after := strings.TrimSpace(work[2+end+2:])
			if strings.HasSuffix(inner, ":") {
				label := strings.TrimSpace(strings.TrimSuffix(inner, ":"))
				if k, ok := classifyPreviewLabel(label); ok {
					return k, after, true
				}
				return prevSecNone, "", false
			}
			if strings.HasPrefix(after, ":") {
				label := strings.TrimSpace(inner)
				rest := strings.TrimSpace(strings.TrimPrefix(after, ":"))
				if k, ok := classifyPreviewLabel(label); ok {
					return k, rest, true
				}
				return prevSecNone, "", false
			}
			if isHeading {
				if k, ok := classifyPreviewLabel(strings.TrimSpace(inner)); ok {
					return k, after, true
				}
			}
		}
	}

	if isHeading {
		label := work
		rest := ""
		if colon := strings.IndexByte(work, ':'); colon >= 0 {
			label = strings.TrimSpace(work[:colon])
			rest = strings.TrimSpace(work[colon+1:])
		}
		if k, ok := classifyPreviewLabel(label); ok {
			return k, rest, true
		}
		return prevSecOther, "", true
	}

	if !isBold {
		if colon := strings.IndexByte(work, ':'); colon > 0 && colon <= 24 {
			label := strings.TrimSpace(work[:colon])
			rest := strings.TrimSpace(work[colon+1:])
			if k, ok := classifyPreviewLabel(label); ok {
				return k, rest, true
			}
		}
	}

	return prevSecNone, "", false
}

func classifyPreviewLabel(label string) (previewSectionKind, bool) {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "what", "qué", "que":
		return prevSecWhat, true
	case "why", "por qué", "por que":
		return prevSecWhy, true
	case "where", "dónde", "donde", "files", "relevant files":
		return prevSecWhere, true
	case "learned", "learning", "learnings", "key learnings", "aprendido", "aprendizajes", "gotchas":
		return prevSecLearned, true
	case "goal", "objetivo":
		return prevSecGoal, true
	case "accomplished", "completed", "logrado":
		return prevSecAccomplished, true
	case "discoveries", "findings", "hallazgos":
		return prevSecDiscoveries, true
	case "next steps", "next step", "próximos pasos", "proximos pasos":
		return prevSecNextSteps, true
	case "instructions", "notes", "references", "context", "decision", "status":
		return prevSecOther, true
	default:
		return prevSecNone, false
	}
}

func stripPreviewBullet(s string) string {
	for _, p := range []string{"- [ ] ", "- [x] ", "- [X] ", "- ", "* ", "• "} {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(s[len(p):])
		}
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s)-1 && (s[i] == '.' || s[i] == ')') && s[i+1] == ' ' {
		return strings.TrimSpace(s[i+2:])
	}
	return s
}

func cleanPreviewSection(s string) string {
	s = stripPreviewInlineMarkdown(strings.Join(strings.Fields(s), " "))
	if s == "" {
		return ""
	}
	switch strings.ToLower(strings.Trim(s, " .()-_")) {
	case "", "none", "n/a", "na", "ninguno", "ninguna", "nada", "tbd", "skip", "none yet":
		return ""
	}
	return s
}

func stripPreviewInlineMarkdown(s string) string {
	if !strings.ContainsAny(s, "*`") {
		return s
	}
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "`", "")
	return strings.Join(strings.Fields(s), " ")
}

func formatPreviewTriple(prefixA, valA, sepB, valB, sepC, valC string, maxRunes, pctA, pctB, maxB int) string {
	overhead := utf8.RuneCountInString(prefixA) + utf8.RuneCountInString(sepB) + utf8.RuneCountInString(sepC)
	avail := maxRunes - overhead
	if avail < 24 {
		return formatPreviewPair(prefixA, valA, sepC, valC, maxRunes, 45)
	}

	rA := []rune(valA)
	rB := []rune(valB)
	rC := []rune(valC)

	capA := max(4, avail*pctA/100)
	capB := avail * pctB / 100
	if maxB > 0 && capB > maxB {
		capB = maxB
	}
	capB = max(4, capB)
	capC := avail - capA - capB
	if capC < 4 {
		return formatPreviewPair(prefixA, valA, sepC, valC, maxRunes, 45)
	}

	surplus := 0
	if len(rA) < capA {
		surplus += capA - len(rA)
		capA = len(rA)
	}
	if len(rB) < capB {
		surplus += capB - len(rB)
		capB = len(rB)
	}
	if len(rC) < capC {
		surplus += capC - len(rC)
		capC = len(rC)
	}

	// Redistribute surplus to A (What/Lead) and C (Learned) first before expanding Where (B).
	if surplus > 0 {
		needA := max(0, len(rA)-capA)
		needC := max(0, len(rC)-capC)
		if needA > 0 && needC > 0 {
			giveA := min(needA, surplus*45/100)
			capA += giveA
			surplus -= giveA
			needA -= giveA

			giveC := min(needC, surplus)
			capC += giveC
			surplus -= giveC
			needC -= giveC
		}
		if surplus > 0 && needC > 0 {
			giveC := min(needC, surplus)
			capC += giveC
			surplus -= giveC
		}
		if surplus > 0 && needA > 0 {
			giveA := min(needA, surplus)
			capA += giveA
			surplus -= giveA
		}
		if surplus > 0 && len(rB) > capB {
			giveB := min(len(rB)-capB, surplus)
			capB += giveB
		}
	}

	partA := truncatePreviewRuneSlice(rA, capA)
	partB := truncatePreviewRuneSlice(rB, capB)
	partC := truncatePreviewRuneSlice(rC, capC)
	out := prefixA + partA + sepB + partB + sepC + partC
	if utf8.RuneCountInString(out) > maxRunes {
		return truncatePreviewRunes(out, maxRunes)
	}
	return out
}

func formatPreviewPair(prefixA, valA, sepB, valB string, maxRunes, pctA int) string {
	overhead := utf8.RuneCountInString(prefixA) + utf8.RuneCountInString(sepB)
	avail := maxRunes - overhead
	if avail < 8 {
		return truncatePreviewRunes(prefixA+valA+sepB+valB, maxRunes)
	}

	rA := []rune(valA)
	rB := []rune(valB)

	capA := avail * pctA / 100
	if capA < 4 {
		capA = 4
	}
	capB := avail - capA

	if len(rA) < capA {
		capB += capA - len(rA)
		capA = len(rA)
	} else if len(rB) < capB {
		capA += capB - len(rB)
		capB = len(rB)
	}

	partA := truncatePreviewRuneSlice(rA, capA)
	partB := truncatePreviewRuneSlice(rB, capB)
	out := prefixA + partA + sepB + partB
	if utf8.RuneCountInString(out) > maxRunes {
		return truncatePreviewRunes(out, maxRunes)
	}
	return out
}

func truncatePreviewRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	return truncatePreviewRuneSlice([]rune(s), maxRunes)
}

func truncatePreviewRuneSlice(r []rune, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(r) <= maxRunes {
		return string(r)
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	cut := maxRunes - 3
	wordCut := cut
	for i := cut; i > cut-16 && i > 0; i-- {
		if unicode.IsSpace(r[i]) {
			wordCut = i
			break
		}
	}
	trimmed := strings.TrimRightFunc(string(r[:wordCut]), unicode.IsSpace)
	return trimmed + "..."
}
