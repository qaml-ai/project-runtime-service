package app

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
)

// byteTrackingWriter records whether any byte has been written downstream, so a
// streamer can report "started" precisely (the Parquet writer buffers row groups
// in memory and only writes to w on flush/close, so a row counter would lie).
type byteTrackingWriter struct {
	w       io.Writer
	written bool
}

func (b *byteTrackingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		b.written = true
	}
	return b.w.Write(p)
}

// Streaming Parquet export.
//
// `/export` runs a read-only query and streams the FULL result set as an Apache
// Parquet file (Snappy-compressed), with no response-size cap. This is the bulk-
// extract path the warehouse tier stages to R2 and reads with DuckDB. Parquet is
// columnar + typed, so DuckDB scans/joins it far more cheaply than NDJSON, and
// the body is piped straight through the Worker to R2 without buffering. Export
// is always read-only (wrapped in a rolled-back read transaction) and uses a
// more generous timeout than a point query.

// parquetColumnKind is the Parquet physical type a SQL column maps to.
type parquetColumnKind int

const (
	parquetKindString parquetColumnKind = iota
	parquetKindInt64
	parquetKindFloat64
	parquetKindBool
)

// parquetExportRowGroupSize bounds the rows buffered per Parquet row group so a
// huge export never holds the whole result set in memory: we Flush (close the
// current row group) every this-many rows.
const parquetExportRowGroupSize = 50_000

// parquetKindForColumn picks a Parquet physical type for a SQL column. It only
// promotes to a native numeric/bool type when the database type name is
// unambiguous; everything else — DECIMAL/NUMERIC/MONEY (to avoid precision
// loss), BIT (ambiguous across engines), dates/timestamps/uuid/json/blob — is
// stored as a UTF8 string for DuckDB to CAST as needed.
func parquetKindForColumn(ct *sql.ColumnType) parquetColumnKind {
	name := strings.ToUpper(ct.DatabaseTypeName())
	switch {
	case name == "":
		return parquetKindString
	case name == "BOOL" || name == "BOOLEAN":
		return parquetKindBool
	case strings.Contains(name, "UNSIGNED") && strings.Contains(name, "BIGINT"):
		// uint64 can exceed int64; keep as string to avoid overflow.
		return parquetKindString
	case strings.Contains(name, "INT") || strings.Contains(name, "SERIAL"):
		// INT, INTEGER, BIGINT, SMALLINT, TINYINT, MEDIUMINT, INT2/4/8, *SERIAL.
		return parquetKindInt64
	case name == "REAL" || strings.Contains(name, "FLOAT") || strings.Contains(name, "DOUBLE"):
		return parquetKindFloat64
	default:
		return parquetKindString
	}
}

func parquetNodeForKind(kind parquetColumnKind) parquet.Node {
	switch kind {
	case parquetKindInt64:
		return parquet.Optional(parquet.Int(64))
	case parquetKindFloat64:
		return parquet.Optional(parquet.Leaf(parquet.DoubleType))
	case parquetKindBool:
		return parquet.Optional(parquet.Leaf(parquet.BooleanType))
	default:
		return parquet.Optional(parquet.String())
	}
}

