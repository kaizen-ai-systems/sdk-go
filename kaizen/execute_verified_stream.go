package kaizen

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"time"
)

// VerifiedStreamOptions are the options of ExecuteVerifiedStream. New options
// are added here, so use field names.
type VerifiedStreamOptions struct {
	// TenantID and RLSSetting mean what they do in VerifiedRunOptions.
	TenantID   string
	RLSSetting string
	// Timeout limits the whole run, the time in the sink included. It is 30
	// seconds by default and five minutes at most.
	Timeout time.Duration
	// BatchRows is the most rows that one call of the sink gets, from 100 to
	// 5,000. It is 1,000 by default. Lower it when single rows are large.
	BatchRows int
	// These two mean what they do in ExecuteVerifiedOptions.
	ExpectedReportingContractHash string
	ExpectedTimezone              string
}

// VerifiedStreamResult is what ExecuteVerifiedStream read. It has no rows,
// because the sink got them.
type VerifiedStreamResult struct {
	RowCount   int
	RowCap     int
	Truncation AkumaTruncation
	// Truncated says that the cap was reached: Truncation is
	// AkumaTruncationExact or AkumaTruncationPossible.
	Truncated bool
}

const (
	streamTimeout      = 30 * time.Second
	streamStatementMax = time.Minute

	pgxDriverPackage   = "github.com/jackc/pgx/v5/stdlib"
	mysqlDriverPackage = "github.com/go-sql-driver/mysql"

	idleTimeoutProbe = "SELECT pg_catalog.current_setting('idle_in_transaction_session_timeout', true)"
	readOnlyProbe    = "SELECT pg_catalog.current_setting('transaction_read_only')"
	setLocal         = "SELECT pg_catalog.set_config($1, $2, true)"
	declareCursor    = "DECLARE kaizen_verified NO SCROLL CURSOR WITHOUT HOLD FOR "
)

// streamDriverPackage is the package that each driver's own types come from.
// Tests replace the values.
var streamDriverPackage = map[bool]string{false: pgxDriverPackage, true: mysqlDriverPackage}

// streamError is a *KaizenError for errors.As and, when time ran out, a
// context.DeadlineExceeded for errors.Is.
type streamError struct{ KaizenError }

func (e *streamError) Unwrap() []error {
	return []error{&e.KaizenError, context.DeadlineExceeded}
}

func invalidRequest(message string) error {
	return &KaizenError{Message: message, Code: "INVALID_REQUEST"}
}

// Invariants of ExecuteVerifiedStream:
//  1. Everything that can be refused without a connection is refused before one
//     is taken. The driver is refused before any statement is sent.
//  2. One physical connection serves the run. It is held inside sql.Conn.Raw
//     while rows are read, so nothing else can use it, and database/sql starts
//     no goroutine that could close or drain a result.
//  3. The verified SQL is sent byte for byte. PostgreSQL gets it behind the
//     constant declareCursor, inside a transaction that said it is read only
//     and has the time zone of the reply.
//  4. The sink gets at most RowBound.Cap rows, in order, in one call at a time.
//  5. A result is returned only after the transaction ended cleanly.
//  6. After a failure of the sink, the caller's context, the timeout or the row
//     count, the connection is closed and never handed out again. After any
//     other failure it is kept only if a ROLLBACK left it idle. MySQL keeps
//     none after a failed read: its unread rows would have to be read first.
//  7. A run that ended before its first statement sends nothing and leaves the
//     connection open.

// ExecuteVerifiedStream runs a tenant-scoped API reply as ExecuteVerifiedResult
// does and passes the rows to onRows in batches, so it can run a reply whose row
// cap is above 1,000. onRows is never called again after it returned an error.
//
// The rows are final only when ExecuteVerifiedStream returns a result. After an
// error, the last COMMIT included, discard every batch: write to a temporary
// name and rename it once you have the result.
//
// onRows runs in a goroutine of its own and must return when its context ends.
// One that does not is left behind, and the run fails with the code
// STREAM_SINK_TIMEOUT. It must not use the connection of the run.
//
// Pass a *sql.DB, an idle *sql.Conn or a SQLConnProvider whose driver is
// pgx v5 stdlib for PostgreSQL and go-sql-driver/mysql for MySQL and MariaDB.
// After an error a *sql.Conn of yours may be closed.
func (a *AkumaClient) ExecuteVerifiedStream(ctx context.Context, db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, opts VerifiedStreamOptions, onRows func(ctx context.Context, rows []map[string]any) error) (*VerifiedStreamResult, error) {
	if opts.BatchRows == 0 {
		opts.BatchRows = 1000
	}
	if opts.BatchRows < 100 || opts.BatchRows > 5000 {
		return nil, invalidRequest("invalid BatchRows")
	}
	return streamVerified(ctx, db, reply, opts, onRows)
}

