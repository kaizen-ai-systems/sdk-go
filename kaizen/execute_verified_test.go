package kaizen

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

const verifiedSQL = "SELECT amount, note FROM invoices"
const prepareSQL = "prepare " + verifiedSQL
const timeoutQuery = "SELECT pg_catalog.set_config('statement_timeout', $1, true)"
const settingQuery = "SELECT pg_catalog.set_config($1, $2, true)"

type verifiedDB struct {
	driver.Conn
	calls   [][]any
	fail    string
	failure error  // of fail, if not its own text
	onRun   func() // runs before the prepared statement does
	columns []string
	types   []string
	rows    [][]driver.Value
}

func (d *verifiedDB) Driver() driver.Driver                        { return nil }
func (d *verifiedDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d *verifiedDB) Close() error                                 { return nil }
func (d *verifiedDB) record(query string, args ...driver.NamedValue) error {
	call := []any{query}
	for _, arg := range args {
		call = append(call, arg.Value)
	}
	d.calls = append(d.calls, call)
	if d.fail == query {
		if d.failure != nil {
			return d.failure
		}
		return errors.New(query)
	}
	return nil
}
func (d *verifiedDB) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !opts.ReadOnly {
		return nil, errors.New("expected read only")
	}
	return d, d.record("begin")
}
func (d *verifiedDB) Commit() error   { return d.record("commit") }
func (d *verifiedDB) Rollback() error { d.record("rollback"); return errors.New("rollback failed") }
func (d *verifiedDB) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), d.record(q, args...)
}
func (d *verifiedDB) PrepareContext(_ context.Context, q string) (driver.Stmt, error) {
	return &verifiedStmt{db: d, query: q}, d.record("prepare " + q)
}

type verifiedStmt struct {
	driver.Stmt
	db    *verifiedDB
	query string
}

func (s *verifiedStmt) NumInput() int { return 0 }
func (s *verifiedStmt) Close() error  { return s.db.record("close stmt") }
func (s *verifiedStmt) QueryContext(_ context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.db.onRun != nil {
		s.db.onRun()
	}
	return &verifiedRows{s.db}, s.db.record(s.query, args...)
}

type verifiedRows struct{ db *verifiedDB }

func (r *verifiedRows) Columns() []string {
	if r.db.columns != nil {
		return r.db.columns
	}
	return []string{"amount", "note"}
}
func (r *verifiedRows) ColumnTypeDatabaseTypeName(i int) string {
	if r.db.types == nil {
		return ""
	}
	return r.db.types[i]
}
func (r *verifiedRows) Close() error { return r.db.record("close") }
func (r *verifiedRows) Next(dest []driver.Value) error {
	if r.db.fail == "next" {
		if r.db.failure != nil {
			return r.db.failure
		}
		return errors.New("next")
	}
	if len(r.db.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.db.rows[0])
	r.db.rows = r.db.rows[1:]
	return nil
}

func verifiedReply() *AkumaInteractiveQueryResponse {
	// One terminator and outer whitespace are dropped before execution.
	return &AkumaInteractiveQueryResponse{Status: "completed", Result: &AkumaQueryResponse{SQL: " " + verifiedSQL + " ;\n"},
		TenantScope: &AkumaTenantScopeReceipt{Mode: "column_ast", Checker: "sql_parser_pg", Verified: true, ScopedTables: 1}}
}

func TestExecuteVerified(t *testing.T) {
	for _, tc := range []struct {
		timeout     time.Duration
		ms, setting string
	}{
		{0, "5000ms", ""}, {time.Millisecond, "1ms", "app.tenant"}, {5 * time.Minute, "300000ms", "app.tenant"},
	} {
		d := &verifiedDB{}
		want := []map[string]any{}
		opts := ExecuteVerifiedOptions{TenantID: "  a'b ", Timeout: tc.timeout, RLSSetting: tc.setting}
		calls := [][]any{{"begin"}, {timeoutQuery, tc.ms}}
		reply := verifiedReply()
		if tc.setting != "" {
			reply.TenantScope.Mode = "schema_per_tenant"
			reply.TenantScope.ScopedTables = 0
			reply.TenantScope.SharedReferenceTables = 1
			d.rows = [][]driver.Value{{[]byte("10.50"), nil}, {int64(2), "paid"}}
			want = []map[string]any{{"amount": "10.50", "note": nil}, {"amount": int64(2), "note": "paid"}}
			calls = append(calls, []any{settingQuery, "app.tenant", "  a'b "})
		}
		calls = append(calls, []any{prepareSQL}, []any{verifiedSQL}, []any{"close"}, []any{"close stmt"}, []any{"commit"})
		db := sql.OpenDB(d)
		got, err := new(AkumaClient).ExecuteVerified(context.Background(), db, reply, opts)
		db.Close()
		if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(d.calls, calls) {
			t.Fatalf("rows %#v, calls %#v, error %v", got, d.calls, err)
		}
	}
}

