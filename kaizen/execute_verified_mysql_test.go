package kaizen

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

const mysqlVerifiedSQL = "SELECT i.id, i.note FROM `billing`.`invoices` i WHERE i.tenant_id = CAST('a--b#\"@x' AS BINARY)"

// mysqlVerifiedDB answers the runner's session statements and records every call.
type mysqlVerifiedDB struct {
	verifiedDB
	version, mode, charset string
	connection             string // character_set_connection, if not charset
	saved                  driver.Value
	failures               map[string]error
	closed                 int
}

func (d *mysqlVerifiedDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d *mysqlVerifiedDB) Close() error                                 { d.closed++; return nil }
func (d *mysqlVerifiedDB) ExecContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	d.calls = append(d.calls, []any{q})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return driver.RowsAffected(0), d.failures[q]
}
func (d *mysqlVerifiedDB) PrepareContext(_ context.Context, q string) (driver.Stmt, error) {
	d.calls = append(d.calls, []any{q})
	return &verifiedStmt{db: &verifiedDB{columns: d.columns, types: d.types, rows: d.rows, fail: d.fail}, query: q}, d.failures[q]
}
func (d *mysqlVerifiedDB) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	d.calls = append(d.calls, []any{q})
	if q == "SELECT VERSION()" {
		return &verifiedRows{&verifiedDB{columns: []string{"v"}, rows: [][]driver.Value{{[]byte(d.version)}}}}, d.failures[q]
	}
	connection := d.connection
	if connection == "" {
		connection = d.charset
	}
	return &verifiedRows{&verifiedDB{columns: []string{"m", "c", "n", "t"}, rows: [][]driver.Value{{d.mode, d.charset, connection, d.saved}}}}, d.failures[q]
}

func mysqlVerifiedReply() *AkumaInteractiveQueryResponse {
	r := verifiedReply()
	r.Result.SQL, r.TenantScope.Checker = " "+mysqlVerifiedSQL+" ;\n", "sql_parser_mysql"
	return r
}

func mysqlVerifiedCalls(name, limit, saved string) [][]any {
	return [][]any{{"SELECT VERSION()"}, {"SELECT @@session.sql_mode, @@character_set_client, @@character_set_connection, @@session." + name},
		{"SET TRANSACTION READ ONLY"}, {"START TRANSACTION READ ONLY"}, {"SET SESSION " + name + " = " + limit},
		{mysqlVerifiedSQL}, {"ROLLBACK"}, {"SET SESSION " + name + " = " + saved}}
}

// txOnly hides Conn, which *sql.DB also has. txAndConn has both.
type txOnly struct{ SQLTxBeginner }
type txAndConn struct {
	SQLTxBeginner
	SQLConnProvider
}

