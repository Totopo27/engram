package secrets

import (
	"context"
	"errors"
	"sort"
	"strings"
)

// RedactResult reports the outcome of double-pass secret redaction.
type RedactResult struct {
	Text         string   `json:"text"`
	Changed      bool     `json:"changed"`
	Unredactable bool     `json:"unredactable"`
	Detectors    []string `json:"detectors,omitempty"`
}

// Redact replaces plaintext secret spans with [REDACTED:<detector>] markers and
// rescans the output to confirm no secrets remain. Encoded secrets or findings
// that fail the second scan are reported as Unredactable without modifying text.
func Redact(ctx context.Context, scanner Scanner, text string) (RedactResult, error) {
	if scanner == nil {
		return RedactResult{}, errors.New("secret scanner is nil")
	}
	if err := ctx.Err(); err != nil {
		return RedactResult{}, err
	}

	findings, err := scanner.Scan(ctx, text)
	if err != nil {
		return RedactResult{}, err
	}
	if len(findings) == 0 {
		return RedactResult{Text: text}, nil
	}

	for _, f := range findings {
		if f.Encoding != EncodingPlain || f.Start < 0 || f.End <= f.Start || f.End > len(text) {
			return RedactResult{
				Text:         text,
				Unredactable: true,
				Detectors:    DetectorNames(findings),
			}, nil
		}
	}

	spans := mergeSpans(findings)
	var b strings.Builder
	b.Grow(len(text))
	cursor := 0
	for _, sp := range spans {
		b.WriteString(text[cursor:sp.start])
		b.WriteString("[REDACTED:")
		b.WriteString(sp.detector)
		b.WriteByte(']')
		cursor = sp.end
	}
	b.WriteString(text[cursor:])
	redacted := b.String()

	// Mandatory second pass ensures redaction did not expose or realign another secret.
	rescan, err := scanner.Scan(ctx, redacted)
	if err != nil {
		return RedactResult{}, err
	}
	if len(rescan) > 0 {
		combined := append(append([]Finding(nil), findings...), rescan...)
		return RedactResult{
			Text:         text,
			Unredactable: true,
			Detectors:    DetectorNames(combined),
		}, nil
	}

	return RedactResult{
		Text:      redacted,
		Changed:   true,
		Detectors: DetectorNames(findings),
	}, nil
}

type mergedSpan struct {
	start    int
	end      int
	detector string
}

func mergeSpans(findings []Finding) []mergedSpan {
	ordered := append([]Finding(nil), findings...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Start != ordered[j].Start {
			return ordered[i].Start < ordered[j].Start
		}
		if ordered[i].End != ordered[j].End {
			return ordered[i].End > ordered[j].End
		}
		return ordered[i].Detector < ordered[j].Detector
	})

	merged := make([]mergedSpan, 0, len(ordered))
	for _, f := range ordered {
		if len(merged) == 0 || f.Start >= merged[len(merged)-1].end {
			merged = append(merged, mergedSpan{start: f.Start, end: f.End, detector: f.Detector})
			continue
		}
		last := &merged[len(merged)-1]
		if f.End > last.end {
			last.end = f.End
		}
	}
	return merged
}