// streamSQLExportParquet runs query inside a rolled-back read transaction and
// streams the result set to w as a Parquet file. It returns started=true once
// any byte of the body may have been written, so the caller knows whether it can
// still emit a structured error (headers not yet sent) or must only log.
func streamSQLExportParquet(
	ctx context.Context,
	db *sql.DB,
	w http.ResponseWriter,
	query string,
	args []any,
	timeout time.Duration,
) (started bool, err error) {
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tx, err := beginReadTransaction(func(opts *sql.TxOptions) (*sql.Tx, error) {
		return db.BeginTx(queryCtx, opts)
	})
	if err != nil {
		return false, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	rows, err := tx.QueryContext(queryCtx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return false, err
	}
	columnTypes, err := rows.ColumnTypes()
	if err != nil {
		return false, err
	}

	// Build the Parquet schema (one optional, typed leaf per column).
	group := make(parquet.Group, len(columns))
	kinds := make([]parquetColumnKind, len(columns))
	for i, name := range columns {
		kinds[i] = parquetKindForColumn(columnTypes[i])
		group[name] = parquetNodeForKind(kinds[i])
	}
	schema := parquet.NewSchema("export", group)

	// parquet.Group orders leaves by name, so map each column to its leaf index.
	leafIndexByName := make(map[string]int, len(columns))
	for idx, path := range schema.Columns() {
		leafIndexByName[path[len(path)-1]] = idx
	}

	w.Header().Set("Content-Type", "application/vnd.apache.parquet")
	tracker := &byteTrackingWriter{w: w}
	pw := parquet.NewWriter(tracker, schema, parquet.Compression(&parquet.Snappy))

	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}

	batch := make([]parquet.Row, 0, 1024)
	sinceFlush := 0
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		if _, werr := pw.WriteRows(batch); werr != nil {
			return werr
		}
		batch = batch[:0]
		return nil
	}

	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return tracker.written, err
		}
		row := make(parquet.Row, len(columns))
		for i, name := range columns {
			ci := leafIndexByName[name]
			val, cerr := parquetValue(kinds[i], values[i], ci)
			if cerr != nil {
				return tracker.written, cerr
			}
			row[ci] = val
		}
		batch = append(batch, row)
		if len(batch) >= 1024 {
			if err := flushBatch(); err != nil {
				return tracker.written, err
			}
		}
		sinceFlush++
		if sinceFlush >= parquetExportRowGroupSize {
			if err := flushBatch(); err != nil {
				return tracker.written, err
			}
			if err := pw.Flush(); err != nil { // close the current row group
				return tracker.written, err
			}
			sinceFlush = 0
		}
	}
	if err := rows.Err(); err != nil {
		return tracker.written, err
	}
	if err := flushBatch(); err != nil {
		return tracker.written, err
	}
	// Close writes the Parquet footer; a valid file (even with zero rows) exists
	// on the wire once it succeeds.
	if err := pw.Close(); err != nil {
		return tracker.written, err
	}
	return tracker.written, nil
}

// parquetValue coerces a scanned SQL value into a parquet.Value for the column's
// target kind, with the correct definition level (null vs present) and column
// index. SQL guarantees a column has one type, so coercion either succeeds or is
// a genuine error worth surfacing.
func parquetValue(kind parquetColumnKind, raw any, columnIndex int) (parquet.Value, error) {
	if raw == nil {
		return parquet.ValueOf(nil).Level(0, 0, columnIndex), nil
	}
	switch kind {
	case parquetKindInt64:
		n, ok := toInt64(raw)
		if !ok {
			return parquet.Value{}, fmt.Errorf("export: cannot convert %T to int64", raw)
		}
		return parquet.ValueOf(n).Level(0, 1, columnIndex), nil
	case parquetKindFloat64:
		f, ok := toFloat64(raw)
		if !ok {
			return parquet.Value{}, fmt.Errorf("export: cannot convert %T to float64", raw)
		}
		return parquet.ValueOf(f).Level(0, 1, columnIndex), nil
	case parquetKindBool:
		b, ok := toBool(raw)
		if !ok {
			return parquet.Value{}, fmt.Errorf("export: cannot convert %T to bool", raw)
		}
		return parquet.ValueOf(b).Level(0, 1, columnIndex), nil
	default:
		return parquet.ValueOf(toStringValue(raw)).Level(0, 1, columnIndex), nil
	}
}

func toInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, true
	case int32:
		return int64(v), true
	case int16:
		return int64(v), true
	case int8:
		return int64(v), true
	case int:
		return int64(v), true
	case uint32:
		return int64(v), true
	case uint64:
		return int64(v), true
	case float64:
		return int64(v), true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case []byte:
		return parseInt64(string(v))
	case string:
		return parseInt64(v)
	}
	return 0, false
}

func parseInt64(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int64(f), true
	}
	return 0, false
}

func toFloat64(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case []byte:
		return parseFloat64(string(v))
	case string:
		return parseFloat64(v)
	}
	return 0, false
}

func parseFloat64(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f, true
	}
	return 0, false
}

func toBool(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case int64:
		return v != 0, true
	case []byte:
		return parseBool(string(v))
	case string:
		return parseBool(v)
	}
	return false, false
}

func parseBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "t", "yes", "y":
		return true, true
	case "0", "false", "f", "no", "n", "":
		return false, true
	}
	return false, false
}

func toStringValue(raw any) string {
	switch v := raw.(type) {
	case nil:
		return ""
	case []byte:
		return string(v)
	case string:
		return v
	case time.Time:
		return v.Format(time.RFC3339Nano)
	case bool:
		if v {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprintf("%v", v)
	}
}