func TestExecuteVerifiedMySQL(t *testing.T) {
	for _, tc := range []struct {
		version      string
		saved        driver.Value
		timeout      time.Duration
		limit, reset string
	}{
		{"8.0.46", int64(0), 0, "5000", "0"},
		{"8.4.3", []byte("900"), 1234 * time.Millisecond, "900", "900"},
		{"8.0.mysql_aurora.3.08.0", int64(60000), 1234 * time.Millisecond, "1234", "60000"},
		{"9.1.0", int64(4294967295), 5 * time.Minute, "300000", "4294967295"},
		{"11.4.14-MariaDB-log", float64(0), 0, "5.000000", "0.000000"},
		{"10.6.20-MariaDB", float64(0.000001), time.Millisecond, "0.000001", "0.000001"},
		{"5.5.5-10.11.6-MariaDB", []byte("30.500000"), 1234 * time.Millisecond, "1.234000", "30.500000"},
	} {
		name := "max_execution_time"
		if strings.Contains(tc.version, "MariaDB") {
			name = "max_statement_time"
		}
		d := &mysqlVerifiedDB{version: tc.version, charset: "utf8mb4", mode: "ANSI_QUOTES,IGNORE_SPACE,NO_BACKSLASH_ESCAPES", saved: tc.saved}
		d.columns, d.types = []string{"doc", "bits", "blob", "amount"}, []string{"VARBINARY", "BIT", "BLOB", "DECIMAL"}
		d.rows = [][]driver.Value{{[]byte("abc"), []byte{1}, nil, []byte("10.50")}}
		db := sql.OpenDB(d)
		opts := ExecuteVerifiedOptions{TenantID: "a--b", Timeout: tc.timeout}
		got, err := new(AkumaClient).ExecuteVerified(context.Background(), db, mysqlVerifiedReply(), opts)
		want := []map[string]any{{"doc": []byte("abc"), "bits": []byte{1}, "blob": nil, "amount": "10.50"}}
		if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(d.calls, mysqlVerifiedCalls(name, tc.limit, tc.reset)) || d.closed != 0 {
			t.Fatalf("%s: rows %#v, calls %q, closed %d, error %v", tc.version, got, d.calls, d.closed, err)
		}
		// An idle *sql.Conn stays with its owner.
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		d.calls = nil
		if _, err := new(AkumaClient).ExecuteVerified(context.Background(), conn, mysqlVerifiedReply(), opts); err != nil || len(d.calls) != 8 {
			t.Fatalf("*sql.Conn: %q, %v", d.calls, err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("runner closed the caller's connection: %v", err)
		}
		// A caller's own type gives its connection back to the pool.
		d.calls = nil
		if _, err := new(AkumaClient).ExecuteVerified(context.Background(), txAndConn{txOnly{db}, db}, mysqlVerifiedReply(), opts); err != nil || len(d.calls) != 8 || db.Stats().InUse != 0 {
			t.Fatalf("SQLConnProvider: %q, %v", d.calls, err)
		}
		db.Close()
	}
}

func TestExecuteVerifiedMySQLCleanup(t *testing.T) {
	const start, limit, reset = "START TRANSACTION READ ONLY", "SET SESSION max_execution_time = 5000", "SET SESSION max_execution_time = 0"
	failed, cleanup := errors.New("Error 3024 (HY000): query failed"), errors.New("cleanup failed")
	for _, tc := range []struct {
		name     string
		failures map[string]error
		want     error
		closed   int
	}{
		{"query", map[string]error{mysqlVerifiedSQL: failed}, failed, 0},
		{"start", map[string]error{start: failed}, failed, 0},
		{"timeout", map[string]error{limit: failed}, failed, 0},
		{"set transaction", map[string]error{"SET TRANSACTION READ ONLY": failed}, failed, 1},
		{"query and rollback", map[string]error{mysqlVerifiedSQL: failed, "ROLLBACK": cleanup}, failed, 1},
		{"query and restore", map[string]error{mysqlVerifiedSQL: failed, reset: cleanup}, failed, 1},
		{"rollback", map[string]error{"ROLLBACK": cleanup}, cleanup, 1},
		{"restore", map[string]error{reset: cleanup}, cleanup, 1},
	} {
		d := &mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(0), failures: tc.failures}
		db := sql.OpenDB(d)
		got, err := new(AkumaClient).ExecuteVerified(context.Background(), db, mysqlVerifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
		if got != nil || !errors.Is(err, tc.want) || d.closed != tc.closed {
			t.Errorf("%s: rows %v, error %v, closed %d", tc.name, got, err, d.closed)
		}
		if last := d.calls[len(d.calls)-1][0]; tc.closed == 0 && last != reset {
			t.Errorf("%s: ended with %q", tc.name, last)
		}
		db.Close()
	}

	// Another caller's transaction is neither committed, rolled back nor closed.
	d := &mysqlVerifiedDB{version: "11.4.14-MariaDB", charset: "utf8mb4", saved: float64(0), failures: map[string]error{
		"SET TRANSACTION READ ONLY": errors.New("Error 1568 (25001): Transaction characteristics can't be changed while a transaction is in progress")}}
	db := sql.OpenDB(d)
	defer db.Close()
	_, err := new(AkumaClient).ExecuteVerified(context.Background(), db, mysqlVerifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
	var k *KaizenError
	if !errors.As(err, &k) || k.Code != "INVALID_REQUEST" || len(d.calls) != 3 || d.closed != 0 {
		t.Fatalf("open transaction: %q, closed %d, %v", d.calls, d.closed, err)
	}
	// Cleanup runs after a failure that comes from the rows, too. MySQL allows
	// SELECT 1 AS id, 2 AS id, which a map cannot hold.
	d = &mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(0)}
	d.columns = []string{"id", "id"}
	dup := sql.OpenDB(d)
	defer dup.Close()
	_, err = new(AkumaClient).ExecuteVerified(context.Background(), dup, mysqlVerifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
	if !errors.As(err, &k) || k.Code != "INVALID_RESPONSE" || d.calls[len(d.calls)-1][0] != reset || d.closed != 0 {
		t.Fatalf("duplicate columns: %q, closed %d, %v", d.calls, d.closed, err)
	}
}

func TestExecuteVerifiedMySQLRefusals(t *testing.T) {
	refuse := func(d *mysqlVerifiedDB, wrap func(*sql.DB) SQLTxBeginner, r *AkumaInteractiveQueryResponse, o ExecuteVerifiedOptions, calls int) {
		t.Helper()
		db := sql.OpenDB(d)
		defer db.Close()
		_, err := new(AkumaClient).ExecuteVerified(context.Background(), wrap(db), r, o)
		var k *KaizenError
		if !errors.As(err, &k) || k.Code != "INVALID_REQUEST" || len(d.calls) != calls || d.closed != 0 {
			t.Fatalf("calls %q, closed %d, error %v", d.calls, d.closed, err)
		}
	}
	direct, o := func(db *sql.DB) SQLTxBeginner { return db }, ExecuteVerifiedOptions{TenantID: "a"}
	refuse(&mysqlVerifiedDB{}, func(db *sql.DB) SQLTxBeginner { return txOnly{db} }, mysqlVerifiedReply(), o, 0)
	refuse(&mysqlVerifiedDB{}, direct, mysqlVerifiedReply(), ExecuteVerifiedOptions{TenantID: "a", RLSSetting: "app.t"}, 0)
	// max_execution_time = 0 would mean no limit.
	for _, timeout := range []time.Duration{-1, 1, time.Millisecond - 1, 1500 * time.Microsecond} {
		refuse(&mysqlVerifiedDB{}, direct, mysqlVerifiedReply(), ExecuteVerifiedOptions{TenantID: "a", Timeout: timeout}, 0)
	}
	for _, text := range []string{"SELECT 1 -- x", "SELECT 1 # x", "SELECT /*! 1 */ 1", "SELECT 1 /*M! + 1 */", `SELECT "a"`, `SELECT 'a\' AS id`,
		"SELECT 'a", "SELECT `a", "SELECT `a#b`", "SELECT 1; SELECT 2", "SELECT ';'",
		"SELECT 1 || 2", "SELECT 1 && 2", "SELECT !1", "SELECT 1 !", "SELECT 1 ! = 2"} {
		r := mysqlVerifiedReply()
		r.Result.SQL = text
		refuse(&mysqlVerifiedDB{}, direct, r, o, 0)
	}
	for _, mutate := range []func(*AkumaTenantScopeReceipt){
		func(s *AkumaTenantScopeReceipt) { s.RLSArmed = true },
		func(s *AkumaTenantScopeReceipt) { s.Mode, s.RLSArmed = "column_ast_and_rls", true },
		func(s *AkumaTenantScopeReceipt) { s.Checker = "sql_parser_mysql+db_txn" },
	} {
		r := mysqlVerifiedReply()
		mutate(r.TenantScope)
		refuse(&mysqlVerifiedDB{}, direct, r, o, 0)
	}
	for _, version := range []string{"", "5.7.44", "10.5.27-MariaDB", "PostgreSQL 16.4 on aarch64"} {
		refuse(&mysqlVerifiedDB{version: version}, direct, mysqlVerifiedReply(), o, 1)
	}
	for _, mode := range []string{"ANSI_QUOTES,ORACLE", "REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI", "high_not_precedence"} {
		refuse(&mysqlVerifiedDB{version: "11.4.14-MariaDB", mode: mode, saved: float64(0)}, direct, mysqlVerifiedReply(), o, 2)
	}
	refuse(&mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(-1)}, direct, mysqlVerifiedReply(), o, 2)
	accented := mysqlVerifiedReply()
	accented.Result.SQL = "SELECT id FROM t WHERE name = 'é'"
	refuse(&mysqlVerifiedDB{version: "8.0.46", charset: "latin1", saved: int64(0)}, direct, accented, o, 2)
	refuse(&mysqlVerifiedDB{version: "8.0.46", charset: "latin1", connection: "utf8mb4", saved: int64(0)}, direct, accented, o, 2)
	refuse(&mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", connection: "latin1", saved: int64(0)}, direct, accented, o, 2)
	accented.Result.SQL = "SELECT id FROM t WHERE name != 'é || && !'"
	db := sql.OpenDB(&mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(0)})
	defer db.Close()
	if _, err := new(AkumaClient).ExecuteVerified(context.Background(), db, accented, o); err != nil {
		t.Fatalf("!= and operators inside a literal: %v", err)
	}
}
