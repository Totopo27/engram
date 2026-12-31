package mcp

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
)

const maxMCPErrorBytes = 512

var (
	windowsPathPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_])(?:[A-Za-z]:[\\/]|\\\\)[^\s"'<>|]+`)
	posixPathPattern   = regexp.MustCompile(`/(?:Users|home|var|tmp|private|etc|opt|mnt|root|usr|srv|data|run)/[^\s"'<>|]+`)
	secretLeakPattern  = regexp.MustCompile(`(?i)(?:(?:bearer|basic)\s+["']?[A-Za-z0-9._~+/=-]+["']?|["']?(?:api[_-]?key|token|password|secret)["']?\s*[=:]\s*["']?[^\s"'&;,}]+["']?|sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9_]{8,})`)
)

func isInfraErrorCode(code string) bool {
	switch code {
	case "store_unavailable", "store_busy", "timeout", "request_canceled":
		return true
	default:
		return false
	}
}

func isNotFoundStoreError(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrObservationNotFound)
}

// classifyStoreError maps storage and cancellation failures into stable MCP
// error codes without exposing raw SQLite internals or host filesystem paths.
// Returns an empty code for ordinary domain errors that callers handle directly.
func classifyStoreError(err error) (code string, retryable bool, safeMsg string) {
	if err == nil {
		return "", false, ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", true, "request timed out; retry shortly"
	case errors.Is(err, context.Canceled):
		return "request_canceled", true, "context canceled"
	case errors.Is(err, store.ErrFTSQueryTooLarge),
		errors.Is(err, store.ErrExpectedProjectRequired),
		errors.Is(err, store.ErrObservationTitleRequired),
		errors.Is(err, store.ErrObservationContentRequired),
		errors.Is(err, store.ErrPromptContentRequired),
		errors.Is(err, store.ErrSessionIDRequired):
		return "invalid_arguments", false, sanitizeErrorMessage(err.Error())
	}

	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "database is locked"),
		strings.Contains(lower, "database is busy"),
		strings.Contains(lower, "sqlite_busy"),
		strings.Contains(lower, "sqlite_locked"):
		return "store_busy", true, "memory store is temporarily busy; retry shortly"
	case strings.Contains(lower, "database is closed"),
		strings.Contains(lower, "connection is already closed"),
		strings.Contains(lower, "sqlite_corrupt"),
		strings.Contains(lower, "sqlite_ioerr"),
		strings.Contains(lower, "sqlite_cantopen"),
		strings.Contains(lower, "sqlite_notadb"),
		strings.Contains(lower, "sqlite_readonly"),
		strings.Contains(lower, "sqlite_full"),
		strings.Contains(lower, "no such table"),
		strings.Contains(lower, "no such column"),
		strings.Contains(lower, "disk i/o error"),
		strings.Contains(lower, "unable to open database file"),
		strings.Contains(lower, "database disk image is malformed"):
		return "store_unavailable", false, "memory store is unavailable; verify database health and restart Engram"
	}
	return "", false, sanitizeErrorMessage(err.Error())
}

func truncateErrorBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	end := maxBytes - len(ellipsis)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + ellipsis
}

// sanitizeErrorMessage redacts absolute host paths and credential-like tokens
// while preserving relative configuration hints (e.g. .engram/config.json),
// and bounds the result to maxMCPErrorBytes on a valid UTF-8 rune boundary.
func sanitizeErrorMessage(msg string) string {
	s := windowsPathPattern.ReplaceAllString(msg, "${1}<redacted-path>")
	s = posixPathPattern.ReplaceAllString(s, "<redacted-path>")
	s = secretLeakPattern.ReplaceAllString(s, "<redacted>")
	return truncateErrorBytes(s, maxMCPErrorBytes)
}

// toolStoreError formats store/infrastructure errors as structured errorWithMeta
// envelopes and sanitizes all other error strings before returning them to MCP clients.
func toolStoreError(prefix string, err error) *mcp.CallToolResult {
	code, retryable, safeMsg := classifyStoreError(err)
	if isInfraErrorCode(code) {
		msg := safeMsg
		if prefix != "" {
			msg = prefix + ": " + safeMsg
		}
		res := errorWithMeta(code, truncateErrorBytes(msg, maxMCPErrorBytes), nil)
		addErrorMetadata(res, map[string]any{"retryable": retryable})
		return res
	}
	msg := err.Error()
	if prefix != "" {
		msg = prefix + ": " + msg
	}
	return mcp.NewToolResultError(sanitizeErrorMessage(msg))
}
