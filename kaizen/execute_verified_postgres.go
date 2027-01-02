package kaizen

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"sync/atomic"
	"time"
)

const (
	// cleanupTimeout bounds what the runner does on a connection after the SQL.
	cleanupTimeout = 5 * time.Second
	// interruptTimeout is how long the run then waits for the connection to close.
	interruptTimeout = time.Second
)

// namedDrivers are the drivers that run a reply with a time zone, by the package
// of their connection type. Any other driver is refused then, because it is
// untested.
//
// PostgreSQL reads a constant such as '2026-03-01' in the time zone of the session
// that parses the statement. A driver that runs a statement again without parsing
// it can therefore return the rows of an earlier zone. lib/pq parses each time.
// pgx finds a statement by its text, also one that the caller prepared, so there
// (true) the runner prepares the SQL of every reply under a random name.
var namedDrivers = map[string]bool{
	"github.com/lib/pq": false,
	pgxDriverPackage:    true,
}

// postgresRun runs a checked reply in one transaction.
type postgresRun struct {
	verifiedPlan
	bound *AkumaRowBound
	begun bool // a transaction was open
}

func executeVerifiedPostgres(ctx context.Context, db SQLTxBeginner, plan verifiedPlan, bound *AkumaRowBound, gate func() error) ([]map[string]any, error) {
	r := &postgresRun{verifiedPlan: plan, bound: bound}
	switch db := db.(type) {
	case *sql.DB:
		return r.onPool(ctx, db, gate)
	case *sql.Conn:
		return r.onConn(ctx, db, false)
	}
	if r.timezone == "" {
		// Its Conn, if it has one, can lead to a MySQL database.
		tx, err := db.BeginTx(ctx, readOnly())
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		return r.run(ctx, callerTx{tx})
	}
	provider, ok := db.(SQLConnProvider)
	if !ok {
		return nil, &KaizenError{Message: "a time zone reply requires *sql.DB, *sql.Conn or a type that also implements SQLConnProvider", Code: "INVALID_REQUEST"}
	}
	conn, err := takeConn(ctx, provider, gate)
	if err != nil {
		return nil, err
	}
	return r.onConn(ctx, conn, true)
}

// readOnly is new for each transaction: a caller's BeginTx can keep or change it.
func readOnly() *sql.TxOptions { return &sql.TxOptions{ReadOnly: true} }

// onPool takes one connection from db, so that the runner can close it.
// Unlike db.BeginTx, a *sql.Conn does not move on from a connection that the
// server has closed, so this does: past every idle one, to a new one.
func (r *postgresRun) onPool(ctx context.Context, db *sql.DB, gate func() error) ([]map[string]any, error) {
	for stale := max(2, db.Stats().Idle); ; stale-- {
		conn, err := takeConn(ctx, db, gate)
		if err != nil {
			return nil, err
		}
		result, err := r.onConn(ctx, conn, true)
		if r.begun || stale == 0 || !errors.Is(err, driver.ErrBadConn) {
			return result, err
		}
	}
}

// onConn does everything in one use of conn (Raw): see connTx. owned says that the runner
// took conn and gives it back.
func (r *postgresRun) onConn(ctx context.Context, conn *sql.Conn, owned bool) (result []map[string]any, err error) {
	h, err := hold(conn, owned)
	if err != nil {
		return nil, err
	}
	var tx *connTx
	good := false // the connection, for all that the run knows. It is not if the driver panics.
	defer func() { h.letGo(tx, good) }()
	named, listed := namedDrivers[driverPackage(h.conn)]
	h.direct = listed && !named
	if !listed && r.timezone != "" {
		good = true
		return nil, &KaizenError{Message: "a time zone reply requires the lib/pq or pgx v5 database/sql driver", Code: "INVALID_REQUEST"}
	}
	if err := ctx.Err(); err != nil {
		good = true
		return nil, err
	}
	if tx, err = beginConn(ctx, h.conn, named); err != nil {
		good = ctx.Err() == nil && !errors.Is(err, driver.ErrBadConn)
		return nil, err
	}
	tx.unknown = !listed
	r.begun = true
	result, err = r.run(ctx, tx)
	good = !errors.Is(err, driver.ErrBadConn)
	return result, err // The rows are good also when the cleanup then closes the connection.
}