// streamVerified accepts any positive BatchRows, for tests.
func streamVerified(ctx context.Context, db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, opts VerifiedStreamOptions, onRows func(context.Context, []map[string]any) error) (*VerifiedStreamResult, error) {
	if onRows == nil {
		return nil, invalidRequest("a sink is required")
	}
	if opts.Timeout == 0 {
		opts.Timeout = streamTimeout
	}
	// The caller keeps the reply and can change it while the query runs.
	var bound *AkumaRowBound
	if reply != nil && reply.RowBound != nil {
		copied := *reply.RowBound
		bound = &copied
	}
	plan, err := checkVerified(db, reply, bound, VerifiedRunOptions{TenantID: opts.TenantID, RLSSetting: opts.RLSSetting, Timeout: opts.Timeout,
		ExpectedReportingContractHash: opts.ExpectedReportingContractHash, ExpectedTimezone: opts.ExpectedTimezone})
	if err != nil {
		return nil, err
	}
	if bound == nil {
		return nil, invalidRequest("this runner needs a reply with a RowBound")
	}
	if pool, ok := db.(*sql.DB); ok {
		if err := checkStreamDriver(pool.Driver(), plan.mysql); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err // before a pool opens a connection for it
	}
	run, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	s := &rowStream{caller: ctx, run: run, bound: bound, batchRows: opts.BatchRows, onRows: onRows}
	var conn *sql.Conn
	switch db := db.(type) {
	case *sql.Conn:
		conn = db
	case SQLConnProvider:
		if conn, err = db.Conn(run); err != nil {
			return nil, s.cause(err)
		}
		defer conn.Close()
	default:
		return nil, invalidRequest("Export needs *sql.DB, *sql.Conn, or a type that also implements SQLConnProvider.")
	}
	if plan.mysql {
		err = s.mysql(conn, plan)
	} else {
		err = s.postgres(conn, plan)
	}
	if s.panicked != nil {
		panic(s.panicked)
	}
	if err != nil {
		return nil, err
	}
	truncation := truncationOf(bound, s.fetched)
	return &VerifiedStreamResult{RowCount: s.passed, RowCap: bound.Cap, Truncation: truncation, Truncated: truncation.capped()}, nil
}

// checkStreamDriver accepts only the drivers that the lifecycle tests of this
// runner passed with. A wrapper hides which driver reads the socket, so it is
// refused too.
func checkStreamDriver(value any, mysql bool) error {
	t := reflect.TypeOf(value)
	if t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t != nil && t.PkgPath() == streamDriverPackage[mysql]:
		return nil
	case mysql:
		return invalidRequest("Export needs a MySQL driver that stops reading when its context ends. Use go-sql-driver/mysql.")
	}
	return invalidRequest("Export needs a PostgreSQL driver that stops reading when its context ends. Use pgx.")
}

// rowStream is one run.
type rowStream struct {
	caller, run context.Context // run is caller with the timeout
	bound       *AkumaRowBound
	batchRows   int
	onRows      func(context.Context, []map[string]any) error

	fetched, passed int
	panicked        any
	// spoiled says that the connection may not be used again, whatever state it
	// reports.
	spoiled bool
}

// cause is the error to return for err. A run that was cancelled or ran out of
// time fails for that reason, whatever the driver made of it.
func (s *rowStream) cause(err error) error {
	var own *streamError
	switch {
	case err == nil || errors.As(err, &own):
		return err
	case s.caller.Err() != nil:
		return s.caller.Err()
	case s.run.Err() != nil:
		return &streamError{KaizenError{Message: "the run did not finish within its Timeout", Code: "TIMEOUT"}}
	}
	return err
}

// ended is the error of a run whose context ended, or nil. The connection is
// then in an unknown state.
func (s *rowStream) ended() error {
	if err := s.run.Err(); err != nil {
		s.spoiled = true
		return err
	}
	return nil
}

