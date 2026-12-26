package usecases

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestSanitizeErrLogRedaction(t *testing.T) {
	assertRedacted(t, func(logger *slog.Logger, err error) {
		logger.Error("background job failed", "error", sanitizeErr(err))
	})
}

// assertRedacted runs sink on an error quoting a database value and checks
// what it logged: the SQLSTATE stays, the value does not.
func assertRedacted(t *testing.T, sink func(*slog.Logger, error)) {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)

	sink(logger, fmt.Errorf("save: %w", &pgconn.PgError{Code: "22P02", Message: `invalid input syntax: "s3cret-value"`}))

	if out := buf.String(); strings.Contains(out, "s3cret-value") || !strings.Contains(out, "22P02") {
		t.Fatalf("log line is not redacted: %q", out)
	}
}
