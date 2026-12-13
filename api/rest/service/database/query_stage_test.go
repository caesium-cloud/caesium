package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
)

func TestQueryStageVocabulary(t *testing.T) {
	secret := errors.New("driver: password=secret dsn=postgres://user:secret@db/app SELECT secret FROM users")
	if got := QueryStage(nil); got != "" {
		t.Fatalf("nil stage = %q", got)
	}
	if got := QueryStage(secret); got != "" {
		t.Fatalf("unstaged error stage = %q", got)
	}

	for _, stage := range []string{
		queryStageConnection,
		queryStageGuard,
		queryStageExecute,
		queryStageColumns,
		queryStageScan,
		queryStageCleanup,
	} {
		err := withQueryStage(stage, secret)
		if got := QueryStage(err); got != stage {
			t.Fatalf("stage %s = %q", stage, got)
		}
		if got := QueryStage(fmt.Errorf("inspect: %w", err)); got != stage {
			t.Fatalf("wrapped stage %s = %q", stage, got)
		}
		if !errors.Is(err, secret) {
			t.Fatal("staged error lost the driver error")
		}
		if err.Error() != secret.Error() {
			t.Fatalf("staged error text = %q", err.Error())
		}
	}

	if got := QueryStage(withQueryStage("rows", secret)); got != "" {
		t.Fatalf("unknown stage = %q", got)
	}
	if got := withQueryStage(queryStageScan, nil); got != nil {
		t.Fatalf("nil wrap = %v", got)
	}

	first := withQueryStage(queryStageExecute, secret)
	if got := QueryStage(withQueryStage(queryStageCleanup, first)); got != queryStageExecute {
		t.Fatalf("rewrapped stage = %q", got)
	}
}

func TestFailedQueryMessageKeepsDriverTextOffTheBody(t *testing.T) {
	secret := errors.New("driver: password=secret SELECT token FROM credentials")
	if got := FailedQueryMessage(secret); got != "failed to execute query" {
		t.Fatalf("unstaged message = %q", got)
	}
	if strings.Contains(FailedQueryMessage(secret), "secret") || strings.Contains(FailedQueryMessage(secret), "SELECT") {
		t.Fatal("unstaged message copied driver text")
	}

	for _, stage := range []string{
		queryStageConnection,
		queryStageGuard,
		queryStageExecute,
		queryStageColumns,
		queryStageScan,
		queryStageCleanup,
	} {
		got := FailedQueryMessage(withQueryStage(stage, secret))
		want := "failed to execute query (" + stage + ")"
		if got != want {
			t.Fatalf("message = %q, want %q", got, want)
		}
		if strings.Contains(got, "secret") || strings.Contains(got, "SELECT") || strings.Contains(got, "password") {
			t.Fatalf("message copied driver text: %q", got)
		}
	}

	if got := FailedQueryMessage(withQueryStage("rows", secret)); got != "failed to execute query" {
		t.Fatalf("unknown stage message = %q", got)
	}
}

func TestFailedQueryMessageClassifiesOnlyKnownCauses(t *testing.T) {
	for _, tc := range []struct {
		cause  error
		suffix string
	}{
		{context.Canceled, ":canceled"},
		{context.DeadlineExceeded, ":deadline"},
		{driver.ErrBadConn, ":bad_connection"},
		{sql.ErrConnDone, ":closed_connection"},
		{dqlitedriver.Error{Code: 517, Message: "SELECT secret"}, ":dqlite_517"},
		{errors.New("database is locked SELECT secret"), ""},
	} {
		err := withQueryStage(queryStageGuard, fmt.Errorf("dsn=secret: %w", tc.cause))
		if got, want := FailedQueryMessage(err), "failed to execute query (guard"+tc.suffix+")"; got != want {
			t.Errorf("message = %q, want %q", got, want)
		}
	}
}