// transaction is a *connTx, or a callerTx on a connection that the runner does not hold.
type transaction interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	query(ctx context.Context, sqlText string, bound *AkumaRowBound) ([]map[string]any, error)
	Commit() error
}

type callerTx struct{ *sql.Tx }

func (t callerTx) query(ctx context.Context, sqlText string, bound *AkumaRowBound) ([]map[string]any, error) {
	return queryVerified(ctx, t.Tx, sqlText, postgresBinaryType, bound)
}

func (r *postgresRun) run(ctx context.Context, tx transaction) ([]map[string]any, error) {
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.set_config('statement_timeout', $1, true)", fmt.Sprintf("%dms", r.opts.Timeout.Milliseconds())); err != nil {
		return nil, err
	}
	if conn, ok := tx.(*connTx); ok && r.timezone != "" { // a callerTx has no zone
		if err := conn.setTimezone(ctx, r.timezone); err != nil {
			return nil, err
		}
	}
	if r.opts.RLSSetting != "" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.set_config($1, $2, true)", r.opts.RLSSetting, r.opts.TenantID); err != nil {
			return nil, err
		}
	}
	result, err := tx.query(ctx, r.sql, r.bound)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

// checkTimezone is the error of a statement that set the zone of a reply. set is
// the zone that PostgreSQL says it has now.
func checkTimezone(timezone, set string, err error) error {
	var refused interface{ SQLState() string }
	if errors.As(err, &refused) && refused.SQLState() == "22023" || err == nil && set != timezone {
		return &KaizenError{Message: "PostgreSQL does not know the time zone of this reply", Code: "TIMEZONE_UNSUPPORTED"}
	}
	return err
}

// connTx is a read-only transaction that the runner begins and ends on the driver. All of
// it, the cleanup too, is one use of the *sql.Conn (Raw): see heldConn.
//
// Between two uses a *sql.Conn can be closed. The caller may do that at any time, and the
// pool would then lend out the open transaction with its tenant. database/sql does it when
// the driver reports ErrBadConn, and then the driver's transaction never ends. It also does
// it when the context of a *sql.Tx ends, in a goroutine of its own, and a use of the
// *sql.Conn at that moment can panic.
type connTx struct {
	ctx       context.Context
	conn      driver.Conn
	tx        driver.Tx     // nil once it has ended
	named     bool          // the SQL needs a statement name of its own
	unknown   bool          // the runner does not know the driver
	statement *pgxStatement // that statement, once it exists
	unclean   bool          // the session may not be as the run found it
	over      bool          // a ROLLBACK worked
}

func beginConn(ctx context.Context, conn driver.Conn, named bool) (*connTx, error) {
	beginner, ok := conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("sql: driver does not support read-only transactions") // as database/sql
	}
	tx, err := beginner.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	return &connTx{ctx: ctx, conn: conn, tx: tx, named: named}, nil
}

// ExecContext sends nothing once ctx has ended, as on a *sql.Tx.
func (t *connTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	values := make([]driver.NamedValue, len(args))
	for i, arg := range args {
		values[i] = driver.NamedValue{Ordinal: i + 1, Value: arg}
	}
	if conn, ok := t.conn.(driver.ExecerContext); ok {
		if result, err := conn.ExecContext(ctx, query, values); err != driver.ErrSkip {
			return result, err
		}
	}
	_, err := t.prepared(ctx, query, values, 1)
	return driver.ResultNoRows, err
}

func (t *connTx) setTimezone(ctx context.Context, timezone string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, ok := t.conn.(driver.QueryerContext)
	if !ok {
		return errors.New("the database driver cannot run a query")
	}
	rows, err := conn.QueryContext(ctx, "SELECT pg_catalog.set_config('TimeZone', $1, true)", []driver.NamedValue{{Ordinal: 1, Value: timezone}})
	set := ""
	if err == nil {
		var result []map[string]any
		if result, err = readRows(ctx, rows, 1, &t.unclean); err == nil && len(result) == 1 {
			for _, value := range result[0] {
				set, _ = value.(string)
			}
		}
	}
	return checkTimezone(timezone, set, err)
}

