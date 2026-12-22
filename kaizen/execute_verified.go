package kaizen

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// SQLTxBeginner is the database ExecuteVerified runs on. *sql.DB and *sql.Conn
// implement it and work for every reply, so pass one of those. A type of your
// own needs only BeginTx for a PostgreSQL reply. For a MySQL or MariaDB reply
// it must also implement SQLConnProvider, and only its Conn method is called.
type SQLTxBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// SQLConnProvider supplies the single connection a MySQL or MariaDB reply needs.
// *sql.DB implements it. A type of your own must implement SQLTxBeginner too,
// because the reply selects the database only when ExecuteVerified runs. The
// runner closes the connection it gets, which returns it to its pool.
type SQLConnProvider interface {
	Conn(ctx context.Context) (*sql.Conn, error)
}

// ExecuteVerifiedOptions binds the authenticated tenant to an optional local
// PostgreSQL RLS setting, which MySQL and MariaDB do not have. Timeout
// defaults to five seconds.
type ExecuteVerifiedOptions struct {
	TenantID   string
	RLSSetting string
	Timeout    time.Duration
}

var tenantSetting = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}\.[a-z_][a-z0-9_]{0,62}$`)

// singleStatement strips one terminator and refuses any other semicolon, even
// inside a literal. A second statement could end the read-only transaction.
func singleStatement(text string) (string, bool) {
	text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), ";"))
	return text, text != "" && !strings.Contains(text, ";")
}

// Invariants:
//  1. ExecuteVerified rejects invalid receipts, SQL and options before BeginTx.
//  2. ReadOnly and transaction-local set_config apply to the same tx as the query.
//  3. Preparing the query makes PostgreSQL enforce a single statement too.
//  4. Deferred Rollback covers every early return until Commit succeeds.
//  5. A MySQL reply runs on one connection, which leaves with its own timeout
//     restored or is closed. See executeVerifiedMySQL.

// ExecuteVerified runs the original tenant-scoped API reply on local PostgreSQL,
// MySQL or MariaDB. The checker in the reply selects the database. Pass a
// *sql.DB or an idle *sql.Conn. See SQLTxBeginner to pass your own type.
// Pass the unmodified response directly from Akuma, never a client-supplied payload.
func (a *AkumaClient) ExecuteVerified(ctx context.Context, db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, opts ExecuteVerifiedOptions) ([]map[string]any, error) {
	if db == nil || db == (*sql.DB)(nil) || db == (*sql.Conn)(nil) {
		return nil, &KaizenError{Message: "database is required", Code: "INVALID_REQUEST"}
	}
	if reply == nil || reply.Status != AkumaInteractiveQueryStatusCompleted || reply.Code != "" ||
		reply.Result == nil || reply.Result.Error != "" || strings.TrimSpace(reply.Result.SQL) == "" ||
		!reply.TenantScope.valid() || (reply.TenantScope.ScopedTables == 0 && reply.TenantScope.SharedReferenceTables == 0) {
		return nil, &KaizenError{Message: "expected completed SQL with verified tenant scope", Code: "INVALID_REQUEST"}
	}
	sqlText, ok := singleStatement(reply.Result.SQL)
	if !ok {
		return nil, &KaizenError{Message: "expected exactly one SQL statement", Code: "INVALID_REQUEST"}
	}
	if strings.TrimSpace(opts.TenantID) == "" || strings.ContainsRune(opts.TenantID, 0) {
		return nil, &KaizenError{Message: "invalid TenantID", Code: "INVALID_REQUEST"}
	}
	if opts.RLSSetting != "" && !tenantSetting.MatchString(opts.RLSSetting) {
		return nil, &KaizenError{Message: "invalid RLSSetting", Code: "INVALID_REQUEST"}
	}
	if reply.TenantScope.RLSArmed && opts.RLSSetting == "" {
		return nil, &KaizenError{Message: "RLSSetting is required for a reply verified with RLS", Code: "INVALID_REQUEST"}
	}
	if opts.Timeout == 0 {
		opts.Timeout = 5 * time.Second
	}
	if opts.Timeout < time.Millisecond || opts.Timeout > 5*time.Minute || opts.Timeout%time.Millisecond != 0 {
		return nil, &KaizenError{Message: "invalid Timeout", Code: "INVALID_REQUEST"}
	}

	if reply.TenantScope.Checker == "sql_parser_mysql" {
		if opts.RLSSetting != "" {
			return nil, &KaizenError{Message: "RLSSetting is PostgreSQL only", Code: "INVALID_REQUEST"}
		}
		if strings.Contains(sqlText, `\`) || mysqlForbiddenText.MatchString(mysqlQuoted.ReplaceAllString(sqlText, "x")) {
			return nil, &KaizenError{Message: "SQL contains a comment, backslash, quote or operator that verified MySQL SQL never has", Code: "INVALID_REQUEST"}
		}
		if conn, ok := db.(*sql.Conn); ok {
			return executeVerifiedMySQL(ctx, conn, sqlText, opts.Timeout)
		}
		provider, ok := db.(SQLConnProvider)
		if !ok {
			return nil, &KaizenError{Message: "a MySQL reply requires *sql.DB, *sql.Conn or a type that also implements SQLConnProvider", Code: "INVALID_REQUEST"}
		}
		conn, err := provider.Conn(ctx)
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		return executeVerifiedMySQL(ctx, conn, sqlText, opts.Timeout)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "SELECT pg_catalog.set_config('statement_timeout', $1, true)", fmt.Sprintf("%dms", opts.Timeout.Milliseconds())); err != nil {
		return nil, err
	}
	if opts.RLSSetting != "" {
		if _, err = tx.ExecContext(ctx, "SELECT pg_catalog.set_config($1, $2, true)", opts.RLSSetting, opts.TenantID); err != nil {
			return nil, err
		}
	}
	result, err := queryVerified(ctx, tx, sqlText, func(typeName string) bool { return strings.EqualFold(typeName, "BYTEA") })
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

// queryVerified prepares and runs one statement, keeping binary columns as []byte.
func queryVerified(ctx context.Context, db interface {
	PrepareContext(context.Context, string) (*sql.Stmt, error)
}, sqlText string, binary func(typeName string) bool) ([]map[string]any, error) {
	stmt, err := db.PrepareContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	rows, err := stmt.QueryContext(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(columns))
	for _, column := range columns {
		if names[column.Name()] {
			return nil, &KaizenError{Message: "query returned duplicate column names", Code: "INVALID_RESPONSE"}
		}
		names[column.Name()] = true
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	result := []map[string]any{}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			value := values[i]
			// Drivers return types such as numeric as text bytes. Keep binary
			// data as []byte, which Scan has already copied.
			if b, ok := value.([]byte); ok && !binary(column.DatabaseTypeName()) && utf8.Valid(b) {
				value = string(b)
			}
			row[column.Name()] = value
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := stmt.Close(); err != nil {
		return nil, err
	}
	return result, nil
}
