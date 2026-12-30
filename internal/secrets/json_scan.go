package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
)

const maxNestedJSONDepth = 4

func looksLikeNestedJSON(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '{', '[', '"':
		return true
	default:
		return false
	}
}

// ScanJSON decodes raw JSON sequentially using json.Decoder.Token so every
// object key, duplicate key value, nested JSON-encoded string (up to
// maxNestedJSONDepth), and array/string leaf is scanned with JSON escapes
// resolved. Malformed JSON or trailing tokens fall back to also scanning raw
// bytes so nothing can slip past the gate.
func ScanJSON(ctx context.Context, scanner Scanner, raw []byte) ([]Finding, error) {
	if scanner == nil {
		return nil, errors.New("secret scanner is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}

	var findings []Finding
	validSingle, err := scanJSONTokens(ctx, scanner, raw, 0, &findings)
	if err != nil {
		return nil, err
	}
	if !validSingle {
		rawFindings, scanErr := scanner.Scan(ctx, string(raw))
		if scanErr != nil {
			return nil, scanErr
		}
		findings = append(findings, rawFindings...)
	}
	return findings, nil
}

func scanJSONTokens(ctx context.Context, scanner Scanner, raw []byte, depth int, out *[]Finding) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	if err := walkScanValue(ctx, scanner, dec, depth, out); err != nil {
		if isScanControlError(ctx, err) {
			return false, err
		}
		return false, nil
	}
	if _, err := dec.Token(); err != io.EOF {
		return false, nil
	}
	return true, nil
}

type scanExecError struct{ err error }

func (e scanExecError) Error() string { return e.err.Error() }
func (e scanExecError) Unwrap() error { return e.err }

func isScanControlError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	var se scanExecError
	if errors.As(err, &se) {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx.Err() != nil && errors.Is(err, ctx.Err()))
}

func walkScanValue(ctx context.Context, scanner Scanner, dec *json.Decoder, depth int, out *[]Finding) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case string:
		fs, scanErr := scanner.Scan(ctx, t)
		if scanErr != nil {
			return scanExecError{err: scanErr}
		}
		*out = append(*out, fs...)
		if depth < maxNestedJSONDepth && looksLikeNestedJSON(t) {
			if _, nestedErr := scanJSONTokens(ctx, scanner, []byte(t), depth+1, out); nestedErr != nil {
				return scanExecError{err: nestedErr}
			}
		}
	case json.Delim:
		switch t {
		case '{':
			for dec.More() {
				keyTok, keyErr := dec.Token()
				if keyErr != nil {
					return keyErr
				}
				keyStr, ok := keyTok.(string)
				if !ok {
					return errors.New("expected string object key")
				}
				fs, scanErr := scanner.Scan(ctx, keyStr)
				if scanErr != nil {
					return scanExecError{err: scanErr}
				}
				*out = append(*out, fs...)
				if depth < maxNestedJSONDepth && looksLikeNestedJSON(keyStr) {
					if _, nestedErr := scanJSONTokens(ctx, scanner, []byte(keyStr), depth+1, out); nestedErr != nil {
						return scanExecError{err: nestedErr}
					}
				}
				if err := walkScanValue(ctx, scanner, dec, depth, out); err != nil {
					return err
				}
			}
			endTok, endErr := dec.Token()
			if endErr != nil {
				return endErr
			}
			if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
				return errors.New("expected closing object delimiter")
			}
		case '[':
			for dec.More() {
				if err := walkScanValue(ctx, scanner, dec, depth, out); err != nil {
					return err
				}
			}
			endTok, endErr := dec.Token()
			if endErr != nil {
				return endErr
			}
			if delim, ok := endTok.(json.Delim); !ok || delim != ']' {
				return errors.New("expected closing array delimiter")
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
	}
	return nil
}

// RedactJSON redacts plaintext secrets inside JSON string leaves (including
// bounded double-encoded JSON strings) and rescans the serialized result.
// Any finding in an object map key, duplicate JSON keys, trailing unparsed
// content with remaining decoded findings, unredactable leaf, or dirty final
// rescan returns raw unchanged with unredactable=true.
func RedactJSON(ctx context.Context, scanner Scanner, raw []byte) (out []byte, changed bool, unredactable bool, detectors []string, err error) {
	return redactJSONDepth(ctx, scanner, raw, 0)
}