// query runs the verified SQL. On a driver that would run an earlier statement with the
// same text, it runs as a statement that no earlier transaction parsed.
func (t *connTx) query(ctx context.Context, sqlText string, bound *AkumaRowBound) (result []map[string]any, err error) {
	most := math.MaxInt - 1
	if bound != nil {
		most = bound.SQLLimit
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !t.named {
		result, err = t.prepared(ctx, sqlText, nil, most+1)
	} else if t.statement, err = preparePgx(ctx, t.conn, sqlText); err == nil {
		if err = ctx.Err(); err == nil {
			result, err = t.statement.read(ctx, most, &t.unclean)
		}
	}
	if err == nil && len(result) > most {
		err = tooManyRows()
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// prepared runs a prepared statement, because PostgreSQL then refuses a second one in the
// text, and reads at most most rows.
func (t *connTx) prepared(ctx context.Context, text string, args []driver.NamedValue, most int) (result []map[string]any, err error) {
	var statement driver.Stmt
	if conn, ok := t.conn.(driver.ConnPrepareContext); ok {
		statement, err = conn.PrepareContext(ctx, text)
	} else {
		statement, err = t.conn.Prepare(text)
	}
	if err != nil {
		return nil, err
	}
	defer closeAfter(statement, &err, &t.unclean)
	if err := ctx.Err(); err != nil { // a driver need not look
		return nil, err
	}
	var rows driver.Rows
	if s, ok := statement.(driver.StmtQueryContext); ok {
		rows, err = s.QueryContext(ctx, args)
	} else {
		values := make([]driver.Value, len(args))
		for i, arg := range args {
			values[i] = arg.Value
		}
		rows, err = statement.Query(values)
	}
	if err != nil {
		return nil, err
	}
	return readRows(ctx, rows, most, &t.unclean)
}

// closeAfter closes the rows or the statement of a run. An error that the run already has
// stays its error. bad is set if the driver calls the connection bad, also after that one.
func closeAfter(c io.Closer, err *error, bad *bool) {
	closed := c.Close()
	if errors.Is(closed, driver.ErrBadConn) {
		*bad = true
	}
	if *err == nil {
		*err = closed
	}
}

// readRows reads at most most rows and closes rows, once: lib/pq can panic the second time.
// For bad see closeAfter.
func readRows(ctx context.Context, rows driver.Rows, most int, bad *bool) (result []map[string]any, err error) {
	defer closeAfter(rows, &err, bad)
	shape, err := driverRowShape(rows, postgresBinaryType)
	if err != nil {
		return nil, err
	}
	result, err = readBatch(rows, shape, most)
	if ctx.Err() != nil { // as database/sql, whatever the driver made of it
		return nil, ctx.Err()
	}
	return result, err
}

func (t *connTx) Commit() error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	return t.end(driver.Tx.Commit)
}

// Rollback fails too if the context has ended: what the driver then left on the
// connection is unknown.
func (t *connTx) Rollback() error {
	return t.end(func(tx driver.Tx) error {
		if err := tx.Rollback(); err != nil {
			return err
		}
		t.over = true
		return t.ctx.Err()
	})
}

func (t *connTx) end(how func(driver.Tx) error) error {
	tx := t.tx
	if tx == nil {
		return sql.ErrTxDone
	}
	t.tx = nil
	err := how(tx)
	if err != nil {
		t.unclean = true
	}
	return err
}

// contain makes a call of the cleanup to the driver, and reports whether that panicked. The
// cleanup has a goroutine of its own, where the caller of the run cannot recover: a panic
// would end the process. It counts as a cleanup that failed, so the connection is closed.
func contain(call func()) (panicked bool) {
	defer func() { _ = recover() }()
	panicked = true
	call()
	return false
}

// cleanUp reports whether the session is as the run found it, and whether at least a
// ROLLBACK worked. It also runs after ctx has ended. The ROLLBACK is for a driver that
// failed too: lib/pq watches the context of a transaction until the driver is told that it
// is over.
func (t *connTx) cleanUp(good bool) (clean, over bool) {
	if t == nil {
		return good, false
	}
	unsure := t.tx == nil                     // COMMIT worked, or it failed
	if contain(func() { _ = t.Rollback() }) { // does nothing after COMMIT
		good, unsure = false, true
	}
	if t.unclean || !good {
		if unsure && t.unknown {
			t.over = t.rollbackStatement()
		}
		return false, t.over
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.ctx), cleanupTimeout)
	defer cancel()
	contain(func() { clean = t.statement.close(ctx) == nil })
	return clean, t.over
}

// rollbackStatement is for a COMMIT that failed or a Rollback that panicked. For the driver the
// transaction has ended, but on the server it can be open: pgx then closes the connection,
// another driver need not. If it is over there, heldConn.close may not close the connection. A
// ROLLBACK works in both cases.
func (t *connTx) rollbackStatement() (over bool) {
	defer func() { _ = recover() }() // a driver that cannot be used after an error
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.ctx), cleanupTimeout)
	defer cancel()
	_, err := t.ExecContext(ctx, "ROLLBACK")
	return err == nil
}

