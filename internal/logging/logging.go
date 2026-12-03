// Package logging builds the structured JSON logger. Never log book text:
// use TextAttrs to log a sentence by hash and length only.
package logging

import (
	"crypto/sha1" //nolint:gosec // SHA-1 matches the app's cache key; not used for security
	"encoding/hex"
	"io"
	"log/slog"
	"strings"
)

// New returns a JSON logger at the given level ("debug", "info", "warn", "error").
func New(w io.Writer, level string) *slog.Logger {
	var l slog.Level
	switch strings.ToLower(level) {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l}))
}

// TextAttrs describes a text without revealing it.
func TextAttrs(text string) slog.Attr {
	sum := sha1.Sum([]byte(text)) //nolint:gosec // see import
	return slog.Group("text",
		slog.String("sha1", hex.EncodeToString(sum[:])),
		slog.Int("len", len(text)),
	)
}
