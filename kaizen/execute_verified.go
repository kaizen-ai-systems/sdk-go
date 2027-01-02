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
// own needs only BeginTx for a PostgreSQL reply without a time zone. For a reply
// with a time zone, and for a MySQL or MariaDB reply, it must also implement
// SQLConnProvider, and only its Conn method is called.
type SQLTxBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// SQLConnProvider supplies the single connection that a MySQL or MariaDB reply,
// or a PostgreSQL reply with a time zone, needs. *sql.DB implements it. A type of
// your own must implement SQLTxBeginner too, because the reply selects the
// database only when ExecuteVerified runs. The runner closes the connection it
// gets, which returns it to its pool.
type SQLConnProvider interface {
	Conn(ctx context.Context) (*sql.Conn, error)
}

// AkumaTruncation says how the returned rows relate to the statement's full result.
type AkumaTruncation string

const (
	// AkumaTruncationNone means that every row was returned.
	AkumaTruncationNone AkumaTruncation = "none"
	// AkumaTruncationExact means that a row past the cap exists and was left out.
	AkumaTruncationExact AkumaTruncation = "exact"
	// AkumaTruncationPossible means that the cap was reached and nothing shows
	// whether more rows exist.
	AkumaTruncationPossible AkumaTruncation = "possible"
	// AkumaTruncationLimitReached means that the statement's own limit, below the
	// cap, was reached.
	AkumaTruncationLimitReached AkumaTruncation = "limit_reached"
	// AkumaTruncationUnknown means that the reply has no RowBound, because it
	// predates that field.
	AkumaTruncationUnknown AkumaTruncation = "unknown"
)

// VerifiedResult is what ExecuteVerifiedResult read.
type VerifiedResult struct {
	Rows     []map[string]any
	RowCount int
	// RowCap is the most rows the reply allows, and 0 when Truncation is
	// AkumaTruncationUnknown.
	RowCap     int
	Truncation AkumaTruncation
	// Truncated says that the cap was reached: Truncation is
	// AkumaTruncationExact or AkumaTruncationPossible.
	Truncated bool
}

// VerifiedRunOptions are the options of ExecuteVerifiedResult. They mean what
// they do in ExecuteVerifiedOptions. New options are added here only, so use
// field names.
type VerifiedRunOptions struct {
	TenantID   string
	RLSSetting string
	Timeout    time.Duration

	ExpectedReportingContractHash string
	ExpectedTimezone              string
}

// ExecuteVerifiedOptions binds the authenticated tenant to an optional local
// PostgreSQL RLS setting, which MySQL and MariaDB do not have. Timeout
// defaults to five seconds. Use field names in a literal: releases can add fields.
type ExecuteVerifiedOptions struct {
	TenantID   string
	RLSSetting string
	Timeout    time.Duration
	// ExpectedReportingContractHash, unless empty, refuses a reply that was not
	// checked against the reporting contract with this hash. Check a hash from
	// your configuration first: an empty string removes the check, in Go only.
	ExpectedReportingContractHash string
	// ExpectedTimezone, unless empty, refuses a reply whose time zone is not this
	// one. An empty string removes the check, in Go only.
	ExpectedTimezone string
}