// heldConn is the driver's connection under a *sql.Conn. A goroutine of its own is in Raw
// until the last call to the driver has returned. Until then database/sql does not use the
// connection, close it or lend it out, also when the run could not wait that long.
type heldConn struct {
	conn driver.Conn
	// direct says that Close closes the network connection, at any time, and does nothing
	// else. That is known of lib/pq. The Close of pgx, or of a driver that the runner does not
	// know, can lead to a pgxpool: it gives the connection back, and the pool lends it out.
	direct      bool
	ended       chan func() (clean, over bool) // the run has: cleans up
	done        chan error                     // Raw has returned
	interrupted chan struct{}                  // interrupt has returned
	closing     atomic.Bool                    // set once: by the cleanup when it is over, or for interrupt
	returning   atomic.Bool                    // set once: by Raw with ErrBadConn, or by the run without Raw
}

func hold(conn *sql.Conn, owned bool) (*heldConn, error) {
	h := &heldConn{ended: make(chan func() (clean, over bool), 1), done: make(chan error, 1), interrupted: make(chan struct{})}
	taken := make(chan struct{})
	go func() {
		// The cleanup contains the panics of the driver. After it database/sql calls the driver
		// here too, to look at the connection or to close it. A panic then ends neither the
		// process nor the wait for done, and the pool does not lend the connection out again.
		err := driver.ErrBadConn
		defer func() {
			_ = recover()
			h.done <- err
		}()
		err = conn.Raw(func(driverConn any) error {
			h.conn = driverConn.(driver.Conn)
			close(taken)
			clean, over := (<-h.ended)()
			if !h.closing.CompareAndSwap(false, true) {
				<-h.interrupted
				clean = false
			}
			if clean {
				return nil
			}
			h.close(over)
			if !h.returning.CompareAndSwap(false, true) && !owned {
				// The caller has its *sql.Conn back. ErrBadConn would close that under a use
				// of it, which can panic. The next use learns from the driver that it is closed.
				return nil
			}
			return driver.ErrBadConn
		})
		if owned {
			_ = conn.Close()
		}
	}()
	select {
	case <-taken:
		return h, nil
	case err := <-h.done:
		return nil, err
	}
}

// letGo gives the connection back if it is good and the cleanup works, or closes it: the
// next borrower must not see this transaction. When the time of the cleanup is up, it
// closes the network connection, which also ends a ROLLBACK that got no answer. If that
// does not end it, or the driver gives no safe way to do it, the run returns, and the
// connection stays held.
func (h *heldConn) letGo(tx *connTx, good bool) {
	h.ended <- func() (clean, over bool) { return tx.cleanUp(good) }
	select {
	case <-h.done:
		return
	case <-time.After(cleanupTimeout):
	}
	if h.closing.CompareAndSwap(false, true) {
		go func() {
			defer close(h.interrupted)
			h.interrupt()
		}()
	}
	select {
	case <-h.done:
		return
	case <-time.After(interruptTimeout):
	}
	if !h.returning.CompareAndSwap(false, true) {
		<-h.done
	}
}