func redactJSONDepth(ctx context.Context, scanner Scanner, raw []byte, depth int) (out []byte, changed bool, unredactable bool, detectors []string, err error) {
	if scanner == nil {
		return nil, false, false, nil, errors.New("secret scanner is nil")
	}
	if err = ctx.Err(); err != nil {
		return nil, false, false, nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, false, false, nil, nil
	}

	root, hasDupKey, validSingle := parseStrictJSON(raw)
	if !validSingle {
		res, rerr := Redact(ctx, scanner, string(raw))
		if rerr != nil {
			return nil, false, false, nil, rerr
		}
		if res.Unredactable {
			return raw, false, true, res.Detectors, nil
		}
		candidate := raw
		if res.Changed {
			candidate = []byte(res.Text)
		}
		checkFindings, scanErr := ScanJSON(ctx, scanner, candidate)
		if scanErr != nil {
			return nil, false, false, nil, scanErr
		}
		if len(checkFindings) > 0 {
			detectors = uniqueSorted(append(append([]string(nil), res.Detectors...), DetectorNames(checkFindings)...))
			return raw, false, true, detectors, nil
		}
		if !res.Changed {
			return raw, false, false, nil, nil
		}
		return candidate, true, false, res.Detectors, nil
	}

	if hasDupKey {
		findings, scanErr := ScanJSON(ctx, scanner, raw)
		if scanErr != nil {
			return nil, false, false, nil, scanErr
		}
		if len(findings) == 0 {
			return raw, false, false, nil, nil
		}
		return raw, false, true, DetectorNames(findings), nil
	}

	var detList []string
	var didChange, sawUnredactable bool
	newRoot, rerr := redactValue(ctx, scanner, root, depth, &didChange, &sawUnredactable, &detList)
	if rerr != nil {
		return nil, false, false, nil, rerr
	}
	detectors = uniqueSorted(detList)
	if sawUnredactable {
		return raw, false, true, detectors, nil
	}
	if !didChange {
		if depth == 0 {
			checkFindings, scanErr := ScanJSON(ctx, scanner, raw)
			if scanErr != nil {
				return nil, false, false, nil, scanErr
			}
			if len(checkFindings) > 0 {
				return raw, false, true, DetectorNames(checkFindings), nil
			}
		}
		return raw, false, false, nil, nil
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err = enc.Encode(newRoot); err != nil {
		return nil, false, false, nil, err
	}
	out = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))

	rescan, rerr := ScanJSON(ctx, scanner, out)
	if rerr != nil {
		return nil, false, false, nil, rerr
	}
	if len(rescan) > 0 {
		detectors = uniqueSorted(append(detectors, DetectorNames(rescan)...))
		return raw, false, true, detectors, nil
	}
	return out, true, false, detectors, nil
}

func parseStrictJSON(raw []byte) (root any, hasDupKey bool, validSingle bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	val, err := parseStrictValue(dec, &hasDupKey)
	if err != nil {
		return nil, hasDupKey, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, hasDupKey, false
	}
	return val, hasDupKey, true
}

func parseStrictValue(dec *json.Decoder, hasDupKey *bool) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyTok, keyErr := dec.Token()
			if keyErr != nil {
				return nil, keyErr
			}
			keyStr, ok := keyTok.(string)
			if !ok {
				return nil, errors.New("expected string object key")
			}
			if _, exists := obj[keyStr]; exists {
				*hasDupKey = true
			}
			val, valErr := parseStrictValue(dec, hasDupKey)
			if valErr != nil {
				return nil, valErr
			}
			obj[keyStr] = val
		}
		endTok, endErr := dec.Token()
		if endErr != nil {
			return nil, endErr
		}
		if d, ok := endTok.(json.Delim); !ok || d != '}' {
			return nil, errors.New("expected closing object delimiter")
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			elem, elemErr := parseStrictValue(dec, hasDupKey)
			if elemErr != nil {
				return nil, elemErr
			}
			arr = append(arr, elem)
		}
		endTok, endErr := dec.Token()
		if endErr != nil {
			return nil, endErr
		}
		if d, ok := endTok.(json.Delim); !ok || d != ']' {
			return nil, errors.New("expected closing array delimiter")
		}
		return arr, nil
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}

func redactValue(ctx context.Context, scanner Scanner, v any, depth int, changed, unredactable *bool, detectors *[]string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case string:
		cur := x
		if depth < maxNestedJSONDepth && looksLikeNestedJSON(cur) {
			nestedOut, nestedChanged, nestedUnredactable, nestedDets, nestedErr := redactJSONDepth(ctx, scanner, []byte(cur), depth+1)
			if nestedErr != nil {
				return nil, nestedErr
			}
			if len(nestedDets) > 0 {
				*detectors = append(*detectors, nestedDets...)
			}
			if nestedUnredactable {
				*unredactable = true
				return x, nil
			}
			if nestedChanged {
				*changed = true
				return string(nestedOut), nil
			}
			return cur, nil
		}
		res, err := Redact(ctx, scanner, cur)
		if err != nil {
			return nil, err
		}
		if len(res.Detectors) > 0 {
			*detectors = append(*detectors, res.Detectors...)
		}
		if res.Unredactable {
			*unredactable = true
			return x, nil
		}
		if res.Changed {
			*changed = true
			return res.Text, nil
		}
		return cur, nil
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			nv, err := redactValue(ctx, scanner, elem, depth, changed, unredactable, detectors)
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(x))
		for _, k := range keys {
			keyFindings, keyErr := scanner.Scan(ctx, k)
			if keyErr != nil {
				return nil, keyErr
			}
			if depth < maxNestedJSONDepth && looksLikeNestedJSON(k) {
				if _, nestedErr := scanJSONTokens(ctx, scanner, []byte(k), depth+1, &keyFindings); nestedErr != nil {
					return nil, nestedErr
				}
			}
			if len(keyFindings) > 0 {
				*detectors = append(*detectors, DetectorNames(keyFindings)...)
				*unredactable = true
			}
			nv, err := redactValue(ctx, scanner, x[k], depth, changed, unredactable, detectors)
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	default:
		return v, nil
	}
}

func uniqueSorted(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