var tenantSetting = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}\.[a-z_][a-z0-9_]{0,62}$`)

// singleStatement strips one terminator and refuses any other semicolon, even
// inside a literal. A second statement could end the read-only transaction.
func singleStatement(text string) (string, bool) {
	text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), ";"))
	return text, text != "" && !strings.Contains(text, ";")
}

// Invariants:
//  1. checkVerified rejects an invalid scope, SQL, bound, receipt or option before
//     either runner takes a connection.
//  2. ReadOnly and transaction-local set_config apply to the same tx as the query.
//  3. Preparing the query makes PostgreSQL enforce a single statement too.
//  4. Deferred Rollback covers every early return until Commit succeeds. A
//     connection that the runner holds is closed unless the end is certain.
//  5. A MySQL reply runs on one connection, which leaves with its own timeout
//     restored or is closed. See executeVerifiedMySQL.
//  6. PostgreSQL parses the SQL after the same transaction has set the time zone
//     of the reply. See namedDrivers.
//  7. The cap is counted by readVerified and boundRows, never written into the
//     SQL. No more than RowBound.Cap rows are returned, and RowBound is the
//     copy ExecuteVerifiedResult made before any I/O.
//  8. Every connection of a pool comes from takeConn, also each one that follows a
//     stale one, so the gate of a tenant handle stands before and after each.

// ExecuteVerified runs the original tenant-scoped API reply on local PostgreSQL,
// MySQL or MariaDB. The checker in the reply selects the database. Pass a
// *sql.DB or an idle *sql.Conn. See SQLTxBeginner to pass your own type.
// Pass the unmodified response directly from Akuma, never a client-supplied payload.
// Prefer ExecuteVerifiedResult, which also says whether the rows are complete.
// ExecuteVerified returns a *ResultTruncatedError when a row probe shows that
// they are not.
//
// A reply with a time zone runs in that zone, on the lib/pq and pgx v5 drivers.
//
// When a run is canceled, or its ROLLBACK fails, ExecuteVerified closes the
// connection, also a *sql.Conn that you passed.
func (a *AkumaClient) ExecuteVerified(ctx context.Context, db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, opts ExecuteVerifiedOptions) ([]map[string]any, error) {
	result, err := a.ExecuteVerifiedResult(ctx, db, reply, VerifiedRunOptions(opts))
	if err != nil {
		return nil, err
	}
	if result.Truncation == AkumaTruncationExact {
		return nil, newResultTruncatedError(result.RowCap)
	}
	return result.Rows, nil
}

// ExecuteVerifiedResult runs a reply as ExecuteVerified does and reports whether
// the row cap was reached. It never returns more than RowCap rows, and refuses a
// reply whose cap is above 1,000: ExecuteVerifiedStream runs those.
func (a *AkumaClient) ExecuteVerifiedResult(ctx context.Context, db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, opts VerifiedRunOptions) (*VerifiedResult, error) {
	return executeVerifiedResult(ctx, db, reply, opts, nil)
}

// executeVerifiedResult is ExecuteVerifiedResult with a gate for takeConn. The gate
// is no option: a function there would end the conversion and the comparison of the
// option structs.
func executeVerifiedResult(ctx context.Context, db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, opts VerifiedRunOptions, gate func() error) (*VerifiedResult, error) {
	// The caller keeps the reply and can change it while the query runs, so the
	// bound is copied here and only the copy is checked and used.
	var bound *AkumaRowBound
	if reply != nil && reply.RowBound != nil {
		copied := *reply.RowBound
		bound = &copied
	}
	rows, err := runVerified(ctx, db, reply, bound, opts, gate)
	if err != nil {
		return nil, err
	}
	return boundRows(bound, rows), nil
}

// boundRows applies the cap. queryVerified has already refused more rows than
// the statement allows.
func boundRows(bound *AkumaRowBound, fetched []map[string]any) *VerifiedResult {
	result := &VerifiedResult{Rows: fetched, Truncation: AkumaTruncationUnknown}
	if bound != nil {
		result.RowCap, result.Truncation = bound.Cap, truncationOf(bound, len(fetched))
		if result.Truncation == AkumaTruncationExact {
			result.Rows = fetched[:bound.Cap:bound.Cap]
		}
	}
	result.RowCount = len(result.Rows)
	result.Truncated = result.Truncation.capped()
	return result
}

// truncationOf says what a number of fetched rows, at most SQLLimit, shows.
func truncationOf(bound *AkumaRowBound, fetched int) AkumaTruncation {
	switch {
	case bound.Probe && fetched > bound.Cap:
		return AkumaTruncationExact
	case bound.Probe || fetched < bound.SQLLimit:
		return AkumaTruncationNone
	case bound.SQLLimit == bound.Cap:
		return AkumaTruncationPossible
	}
	return AkumaTruncationLimitReached
}

func (t AkumaTruncation) capped() bool {
	return t == AkumaTruncationExact || t == AkumaTruncationPossible
}

// verifiedPlan is a reply that passed every check that needs no connection.
type verifiedPlan struct {
	sql      string
	mysql    bool
	timezone string             // of the reply, or ""
	opts     VerifiedRunOptions // with the default Timeout filled in
}

// checkVerified accepts a reply for either runner. bound is the caller's own
// copy of the reply's RowBound.
func checkVerified(db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, bound *AkumaRowBound, opts VerifiedRunOptions) (verifiedPlan, error) {
	var none verifiedPlan
	if db == nil || db == (*sql.DB)(nil) || db == (*sql.Conn)(nil) {
		return none, &KaizenError{Message: "database is required", Code: "INVALID_REQUEST"}
	}
	if reply == nil || reply.Status != AkumaInteractiveQueryStatusCompleted || reply.Code != "" ||
		reply.Result == nil || reply.Result.Error != "" || strings.TrimSpace(reply.Result.SQL) == "" ||
		!reply.TenantScope.valid() || (reply.TenantScope.ScopedTables == 0 && reply.TenantScope.SharedReferenceTables == 0) {
		return none, &KaizenError{Message: "expected completed SQL with verified tenant scope", Code: "INVALID_REQUEST"}
	}
	checker := tenantScopeCheckers[reply.TenantScope.Checker]
	if !bound.matches(checker) {
		return none, &KaizenError{Message: "expected a RowBound that matches the reply's checker", Code: "INVALID_REQUEST"}
	}
	if !reply.validReporting() {
		return none, &KaizenError{Message: "expected a valid reporting receipt and column metadata", Code: "INVALID_REQUEST"}
	}
	if opts.ExpectedReportingContractHash != "" && (reply.Reporting == nil || reply.Reporting.ContractHash != opts.ExpectedReportingContractHash) {
		return none, &KaizenError{Message: "the reply was not checked against the expected reporting contract", Code: "REPORTING_CONTRACT_MISMATCH"}
	}
	timezone := ""
	if reply.Reporting != nil {
		timezone = reply.Reporting.Timezone
	}
	if opts.ExpectedTimezone != "" && timezone != opts.ExpectedTimezone {
		return none, &KaizenError{Message: "the reply does not have the expected time zone", Code: "TIMEZONE_MISMATCH"}
	}
	sqlText, ok := singleStatement(reply.Result.SQL)
	if !ok {
		return none, &KaizenError{Message: "expected exactly one SQL statement", Code: "INVALID_REQUEST"}
	}
	// The row bound describes these exact bytes, so nothing may be trimmed.
	if bound != nil && sqlText != reply.Result.SQL {
		return none, &KaizenError{Message: "expected the reply's SQL unchanged", Code: "INVALID_REQUEST"}
	}
	if reply.ScopeSummary != nil && !reply.ScopeSummary.valid() {
		return none, &KaizenError{Message: "expected the reply's ScopeSummary unchanged", Code: "INVALID_REQUEST"}
	}
	if reply.Receipt != "" && !validReceipt(reply.Receipt, sqlText, reply.TenantScope, bound, reply.Reporting) {
		return none, &KaizenError{Message: "expected a Receipt that matches the reply", Code: "INVALID_REQUEST"}
	}
	if strings.TrimSpace(opts.TenantID) == "" || strings.ContainsRune(opts.TenantID, 0) {
		return none, &KaizenError{Message: "invalid TenantID", Code: "INVALID_REQUEST"}
	}
	if opts.RLSSetting != "" && !tenantSetting.MatchString(opts.RLSSetting) {
		return none, &KaizenError{Message: "invalid RLSSetting", Code: "INVALID_REQUEST"}
	}
	if reply.TenantScope.RLSArmed && opts.RLSSetting == "" {
		return none, &KaizenError{Message: "RLSSetting is required for a reply verified with RLS", Code: "INVALID_REQUEST"}
	}
	if opts.Timeout == 0 {
		opts.Timeout = 5 * time.Second
	}
	if opts.Timeout < time.Millisecond || opts.Timeout > 5*time.Minute || opts.Timeout%time.Millisecond != 0 {
		return none, &KaizenError{Message: "invalid Timeout", Code: "INVALID_REQUEST"}
	}

	if checker.mysql {
		if opts.RLSSetting != "" {
			return none, &KaizenError{Message: "RLSSetting is PostgreSQL only", Code: "INVALID_REQUEST"}
		}
		if strings.Contains(sqlText, `\`) || mysqlForbiddenText.MatchString(mysqlQuoted.ReplaceAllString(sqlText, "x")) {
			return none, &KaizenError{Message: "SQL contains a comment, backslash, quote or operator that verified MySQL SQL never has", Code: "INVALID_REQUEST"}
		}
	}
	return verifiedPlan{sql: sqlText, mysql: checker.mysql, timezone: timezone, opts: opts}, nil
}

// takeConn is the one place where the runner takes a connection from a pool. A gate
// that returns an error ends the run there: before the pool is asked, in place of the
// pool's own error, and after the pool gave a connection, which goes back with
// nothing sent on it. gate is nil for the exported functions.
func takeConn(ctx context.Context, pool SQLConnProvider, gate func() error) (*sql.Conn, error) {
	if gate == nil {
		return pool.Conn(ctx)
	}
	if err := gate(); err != nil {
		return nil, err
	}
	conn, err := pool.Conn(ctx)
	if refused := gate(); refused != nil {
		if err == nil {
			_ = conn.Close()
		}
		return nil, refused
	}
	return conn, err
}

func runVerified(ctx context.Context, db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, bound *AkumaRowBound, opts VerifiedRunOptions, gate func() error) ([]map[string]any, error) {
	if bound != nil && bound.Cap > akumaDefaultRowCap {
		return nil, &KaizenError{Message: fmt.Sprintf("this runner reads at most %d rows and the reply's cap is %d. Use ExecuteVerifiedStream.", akumaDefaultRowCap, bound.Cap), Code: "INVALID_REQUEST"}
	}
	plan, err := checkVerified(db, reply, bound, opts)
	if err != nil {
		return nil, err
	}
	sqlText, opts := plan.sql, plan.opts
	if plan.mysql {
		conn, ok := db.(*sql.Conn)
		if !ok {
			provider, ok := db.(SQLConnProvider)
			if !ok {
				return nil, &KaizenError{Message: "a MySQL reply requires *sql.DB, *sql.Conn or a type that also implements SQLConnProvider", Code: "INVALID_REQUEST"}
			}
			if conn, err = takeConn(ctx, provider, gate); err != nil {
				return nil, err
			}
			defer conn.Close()
		}
		var rows []map[string]any
		if err := executeVerifiedMySQL(ctx, conn, sqlText, opts.Timeout, func() (err error) {
			rows, err = queryVerified(ctx, conn, sqlText, mysqlBinaryType, bound)
			return err
		}); err != nil {
			return nil, err
		}
		return rows, nil
	}

	return executeVerifiedPostgres(ctx, db, plan, bound, gate)
}

// rowShape names a result's columns and builds one map per row.
type rowShape struct {
	names  []string
	binary []bool
}

func newRowShape(names, types []string, binary func(typeName string) bool) (*rowShape, error) {
	shape, seen := &rowShape{names: names, binary: make([]bool, len(names))}, make(map[string]bool, len(names))
	for i, name := range names {
		if seen[name] {
			return nil, &KaizenError{Message: "query returned duplicate column names", Code: "INVALID_RESPONSE"}
		}
		seen[name], shape.binary[i] = true, binary(types[i])
	}
	return shape, nil
}

// row takes over the []byte values it gets.
func (s *rowShape) row(value func(i int) any) map[string]any {
	row := make(map[string]any, len(s.names))
	for i, name := range s.names {
		v := value(i)
		// Drivers return types such as numeric as text bytes. Keep binary data
		// as []byte.
		if b, ok := v.([]byte); ok && !s.binary[i] && utf8.Valid(b) {
			v = string(b)
		}
		row[name] = v
	}
	return row
}

func tooManyRows() error {
	return &KaizenError{Message: "the database returned more rows than the verified SQL allows", Code: "INVALID_RESPONSE"}
}

func postgresBinaryType(typeName string) bool { return strings.EqualFold(typeName, "BYTEA") }

// queryVerified prepares and runs one statement, keeping binary columns as
// []byte. It stops at the first row past the statement's own limit.
func queryVerified(ctx context.Context, db interface {
	PrepareContext(context.Context, string) (*sql.Stmt, error)
}, sqlText string, binary func(typeName string) bool, bound *AkumaRowBound) ([]map[string]any, error) {
	stmt, err := db.PrepareContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	if err := ctx.Err(); err != nil { // a *sql.Conn and its driver need not look
		return nil, err
	}
	rows, err := stmt.QueryContext(ctx)
	if err != nil {
		return nil, err
	}
	result, err := readVerified(rows, binary, bound)
	if err != nil {
		return nil, err
	}
	if err := stmt.Close(); err != nil {
		return nil, err
	}
	return result, nil
}

// readVerified reads and closes rows. bound is the statement's own limit.
func readVerified(rows *sql.Rows, binary func(typeName string) bool, bound *AkumaRowBound) ([]map[string]any, error) {
	defer rows.Close()
	columns, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	names, types := make([]string, len(columns)), make([]string, len(columns))
	for i, column := range columns {
		names[i], types[i] = column.Name(), column.DatabaseTypeName()
	}
	shape, err := newRowShape(names, types, binary)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	result := []map[string]any{}
	for rows.Next() {
		if bound != nil && len(result) == bound.SQLLimit {
			return nil, tooManyRows()
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		result = append(result, shape.row(func(i int) any { return values[i] }))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return result, nil
}
