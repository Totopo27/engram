package secrets

import (
	"context"
	"encoding/base64"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Encoding describes whether a finding appears directly in plaintext or inside an encoded wrapper.
type Encoding string

const (
	EncodingPlain   Encoding = "plain"
	EncodingEncoded Encoding = "encoded"
)

// Finding describes one detected secret span without exposing its raw value.
type Finding struct {
	Detector string   `json:"detector"`
	Start    int      `json:"start"`
	End      int      `json:"end"`
	Encoding Encoding `json:"encoding"`
	raw      string
}

// Scanner inspects text for credentials and secrets.
// Implementations must fail closed: a non-nil error means the text could not be verified.
type Scanner interface {
	Scan(ctx context.Context, text string) ([]Finding, error)
}

// DetectorNames returns sorted, deduplicated detector names from findings.
func DetectorNames(findings []Finding) []string {
	if len(findings) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(findings))
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		if f.Detector == "" {
			continue
		}
		if _, ok := seen[f.Detector]; ok {
			continue
		}
		seen[f.Detector] = struct{}{}
		out = append(out, f.Detector)
	}
	sort.Strings(out)
	return out
}

type detectorRule struct {
	name     string
	re       *regexp.Regexp
	submatch int // 0 = full match, >0 = capture group span
	validate func(string) bool
}

var (
	base64CandidateRe = regexp.MustCompile(`[A-Za-z0-9+/_-]{24,}={0,2}`)

	builtinRules = []detectorRule{
		{
			name: "aws_access_key",
			re:   regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		},
		{
			name: "github_token",
			re:   regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\b`),
		},
		{
			name: "github_token",
			re:   regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,}\b`),
		},
		{
			name: "stripe_key",
			re:   regexp.MustCompile(`\b(?:sk|rk)_live_[0-9a-zA-Z]{16,}\b`),
		},
		{
			name: "anthropic_api_key",
			re:   regexp.MustCompile(`\bsk-ant-(?:api03-)?[A-Za-z0-9_-]{20,}\b`),
		},
		{
			name: "openai_api_key",
			re:   regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\b`),
		},
		{
			name: "slack_token",
			re:   regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		},
		{
			name: "private_key_pem",
			re:   regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----.*?-----END (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
		},
		{
			name: "jwt_token",
			re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{16,}\b`),
		},
		{
			name:     "database_uri",
			re:       regexp.MustCompile(`\b(?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|rediss|amqp|amqps)://[^:\s/@"'` + "`" + `]+:([^@\s"'` + "`" + `\[\]]{6,})@[^\s"'` + "`" + `]+`),
			submatch: 1,
		},
		{
			name:     "bearer_token",
			re:       regexp.MustCompile(`(?i)\bAuthorization\s*[:=]\s*Bearer\s+([A-Za-z0-9._~+/=-]{20,})`),
			submatch: 1,
			validate: isHighEntropyBearerToken,
		},
	}

	placeholderExact = map[string]struct{}{
		"akiaiosfodnn7example": {},
		"akiaexample123456789": {},
		"changeme":             {},
		"changeme123":          {},
		"placeholder":          {},
		"your_api_key":         {},
		"your-api-key":         {},
		"dummy":                {},
		"example":              {},
	}

	placeholderPrefixes = []string{
		"github_pat_",
		"sk-ant-api03-",
		"sk-ant-",
		"sk-proj-",
		"sk_live_",
		"rk_live_",
		"ghp_",
		"gho_",
		"ghu_",
		"ghs_",
		"ghr_",
		"xoxb-",
		"xoxa-",
		"xoxp-",
		"xoxr-",
		"xoxs-",
		"akia",
		"asia",
		"sk-",
	}

	base64Encodings = []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
)

// BuiltinScanner is a pure-Go offline secret detector with zero external dependencies.
type BuiltinScanner struct{}

// NewBuiltinScanner returns the default pure-Go secret scanner.
func NewBuiltinScanner() *BuiltinScanner {
	return &BuiltinScanner{}
}