// interrupt closes the network connection of a driver while another goroutine waits
// on it. database/sql cannot, because that goroutine holds its lock. pgx is not safe
// to close from here, but gives out its net.Conn. lib/pq closes its own. Any other driver is
// left alone: its Close could give the connection away during the ROLLBACK.
func (h *heldConn) interrupt() {
	defer func() { _ = recover() }() // a driver with another method of the same name
	if conn := reflect.ValueOf(h.conn).MethodByName("Conn"); conn.IsValid() {
		if pgConn := conn.Call(nil)[0].MethodByName("PgConn"); pgConn.IsValid() {
			if socket, ok := pgConn.Call(nil)[0].Interface().(interface{ Conn() net.Conn }); ok {
				_ = socket.Conn().Close()
				return
			}
		}
	}
	if h.direct {
		_ = h.conn.Close()
	}
}

// close closes the physical connection, which no other goroutine may use meanwhile.
// ErrBadConn alone can be too little. A Close of the caller's that already waits for Raw
// gives the connection back all the same, and one from a pgxpool returns there.
//
// On a driver that the runner does not know, that same Close would keep a connection that
// this one has given to another pool: two would use it. So once the transaction is over,
// ErrBadConn has to do there. If it can be open, a pgxpool ends the connection.
func (h *heldConn) close(over bool) {
	defer func() { _ = recover() }() // a driver that cannot be used after Close
	if pgx, err := newPgxConn(h.conn); err == nil {
		pgx.close()
		return
	}
	if over && !h.direct {
		return
	}
	_ = h.conn.Close()
	// lib/pq tells the pool that it is closed only once it was used after that. After the
	// Close of another driver the connection can be someone else's.
	if used, ok := h.conn.(driver.Pinger); ok && h.direct {
		ctx, cancel := context.WithTimeout(context.Background(), interruptTimeout)
		defer cancel()
		_ = used.Ping(ctx)
	}
}

func driverPackage(driverConn any) string {
	kind := reflect.TypeOf(driverConn)
	for kind != nil && kind.Kind() == reflect.Pointer {
		kind = kind.Elem()
	}
	if kind == nil {
		return ""
	}
	return kind.PkgPath()
}

// discardConn closes the physical connection: database/sql does not reuse one
// that reports ErrBadConn.
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

// pgxStatement is a statement that the server analyzed for this run alone.
//
// pgx runs a prepared statement in place of any query that has the same text, in
// every mode, whether the caller or its own cache prepared it. PostgreSQL can have
// analyzed that one under another time zone or for another cursor. The name of
// this one is random, so nothing else on the connection is run, replaced or closed.
//
// The SDK does not depend on pgx, so the steps that need its types use reflection.
type pgxStatement struct {
	name   string
	driver driver.QueryerContext
	conn   interface {
		Deallocate(ctx context.Context, name string) error
	}
}

func preparePgx(ctx context.Context, driverConn any, sqlText string) (*pgxStatement, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	conn := reflect.ValueOf(driverConn).MethodByName("Conn").Call(nil)[0]
	s := &pgxStatement{name: "kaizen_run_" + hex.EncodeToString(random), driver: driverConn.(driver.QueryerContext)}
	s.conn = conn.Interface().(interface {
		Deallocate(ctx context.Context, name string) error
	})
	prepared := conn.MethodByName("Prepare").Call([]reflect.Value{reflect.ValueOf(ctx), reflect.ValueOf(s.name), reflect.ValueOf(sqlText)})
	if err, _ := prepared[1].Interface().(error); err != nil {
		return nil, err
	}
	return s, nil
}

// read runs the statement and returns at most one row more than most, so that
// the caller sees a result that is too long. For bad see closeAfter.
func (s *pgxStatement) read(ctx context.Context, most int, bad *bool) ([]map[string]any, error) {
	rows, err := s.driver.QueryContext(ctx, s.name, nil)
	if err != nil {
		return nil, err
	}
	return readRows(ctx, rows, most+1, bad)
}

// close removes the statement from the connection. It does nothing the second
// time, or if there is no statement.
func (s *pgxStatement) close(ctx context.Context) error {
	if s == nil || s.conn == nil {
		return nil
	}
	err := s.conn.Deallocate(ctx, s.name)
	if err == nil {
		s.conn = nil
	}
	return err
}
