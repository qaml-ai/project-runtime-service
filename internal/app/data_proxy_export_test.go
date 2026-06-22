package app

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	_ "modernc.org/sqlite"
)

func openExportTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "export.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER, name TEXT, amount REAL)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO t (id, name, amount) VALUES (1,'a',1.5),(2,'b',2.5),(3,NULL,3.5)`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return db
}

type exportRow struct {
	ID     *int64   `parquet:"id,optional"`
	Name   *string  `parquet:"name,optional"`
	Amount *float64 `parquet:"amount,optional"`
}

func readExportParquet(t *testing.T, body []byte) []exportRow {
	t.Helper()
	rows, err := parquet.Read[exportRow](bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("parse parquet: %v", err)
	}
	return rows
}

func TestStreamSQLExportParquet(t *testing.T) {
	db := openExportTestDB(t)
	rec := httptest.NewRecorder()

	started, err := streamSQLExportParquet(
		context.Background(), db, rec,
		`SELECT id, name, amount FROM t ORDER BY id`, nil, 10*time.Second,
	)
	if err != nil {
		t.Fatalf("export err: %v", err)
	}
	if !started {
		t.Fatalf("expected started=true for a successful export")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.apache.parquet" {
		t.Fatalf("content-type = %q, want application/vnd.apache.parquet", ct)
	}

	rows := readExportParquet(t, rec.Body.Bytes())
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	// Typed columns: id is int64, amount is float64.
	if rows[0].ID == nil || *rows[0].ID != 1 {
		t.Fatalf("row0 id = %v, want 1", rows[0].ID)
	}
	if rows[0].Amount == nil || *rows[0].Amount != 1.5 {
		t.Fatalf("row0 amount = %v, want 1.5", rows[0].Amount)
	}
	if rows[0].Name == nil || *rows[0].Name != "a" {
		t.Fatalf("row0 name = %v, want a", rows[0].Name)
	}
	// NULLs are preserved as nulls, not coerced.
	if rows[2].Name != nil {
		t.Fatalf("row2 name = %v, want NULL", *rows[2].Name)
	}
	if rows[2].ID == nil || *rows[2].ID != 3 {
		t.Fatalf("row2 id = %v, want 3", rows[2].ID)
	}
}

func TestStreamSQLExportParquetEmptyResult(t *testing.T) {
	db := openExportTestDB(t)
	rec := httptest.NewRecorder()

	// An empty result still produces a valid, typed (zero-row) Parquet file —
	// that's a useful output for DuckDB, so started=true.
	started, err := streamSQLExportParquet(
		context.Background(), db, rec,
		`SELECT id, name, amount FROM t WHERE id < 0`, nil, 10*time.Second,
	)
	if err != nil {
		t.Fatalf("export err: %v", err)
	}
	if !started {
		t.Fatalf("expected started=true (a valid empty Parquet file is written)")
	}
	rows := readExportParquet(t, rec.Body.Bytes())
	if len(rows) != 0 {
		t.Fatalf("got %d rows, want 0", len(rows))
	}
}

func TestDataProxyExportRouting(t *testing.T) {
	handler := NewDataProxyHandler(DefaultDataProxyHandlerConfig())

	// Each /export path must dispatch to its export handler. Invalid JSON proves
	// we reached the handler (400) rather than the router rejecting the path
	// (404) or the method (405).
	for _, path := range []string{
		"/data-proxy/mysql/export",
		"/data-proxy/postgres/export",
		"/data-proxy/mssql/export",
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{"))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s: got %d, want 400 (route should reach the export handler)", path, rec.Code)
		}
	}

	// A GET to an export path is not allowed.
	req := httptest.NewRequest(http.MethodGet, "/data-proxy/mysql/export", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET export path: got %d, want 405", rec.Code)
	}
}

func TestStreamSQLExportParquetBadQueryNotStarted(t *testing.T) {
	db := openExportTestDB(t)
	rec := httptest.NewRecorder()

	started, err := streamSQLExportParquet(
		context.Background(), db, rec,
		`SELECT * FROM does_not_exist`, nil, 10*time.Second,
	)
	if err == nil {
		t.Fatalf("expected an error for a bad query")
	}
	// started must be false so the caller can still emit a structured error
	// response (headers not yet sent).
	if started {
		t.Fatalf("expected started=false on a pre-stream failure")
	}
}