// Scan detects plaintext and base64-encoded secrets in text.
func (s *BuiltinScanner) Scan(ctx context.Context, text string) ([]Finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if text == "" {
		return nil, nil
	}

	findings := scanPlain(text)

	// Secondary base64 check flags encoded secrets as non-redactable in place.
	for _, span := range base64CandidateRe.FindAllStringIndex(text, -1) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if overlapsAny(span[0], span[1], findings) {
			continue
		}
		candidate := text[span[0]:span[1]]
		for _, enc := range base64Encodings {
			decoded, err := enc.DecodeString(candidate)
			if err != nil || len(decoded) == 0 || !utf8.Valid(decoded) {
				continue
			}
			inner := scanPlain(string(decoded))
			if len(inner) == 0 {
				continue
			}
			seen := make(map[string]struct{}, len(inner))
			for _, f := range inner {
				if _, ok := seen[f.Detector]; ok {
					continue
				}
				seen[f.Detector] = struct{}{}
				findings = append(findings, Finding{
					Detector: f.Detector,
					Start:    -1,
					End:      -1,
					Encoding: EncodingEncoded,
					raw:      f.raw,
				})
			}
			break
		}
	}

	sortFindings(findings)
	return findings, nil
}

func scanPlain(text string) []Finding {
	var findings []Finding
	for _, rule := range builtinRules {
		matches := rule.re.FindAllStringSubmatchIndex(text, -1)
		for _, m := range matches {
			idx := rule.submatch * 2
			if len(m) < idx+2 || m[idx] < 0 || m[idx+1] <= m[idx] {
				continue
			}
			start, end := m[idx], m[idx+1]
			val := text[start:end]
			if isPlaceholder(val) {
				continue
			}
			if rule.validate != nil && !rule.validate(val) {
				continue
			}
			// Avoid duplicating anthropic_api_key matches under openai_api_key.
			if rule.name == "openai_api_key" && overlapsDetector(start, end, "anthropic_api_key", findings) {
				continue
			}
			findings = append(findings, Finding{
				Detector: rule.name,
				Start:    start,
				End:      end,
				Encoding: EncodingPlain,
				raw:      val,
			})
		}
	}
	return findings
}

func overlapsAny(start, end int, findings []Finding) bool {
	for _, f := range findings {
		if f.Start >= 0 && f.End > f.Start && start < f.End && f.Start < end {
			return true
		}
	}
	return false
}

func overlapsDetector(start, end int, detector string, findings []Finding) bool {
	for _, f := range findings {
		if f.Detector == detector && f.Start >= 0 && f.End > f.Start && start < f.End && f.Start < end {
			return true
		}
	}
	return false
}

func isPlaceholder(val string) bool {
	lower := strings.ToLower(strings.TrimSpace(val))
	if lower == "" {
		return true
	}
	if strings.HasPrefix(lower, "[redacted:") && strings.HasSuffix(lower, "]") {
		return true
	}
	if _, ok := placeholderExact[lower]; ok {
		return true
	}
	body := lower
	for _, prefix := range placeholderPrefixes {
		if strings.HasPrefix(body, prefix) {
			body = strings.TrimPrefix(body, prefix)
			break
		}
	}
	return len(body) >= 4 && isAllSameByte(body)
}

func isAllSameByte(s string) bool {
	first := s[0]
	for i := 1; i < len(s); i++ {
		if s[i] != first {
			return false
		}
	}
	return true
}

func isHighEntropyBearerToken(tok string) bool {
	ent := shannonEntropy(tok)
	if ent < 3.5 {
		return false
	}
	var hasUpper, hasLower, hasDigit bool
	for _, r := range tok {
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	classes := 0
	for _, ok := range []bool{hasUpper, hasLower, hasDigit} {
		if ok {
			classes++
		}
	}
	return classes >= 2 || (len(tok) >= 32 && ent >= 4.0)
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	counts := make(map[rune]int)
	total := 0
	for _, r := range s {
		counts[r]++
		total++
	}
	var h float64
	tf := float64(total)
	for _, c := range counts {
		p := float64(c) / tf
		h -= p * math.Log2(p)
	}
	return h
}

func sortFindings(findings []Finding) {
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Start != findings[j].Start {
			return findings[i].Start < findings[j].Start
		}
		if findings[i].End != findings[j].End {
			return findings[i].End > findings[j].End
		}
		return findings[i].Detector < findings[j].Detector
	})
}
