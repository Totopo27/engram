package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
)

// ScanJSON decodes raw JSON and scans every string leaf (with JSON escapes resolved).
// Invalid JSON falls back to scanning the raw bytes as text so malformed payloads stay fail-closed.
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

	var root any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return scanner.Scan(ctx, string(raw))
	}

	var findings []Finding
	if err := scanValue(ctx, scanner, root, &findings); err != nil {
		return nil, err
	}
	return findings, nil
}

func scanValue(ctx context.Context, scanner Scanner, v any, out *[]Finding) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch x := v.(type) {
	case string:
		fs, err := scanner.Scan(ctx, x)
		if err != nil {
			return err
		}
		*out = append(*out, fs...)
	case []any:
		for _, elem := range x {
			if err := scanValue(ctx, scanner, elem, out); err != nil {
				return err
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := scanValue(ctx, scanner, x[k], out); err != nil {
				return err
			}
		}
	}
	return nil
}

// RedactJSON redacts plaintext secrets inside JSON string leaves and rescans the serialized result.
// When any leaf is unredactable or the final rescan still reports findings, raw is returned unchanged
// with unredactable=true.
func RedactJSON(ctx context.Context, scanner Scanner, raw []byte) (out []byte, changed bool, unredactable bool, detectors []string, err error) {
	if scanner == nil {
		return nil, false, false, nil, errors.New("secret scanner is nil")
	}
	if err = ctx.Err(); err != nil {
		return nil, false, false, nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, false, false, nil, nil
	}

	var root any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if decErr := dec.Decode(&root); decErr != nil {
		res, rerr := Redact(ctx, scanner, string(raw))
		if rerr != nil {
			return nil, false, false, nil, rerr
		}
		if res.Unredactable {
			return raw, false, true, res.Detectors, nil
		}
		if !res.Changed {
			return raw, false, false, nil, nil
		}
		return []byte(res.Text), true, false, res.Detectors, nil
	}

	var detList []string
	var didChange, sawUnredactable bool
	newRoot, rerr := redactValue(ctx, scanner, root, &didChange, &sawUnredactable, &detList)
	if rerr != nil {
		return nil, false, false, nil, rerr
	}
	detectors = uniqueSorted(detList)
	if sawUnredactable {
		return raw, false, true, detectors, nil
	}
	if !didChange {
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

func redactValue(ctx context.Context, scanner Scanner, v any, changed, unredactable *bool, detectors *[]string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case string:
		res, err := Redact(ctx, scanner, x)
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
		return x, nil
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			nv, err := redactValue(ctx, scanner, elem, changed, unredactable, detectors)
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
			nv, err := redactValue(ctx, scanner, x[k], changed, unredactable, detectors)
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
