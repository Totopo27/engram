package store

import (
	"context"
	"math"
	"strings"
	"unicode"
)

const (
	minIDFCoverageDocs       = 20
	minIDFCoverageTerms      = 3
	idfCoverageGateThreshold = 0.22
	rareAnchorMaxDFRatio     = 0.05
	rareAnchorMinCoverage    = 0.12
)

type idfQueryTerm struct {
	raw    string
	folded string
	df     int
	idf    float64
}

var idfGateStopwords = map[string]bool{
	// English function words
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "into": true, "when": true, "then": true,
	"than": true, "after": true, "before": true, "over": true, "under": true,
	"about": true, "without": true, "instead": true, "during": true, "inside": true,
	"between": true, "through": true, "against": true, "while": true, "where": true,
	"what": true, "which": true, "how": true, "why": true, "who": true,
	"all": true, "any": true, "not": true, "are": true, "was": true,
	"were": true, "been": true, "being": true, "have": true, "has": true,
	"had": true, "does": true, "did": true, "can": true, "could": true,
	"should": true, "would": true, "may": true, "might": true, "must": true,
	"will": true, "out": true, "off": true, "per": true, "via": true,
	// Spanish function words (ASCII-folded)
	"los": true, "las": true, "una": true, "uno": true, "unos": true,
	"unas": true, "del": true, "con": true, "por": true, "para": true,
	"sin": true, "sobre": true, "entre": true, "desde": true, "hasta": true,
	"cuando": true, "donde": true, "como": true, "cual": true, "que": true,
	"quien": true, "este": true, "esta": true, "estos": true, "estas": true,
	"eso": true, "esa": true, "esos": true, "esas": true, "pero": true,
	"mas": true, "menos": true, "muy": true, "antes": true, "despues": true,
	"durante": true, "hacia": true, "bajo": true, "ante": true, "tras": true,
	"son": true, "fue": true, "ser": true, "estan": true, "hay": true,
	"tiene": true, "tienen": true, "puede": true, "pueden": true, "todo": true,
	"toda": true, "todos": true, "todas": true, "otro": true, "otra": true,
	"otros": true, "otras": true, "cada": true, "mes": true,
}

func foldForIDFCoverage(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if strings.ContainsRune(ftsDroppedMarks, r) {
			continue
		}
		r = unicode.ToLower(r)
		switch r {
		case 'á', 'à', 'â', 'ä', 'ã', 'å':
			r = 'a'
		case 'é', 'è', 'ê', 'ë':
			r = 'e'
		case 'í', 'ì', 'î', 'ï':
			r = 'i'
		case 'ó', 'ò', 'ô', 'ö', 'õ':
			r = 'o'
		case 'ú', 'ù', 'û', 'ü':
			r = 'u'
		case 'ñ':
			r = 'n'
		case 'ç':
			r = 'c'
		case 'ý', 'ÿ':
			r = 'y'
		}
		b.WriteRune(r)
	}
	return b.String()
}

func extractIDFContentTerms(query string) []idfQueryTerm {
	rawTerms := distinctTerms(relevanceTerms(query))
	seen := make(map[string]bool, len(rawTerms))
	terms := make([]idfQueryTerm, 0, len(rawTerms))
	for _, raw := range rawTerms {
		if isShortFTSTerm(raw) {
			continue
		}
		folded := foldForIDFCoverage(raw)
		if folded == "" || idfGateStopwords[folded] || seen[folded] {
			continue
		}
		seen[folded] = true
		terms = append(terms, idfQueryTerm{raw: raw, folded: folded})
		if len(terms) >= maxDefaultRelevanceTerms {
			break
		}
	}
	return terms
}

func (s *Store) shouldApplyIDFCoverageGate(query string) ([]idfQueryTerm, bool) {
	terms := extractIDFContentTerms(query)
	return terms, len(terms) >= minIDFCoverageTerms
}

// filterIDFCoverageIDs returns the subset of candidateIDs passing the field-aware
// IDF-weighted term-coverage abstention gate. A nil map means the gate was skipped
// (tiny corpus, too few content terms, or zero total IDF); a non-nil empty map
// means every candidate was rejected.
func (s *Store) filterIDFCoverageIDs(ctx context.Context, terms []idfQueryTerm, opts SearchOptions, candidateIDs []int64) (map[int64]bool, error) {
	if len(candidateIDs) == 0 || len(terms) < minIDFCoverageTerms {
		return nil, nil
	}

	countSQL := `SELECT COUNT(*) FROM observations WHERE deleted_at IS NULL`
	var countArgs []any
	if opts.Project != "" {
		countSQL += ` AND LOWER(project) = ?`
		countArgs = append(countArgs, opts.Project)
	}
	var totalDocs int
	if err := s.db.QueryRowContext(ctx, countSQL, countArgs...).Scan(&totalDocs); err != nil {
		return nil, err
	}
	if totalDocs < minIDFCoverageDocs {
		return nil, nil
	}

	dfSQL := `SELECT COUNT(*)
		FROM observations_fts fts
		JOIN observations o ON o.id = fts.rowid
		WHERE observations_fts MATCH ? AND o.deleted_at IS NULL`
	if opts.Project != "" {
		dfSQL += ` AND LOWER(o.project) = ?`
	}

	var totalIDF float64
	weighted := make([]idfQueryTerm, len(terms))
	copy(weighted, terms)
	for i := range weighted {
		ftsTerm := sanitizeFTS(weighted[i].raw)
		df := 0
		if ftsTerm != "" && ftsTerm != `""` {
			dfArgs := []any{ftsTerm}
			if opts.Project != "" {
				dfArgs = append(dfArgs, opts.Project)
			}
			if err := s.db.QueryRowContext(ctx, dfSQL, dfArgs...).Scan(&df); err != nil {
				return nil, err
			}
			if df > totalDocs {
				df = totalDocs
			}
		}
		idf := math.Log(float64(totalDocs+1) / float64(df+1))
		weighted[i].df = df
		weighted[i].idf = idf
		totalIDF += idf
	}
	if totalIDF <= 0 {
		return nil, nil
	}

	placeholders := make([]string, len(candidateIDs))
	hydrateArgs := make([]any, len(candidateIDs))
	for i, id := range candidateIDs {
		placeholders[i] = "?"
		hydrateArgs[i] = id
	}
	hydrateSQL := `SELECT id, title, content, ifnull(tool_name, ''), type, ifnull(project, ''), ifnull(topic_key, '')
		FROM observations
		WHERE deleted_at IS NULL AND id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.db.QueryContext(ctx, hydrateSQL, hydrateArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	allowed := make(map[int64]bool, len(candidateIDs))
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id int64
		var title, content, toolName, typ, project, topicKey string
		if err := rows.Scan(&id, &title, &content, &toolName, &typ, &project, &topicKey); err != nil {
			return nil, err
		}
		headerFolded := foldForIDFCoverage(title + " " + topicKey)
		fullFolded := foldForIDFCoverage(title + " " + content + " " + toolName + " " + typ + " " + project + " " + topicKey)

		var matchedIDF float64
		hasRareAnchor := false
		for _, t := range weighted {
			if strings.Contains(fullFolded, t.folded) {
				matchedIDF += t.idf
				if t.df > 0 && float64(t.df)/float64(totalDocs) <= rareAnchorMaxDFRatio && strings.Contains(headerFolded, t.folded) {
					hasRareAnchor = true
				}
			}
		}
		idfCov := matchedIDF / totalIDF
		if idfCov >= idfCoverageGateThreshold || (hasRareAnchor && idfCov >= rareAnchorMinCoverage) {
			allowed[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return allowed, nil
}