// pass counts a batch and hands the sink its rows up to the cap.
func (s *rowStream) pass(batch []map[string]any) error {
	if s.fetched += len(batch); s.fetched > s.bound.SQLLimit {
		s.spoiled = true
		return tooManyRows()
	}
	if keep := s.bound.Cap - s.passed; len(batch) > keep {
		clear(batch[keep:])
		batch = batch[:keep:keep]
	}
	if err := s.ended(); err != nil || len(batch) == 0 {
		return err
	}
	type outcome struct {
		err      error
		returned bool
		panicked any
	}
	done := make(chan outcome, 1)
	go func() {
		var out outcome
		defer func() {
			if !out.returned {
				out.panicked = recover()
			}
			done <- out
		}()
		out.err = s.onRows(s.run, batch)
		out.returned = true
	}()
	s.spoiled = true // until the sink returned nil in time
	var out outcome
	select {
	case out = <-done:
	case <-s.run.Done():
	}
	switch {
	case out.panicked != nil:
		s.panicked = out.panicked
		return errors.New("the sink panicked")
	case s.caller.Err() != nil:
		return s.caller.Err()
	case s.run.Err() != nil:
		return &streamError{KaizenError{Message: "the sink did not return within the run's Timeout", Code: "STREAM_SINK_TIMEOUT"}}
	case !out.returned:
		return errors.New("the sink ended its goroutine")
	case out.err != nil:
		return out.err
	}
	s.spoiled = false
	s.passed += len(batch)
	return nil
}

// readBatch reads up to most rows. It returns fewer when the result ended.
func readBatch(rows driver.Rows, shape *rowShape, most int) ([]map[string]any, error) {
	batch := make([]map[string]any, 0, min(most, 1000))
	values := make([]driver.Value, len(shape.names))
	for len(batch) < most {
		if err := rows.Next(values); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		batch = append(batch, shape.row(func(i int) any {
			// The driver may reuse the bytes for the next row.
			if b, ok := values[i].([]byte); ok {
				return bytes.Clone(b)
			}
			return values[i]
		}))
	}
	return batch, nil
}

func driverRowShape(rows driver.Rows, binary func(string) bool) (*rowShape, error) {
	names := rows.Columns()
	types := make([]string, len(names))
	if typed, ok := rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		for i := range names {
			types[i] = typed.ColumnTypeDatabaseTypeName(i)
		}
	}
	return newRowShape(names, types, binary)
}

// --- PostgreSQL ---------------------------------------------------------------

func (s *rowStream) postgres(conn *sql.Conn, plan verifiedPlan) error {
	var failure error
	err := conn.Raw(func(driverConn any) error {
		if failure = checkStreamDriver(driverConn, false); failure != nil {
			return nil
		}
		c, err := newPgxConn(driverConn)
		if err != nil {
			failure = err
			return nil
		}
		if !c.idle() {
			failure = invalidRequest("connection must be idle before ExecuteVerifiedStream")
			return nil
		}
		if failure = s.cause(s.run.Err()); failure != nil {
			return nil
		}
		defer func() {
			// The sink's panic is raised later, so this one is a driver's.
			if p := recover(); p != nil {
				c.close()
				panic(p)
			}
		}()
		// The cause is what ended the read, not what happens to the cleanup.
		err = s.readCursor(c, plan)
		if errors.Is(err, driver.ErrBadConn) {
			s.spoiled = true
		}
		if failure = s.cause(err); failure == nil || !s.spoiled && s.run.Err() == nil && c.rollback() {
			return nil
		}
		c.close()
		return driver.ErrBadConn
	})
	if failure != nil {
		return failure
	}
	return s.cause(err)
}