func TestExecuteVerifiedRollback(t *testing.T) {
	for _, fail := range []string{timeoutQuery, settingQuery, prepareSQL, verifiedSQL, "next", "close", "close stmt", "commit"} {
		d := &verifiedDB{fail: fail}
		db := sql.OpenDB(d)
		got, err := new(AkumaClient).ExecuteVerified(context.Background(), db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a", RLSSetting: "app.t"})
		db.Close()
		last := "rollback"
		if fail == "commit" {
			last = "ROLLBACK" // A statement: for the driver the transaction ended with COMMIT.
		}
		if got != nil || err == nil || err.Error() != fail || d.calls[len(d.calls)-1][0] != last {
			t.Fatalf("failure %q: %v, %v", fail, d.calls, err)
		}
	}
}

func TestExecuteVerifiedDuplicateColumns(t *testing.T) {
	d := &verifiedDB{columns: []string{"id", "total", "id"}, rows: [][]driver.Value{{int64(1), int64(5), int64(2)}}}
	db := sql.OpenDB(d)
	defer db.Close()
	got, err := new(AkumaClient).ExecuteVerified(context.Background(), db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
	var k *KaizenError
	if got != nil || !errors.As(err, &k) || k.Code != "INVALID_RESPONSE" || d.calls[len(d.calls)-1][0] != "rollback" {
		t.Fatalf("rows %v, calls %v, error %v", got, d.calls, err)
	}
}

func TestExecuteVerifiedBinary(t *testing.T) {
	ascii, binary := []byte("abc"), []byte{0xff, 0x00}
	d := &verifiedDB{columns: []string{"doc", "lower", "amount", "unknown"}, types: []string{"BYTEA", "bytea", "NUMERIC", ""},
		rows: [][]driver.Value{{ascii, binary, []byte("10.50"), binary}, {nil, []byte{}, []byte("1"), []byte("é")}}}
	db := sql.OpenDB(d)
	defer db.Close()
	got, err := new(AkumaClient).ExecuteVerified(context.Background(), db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
	// The driver may reuse its buffers once the rows are closed.
	ascii[0], binary[0] = 'X', 'X'
	want := []map[string]any{
		{"doc": []byte("abc"), "lower": []byte{0xff, 0x00}, "amount": "10.50", "unknown": []byte{0xff, 0x00}},
		{"doc": nil, "lower": []byte{}, "amount": "1", "unknown": "é"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("rows %#v, error %v", got, err)
	}
}

func TestExecuteVerifiedArmed(t *testing.T) {
	d := &verifiedDB{}
	db := sql.OpenDB(d)
	defer db.Close()
	reply := verifiedReply()
	reply.TenantScope.Mode, reply.TenantScope.Checker, reply.TenantScope.RLSArmed = "column_ast_and_rls", "sql_parser_pg+db_txn", true
	_, err := new(AkumaClient).ExecuteVerified(context.Background(), db, reply, ExecuteVerifiedOptions{TenantID: "a"})
	var k *KaizenError
	if !errors.As(err, &k) || k.Code != "INVALID_REQUEST" || len(d.calls) != 0 {
		t.Fatalf("armed reply without RLSSetting: %v, %v", d.calls, err)
	}
	if _, err := new(AkumaClient).ExecuteVerified(context.Background(), db, reply, ExecuteVerifiedOptions{TenantID: "a", RLSSetting: "app.t"}); err != nil {
		t.Fatal(err)
	}
}

func TestExecuteVerifiedRefusals(t *testing.T) {
	d := &verifiedDB{}
	db := sql.OpenDB(d)
	defer db.Close()
	refuse := func(b SQLTxBeginner, r *AkumaInteractiveQueryResponse, o ExecuteVerifiedOptions) {
		t.Helper()
		_, err := new(AkumaClient).ExecuteVerified(context.Background(), b, r, o)
		var k *KaizenError
		if !errors.As(err, &k) || k.Code != "INVALID_REQUEST" || len(d.calls) != 0 {
			t.Fatalf("unexpected execution %v, %v", d.calls, err)
		}
	}
	o := ExecuteVerifiedOptions{TenantID: "a"}
	refuse(nil, verifiedReply(), o)
	refuse((*sql.DB)(nil), verifiedReply(), o)
	refuse((*sql.Conn)(nil), verifiedReply(), o)
	refuse(db, nil, o)
	for _, status := range []AkumaInteractiveQueryStatus{"abstained", "needs_clarification", "rejected", "unknown"} {
		r := verifiedReply()
		r.Status = status
		refuse(db, r, o)
	}
	for _, mutate := range []func(*AkumaInteractiveQueryResponse){
		func(r *AkumaInteractiveQueryResponse) { r.Code = "err" },
		func(r *AkumaInteractiveQueryResponse) { r.Result = nil },
		func(r *AkumaInteractiveQueryResponse) { r.Result.Error = "err" },
		func(r *AkumaInteractiveQueryResponse) { r.Result.SQL = "" },
		func(r *AkumaInteractiveQueryResponse) { r.Result.SQL = "  " },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope = nil },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.Verified = false },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.Mode = "bad" },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.Checker = "bad" },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.RLSArmed = true },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.Mode = "column_ast_and_rls" },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.ScopedTables = 0 },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.ScopedTables = -1 },
		func(r *AkumaInteractiveQueryResponse) { r.TenantScope.SharedReferenceTables = -1 },
	} {
		r := verifiedReply()
		mutate(r)
		refuse(db, r, o)
	}
	for _, text := range []string{";", verifiedSQL + ";;", verifiedSQL + "; ;", "COMMIT; DELETE FROM invoices",
		"COMMIT; DELETE FROM invoices;", "SELECT ';' AS id"} {
		r := verifiedReply()
		r.Result.SQL = text
		refuse(db, r, o)
	}
	for _, id := range []string{"", " \t", "a\x00b"} {
		refuse(db, verifiedReply(), ExecuteVerifiedOptions{TenantID: id})
	}
	for _, setting := range []string{"app.t';--", "a", "A.b", "a.b\n", "app." + strings.Repeat("x", 64)} {
		refuse(db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a", RLSSetting: setting})
	}
	for _, timeout := range []time.Duration{-1, 1, 1500 * time.Microsecond, 5*time.Minute + time.Millisecond} {
		refuse(db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a", Timeout: timeout})
	}
}