func (s *rowStream) readCursor(c *pgxConn, plan verifiedPlan) error {
	ctx := s.run
	// Asked before BEGIN, because an unknown setting would abort the transaction.
	switch value, err := c.text(ctx, idleTimeoutProbe, c.simple); {
	case err != nil:
		return err
	case value == nil:
		return invalidRequest("Export needs a PostgreSQL server with an idle-in-transaction timeout.")
	case !c.idle():
		return invalidRequest("Export needs a connection in autocommit mode.")
	}
	if err := c.exec(ctx, "BEGIN READ ONLY"); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	left := max(time.Until(deadline), time.Millisecond)
	settings := [][2]string{
		{"statement_timeout", fmt.Sprintf("%dms", min(left, streamStatementMax).Milliseconds())},
		{"idle_in_transaction_session_timeout", fmt.Sprintf("%dms", left.Milliseconds())},
	}
	if plan.timezone != "" {
		settings = append(settings, [2]string{"TimeZone", plan.timezone})
	}
	if plan.opts.RLSSetting != "" {
		settings = append(settings, [2]string{plan.opts.RLSSetting, plan.opts.TenantID})
	}
	for i, setting := range settings {
		value, err := c.text(ctx, setLocal, driver.NamedValue{Ordinal: 1, Value: setting[0]}, driver.NamedValue{Ordinal: 2, Value: setting[1]})
		if setting[0] == "TimeZone" {
			set := ""
			if value != nil {
				set = *value
			}
			err = checkTimezone(plan.timezone, set, err)
		}
		if err != nil {
			return err
		}
		// The server spells a duration its own way. "0" would mean no limit.
		if value == nil || i < 2 && (*value == "" || *value == "0") || i >= 2 && *value != setting[1] {
			return &KaizenError{Message: "the database did not accept " + setting[0], Code: "INVALID_RESPONSE"}
		}
	}
	if value, err := c.text(ctx, readOnlyProbe, c.simple); err != nil {
		return err
	} else if value == nil || *value != "on" || c.status.TxStatus() != 'T' {
		return &KaizenError{Message: "the database did not open a read-only transaction", Code: "INVALID_RESPONSE"}
	}
	if err := c.exec(ctx, declareCursor+plan.sql); err != nil {
		return err
	}
	var err error
	if c.fetch, err = preparePgx(ctx, c.driver, fmt.Sprintf("FETCH FORWARD %d FROM kaizen_verified", s.batchRows)); err != nil {
		return err
	}
	for {
		batch, err := c.fetch.read(ctx, s.batchRows, &s.spoiled)
		if err != nil {
			return err
		}
		if err := s.pass(batch); err != nil {
			return err
		}
		if len(batch) < s.batchRows {
			break
		}
	}
	if err := c.fetch.close(ctx); err != nil {
		return err
	}
	for _, statement := range []string{"CLOSE kaizen_verified", "COMMIT"} {
		if err := c.exec(ctx, statement); err != nil {
			return err
		}
	}
	if !c.idle() {
		s.spoiled = true
		return &KaizenError{Message: "the database did not end the transaction", Code: "INVALID_RESPONSE"}
	}
	return s.ended()
}

// pgxConn is a pgx stdlib connection. The SDK does not depend on pgx, so the
// two steps that need its own types use reflection.
type pgxConn struct {
	driver driver.QueryerContext
	// simpleQuery is pgconn's Exec. It sends the text as it is in the simple
	// protocol and looks at no prepared statement, so the server analyzes the
	// text again under the settings of this transaction.
	simpleQuery reflect.Value
	conn        interface {
		Close(ctx context.Context) error
	}
	status interface {
		TxStatus() byte
		IsBusy() bool
		IsClosed() bool
	}
	// simple is the option that sends a query as text in one round trip.
	simple driver.NamedValue
	// fetch reads the next batch. It is nil until the cursor is open.
	fetch *pgxStatement
}

func newPgxConn(driverConn any) (c *pgxConn, err error) {
	defer func() {
		if recover() != nil {
			c, err = nil, invalidRequest("Export needs pgx v5.5.5 or a later v5.")
		}
	}()
	c = &pgxConn{}
	c.driver = driverConn.(driver.QueryerContext)
	inner := reflect.ValueOf(driverConn).MethodByName("Conn").Call(nil)[0]
	c.conn = inner.Interface().(interface {
		Close(ctx context.Context) error
	})
	pgConn := inner.MethodByName("PgConn").Call(nil)[0]
	c.status = pgConn.Interface().(interface {
		TxStatus() byte
		IsBusy() bool
		IsClosed() bool
	})
	c.simpleQuery = pgConn.MethodByName("Exec")
	if t := c.simpleQuery.Type(); t.NumIn() != 2 || t.In(1).Kind() != reflect.String || t.NumOut() != 1 || !t.Out(0).Implements(reflect.TypeOf((*io.Closer)(nil)).Elem()) {
		panic("another pgx")
	}
	config := inner.MethodByName("Config").Call(nil)[0].Elem()
	mode := reflect.New(config.FieldByName("DefaultQueryExecMode").Type()).Elem()
	mode.SetInt(5)
	if mode.Interface().(fmt.Stringer).String() != "simple protocol" {
		panic("another pgx")
	}
	c.simple = driver.NamedValue{Ordinal: 1, Value: mode.Interface()}
	return c, nil
}

func (c *pgxConn) exec(ctx context.Context, statement string) error {
	result := c.simpleQuery.Call([]reflect.Value{reflect.ValueOf(ctx), reflect.ValueOf(statement)})[0]
	return result.Interface().(io.Closer).Close()
}

// idle asks the driver, not the server.
func (c *pgxConn) idle() bool {
	return !c.status.IsClosed() && !c.status.IsBusy() && c.status.TxStatus() == 'I'
}

// rollback reports whether the connection is as it was before the run.
func (c *pgxConn) rollback() bool {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if !c.idle() && !c.status.IsClosed() && !c.status.IsBusy() {
		_ = c.exec(ctx, "ROLLBACK")
	}
	return c.idle() && c.fetch.close(ctx) == nil
}

// close ends the physical connection. A pool below database/sql then sees it
// closed too.
func (c *pgxConn) close() {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_ = c.conn.Close(ctx)
}

// text returns the one value of a query, and nil for NULL.
func (c *pgxConn) text(ctx context.Context, query string, args ...driver.NamedValue) (*string, error) {
	rows, err := c.driver.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	unexpected := &KaizenError{Message: "the database returned an unexpected setting", Code: "INVALID_RESPONSE"}
	values := make([]driver.Value, len(rows.Columns()))
	if len(values) != 1 {
		return nil, unexpected
	}
	if err := rows.Next(values); err == io.EOF {
		return nil, unexpected
	} else if err != nil {
		return nil, err
	}
	switch value := values[0].(type) {
	case nil:
		return nil, rows.Close()
	case string:
		return &value, rows.Close()
	}
	return nil, unexpected
}

// --- MySQL and MariaDB ----------------------------------------------------------

func (s *rowStream) mysql(conn *sql.Conn, plan verifiedPlan) error {
	var failure error
	if err := conn.Raw(func(driverConn any) error {
		if failure = checkStreamDriver(driverConn, true); failure == nil {
			failure = s.cause(s.run.Err())
		}
		return nil
	}); failure == nil {
		failure = err
	}
	if failure != nil {
		return failure
	}
	err := executeVerifiedMySQL(s.run, conn, plan.sql, plan.opts.Timeout, func() error {
		var failure error
		err := conn.Raw(func(driverConn any) error {
			// The driver closes the socket when this context ends. Nothing may
			// close the rows or the statement before that: closing them reads
			// the rest of the result.
			ctx, cancel := context.WithCancel(s.run)
			defer cancel()
			if failure = s.cause(s.readUnbuffered(ctx, driverConn, plan.sql)); failure != nil {
				return driver.ErrBadConn
			}
			return nil
		})
		if failure != nil {
			return failure
		}
		return err
	})
	if err == nil {
		err = s.run.Err() // it ended during the cleanup, which has its own context
	}
	return s.cause(err)
}

func (s *rowStream) readUnbuffered(ctx context.Context, driverConn any, sqlText string) error {
	preparer, ok := driverConn.(driver.ConnPrepareContext)
	if !ok {
		return errors.New("the MySQL driver cannot prepare a statement")
	}
	statement, err := preparer.PrepareContext(ctx, sqlText)
	if err != nil {
		return err
	}
	queryer, ok := statement.(driver.StmtQueryContext)
	if !ok {
		return errors.New("the MySQL driver cannot run a prepared statement")
	}
	rows, err := queryer.QueryContext(ctx, nil)
	if err != nil {
		return err
	}
	shape, err := driverRowShape(rows, mysqlBinaryType)
	if err != nil {
		return err
	}
	for {
		batch, err := readBatch(rows, shape, s.batchRows)
		if err != nil {
			return err
		}
		if err := s.pass(batch); err != nil {
			return err
		}
		if len(batch) < s.batchRows {
			break
		}
	}
	// The result ended by itself, so nothing is left to read.
	if err := rows.Close(); err != nil {
		return err
	}
	if err := statement.Close(); err != nil {
		return err
	}
	return s.ended()
}
