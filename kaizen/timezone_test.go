package kaizen

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	zoneQuery    = "SELECT pg_catalog.set_config('TimeZone', $1, true)"
	testDriver   = "github.com/kaizen-ai-systems/sdk-go/kaizen"
	chicago      = "America/Chicago"
	noZonedExec  = "a time zone reply requires *sql.DB, *sql.Conn or a type that also implements SQLConnProvider"
	noZonedInput = "a time zone reply requires the lib/pq or pgx v5 database/sql driver"
)

// useZonedDriver lists the fakes of this package as a driver that runs a reply
// with a time zone. named says that they find a statement by its text, as pgx does.
func useZonedDriver(t *testing.T, named bool) {
	t.Helper()
	namedDrivers[testDriver] = named
	t.Cleanup(func() { delete(namedDrivers, testDriver) })
}

type stateError string

func (e stateError) Error() string    { return "state " + string(e) }
func (e stateError) SQLState() string { return string(e) }

// zonedDB is PostgreSQL as verifiedDB is, and answers the zone statement.
type zonedDB struct {
	verifiedDB
	answer      string // the zone that PostgreSQL reports, if not the one it got
	zoneErr     error
	rollbackErr error
	stale       int // connections that fail at BEGIN
	opened      int32
	closed      int32              // database/sql also closes from its own goroutine
	onCall      func(query string) // runs after each statement
	zoneRows    *verifiedRows      // of the zone statement, if not the answer
}

func (d *zonedDB) Connect(context.Context) (driver.Conn, error) { d.opened++; return d, nil }
func (d *zonedDB) Close() error                                 { atomic.AddInt32(&d.closed, 1); return nil }
func (d *zonedDB) Rollback() error {
	defer d.call("rollback")
	_ = d.record("rollback")
	return d.rollbackErr
}
func (d *zonedDB) call(query string) {
	if d.onCall != nil {
		d.onCall(query)
	}
}
func (d *zonedDB) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if d.stale > 0 {
		d.stale--
		return nil, driver.ErrBadConn
	}
	defer d.call("begin")
	if _, err := d.verifiedDB.BeginTx(ctx, opts); err != nil {
		return nil, err
	}
	return d, nil
}
func (d *zonedDB) Commit() error { return d.verifiedDB.Commit() }
func (d *zonedDB) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	defer d.call(q)
	return d.verifiedDB.ExecContext(ctx, q, args)
}
func (d *zonedDB) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	defer d.call("prepare " + q)
	return d.verifiedDB.PrepareContext(ctx, q)
}
func (d *zonedDB) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	defer d.call(q)
	if err := d.record(q, args...); err != nil {
		return nil, err
	}
	if q != zoneQuery {
		return &verifiedRows{&verifiedDB{rows: d.rows}}, nil
	}
	if d.zoneRows != nil {
		return d.zoneRows, nil
	}
	answer := d.answer
	if answer == "" {
		answer, _ = args[0].Value.(string)
	}
	return &verifiedRows{&verifiedDB{columns: []string{"set_config"}, rows: [][]driver.Value{{answer}}}}, d.zoneErr
}

// namedDB is a driver connection with the shape of pgx's.
type namedDB struct {
	zonedDB
	failRun       bool // the prepared statement fails when it runs
	deallocateErr error
}

func (d *namedDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d *namedDB) Conn() *namedConn                             { return &namedConn{d} }

type namedConn struct{ db *namedDB }

func (c *namedConn) Prepare(_ context.Context, name, text string) (*struct{}, error) {
	err := c.db.record("prepare "+text, driver.NamedValue{Value: name})
	if c.db.failRun {
		c.db.fail = name
	}
	return nil, err
}
func (c *namedConn) Deallocate(_ context.Context, name string) error {
	_ = c.db.record("deallocate", driver.NamedValue{Value: name})
	return c.db.deallocateErr
}

func zonedReply() *AkumaInteractiveQueryResponse {
	r := verifiedReply()
	r.TenantScope.Checker = "sql_parser_pg+session_tz"
	r.Reporting = &AkumaReportingReceipt{Verified: true, Checker: "reporting_ast_pg", Rules: AkumaReportingRules{Measures: []string{}}, Timezone: chicago}
	return r
}

func runZoned(db SQLTxBeginner, reply *AkumaInteractiveQueryResponse, opts ExecuteVerifiedOptions) ([]map[string]any, error) {
	opts.TenantID = "a"
	return new(AkumaClient).ExecuteVerified(context.Background(), db, reply, opts)
}

func TestExecuteVerifiedTimezone(t *testing.T) {
	useZonedDriver(t, false)
	d := &zonedDB{}
	db := sql.OpenDB(d)
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := [][]any{{"begin"}, {timeoutQuery, "5000ms"}, {zoneQuery, chicago}, {settingQuery, "app.tenant", "a"},
		{prepareSQL}, {verifiedSQL}, {"close"}, {"close stmt"}, {"commit"}}
	for name, target := range map[string]SQLTxBeginner{"*sql.DB": db, "*sql.Conn": conn, "a type with both interfaces": txAndConn{txOnly{db}, db}} {
		d.calls = nil
		rows, err := runZoned(target, zonedReply(), ExecuteVerifiedOptions{RLSSetting: "app.tenant", ExpectedTimezone: chicago})
		if err != nil || rows == nil || !reflect.DeepEqual(d.calls, want) || d.closed != 0 {
			t.Errorf("%s: %v, calls %q, closed %d, %v", name, rows, d.calls, d.closed, err)
		}
	}
	if err := conn.Close(); err != nil || db.Stats().InUse != 0 {
		t.Errorf("the runner closed the caller's connection or kept its own: %v, %+v", err, db.Stats())
	}
}

func TestExecuteVerifiedTimezoneUnsupported(t *testing.T) {
	useZonedDriver(t, false)
	other := errors.New("connection lost")
	for name, tc := range map[string]struct {
		db   zonedDB
		code string
		want error
	}{
		"refused":             {db: zonedDB{zoneErr: stateError("22023")}, code: "TIMEZONE_UNSUPPORTED"},
		"another name is set": {db: zonedDB{answer: "UTC"}, code: "TIMEZONE_UNSUPPORTED"},
		"another state":       {db: zonedDB{zoneErr: stateError("57014")}, want: stateError("57014")},
		"no state":            {db: zonedDB{zoneErr: other}, want: other},
	} {
		d := tc.db
		db := sql.OpenDB(&d)
		rows, err := runZoned(db, zonedReply(), ExecuteVerifiedOptions{})
		var k *KaizenError
		if rows != nil || tc.code != "" && (!errors.As(err, &k) || k.Code != tc.code) || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, %v", name, rows, err)
		}
		if want := [][]any{{"begin"}, {timeoutQuery, "5000ms"}, {zoneQuery, chicago}, {"rollback"}}; !reflect.DeepEqual(d.calls, want) || d.closed != 0 {
			t.Errorf("%s: calls %q, closed %d", name, d.calls, d.closed)
		}
		db.Close()
	}
}

func TestExecuteVerifiedTimezoneRefusals(t *testing.T) {
	d := &zonedDB{}
	db := sql.OpenDB(d)
	defer db.Close()
	refuse := func(name string, target SQLTxBeginner, reply *AkumaInteractiveQueryResponse, o ExecuteVerifiedOptions, code, message string) {
		t.Helper()
		_, err := runZoned(target, reply, o)
		var k *KaizenError
		if !errors.As(err, &k) || k.Code != code || message != "" && k.Message != message || len(d.calls) != 0 {
			t.Errorf("%s: %v, calls %q", name, err, d.calls)
		}
	}
	refuse("an unlisted driver", db, zonedReply(), ExecuteVerifiedOptions{}, "INVALID_REQUEST", noZonedInput)
	if stats := db.Stats(); stats.InUse != 0 {
		t.Errorf("a connection stayed out: %+v", stats)
	}
	useZonedDriver(t, false)
	spy := &spyBeginner{db: db, conn: func(context.Context) (*sql.Conn, error) { return nil, errors.New("no connection") }}
	refuse("BeginTx only", txOnly{spy}, zonedReply(), ExecuteVerifiedOptions{}, "INVALID_REQUEST", noZonedExec)
	if spy.begins != 0 || spy.conns != 0 {
		t.Errorf("BeginTx %d, Conn %d", spy.begins, spy.conns)
	}
	if _, err := runZoned(spy, zonedReply(), ExecuteVerifiedOptions{}); err == nil || spy.begins != 0 || spy.conns != 1 || len(d.calls) != 0 {
		t.Errorf("both interfaces: BeginTx %d, Conn %d, calls %q, %v", spy.begins, spy.conns, d.calls, err)
	}
	refuse("another zone", db, zonedReply(), ExecuteVerifiedOptions{ExpectedTimezone: "UTC"}, "TIMEZONE_MISMATCH", "")
	refuse("no zone", db, verifiedReply(), ExecuteVerifiedOptions{ExpectedTimezone: "UTC"}, "TIMEZONE_MISMATCH", "")
	refuse("no zone on MySQL", db, mysqlVerifiedReply(), ExecuteVerifiedOptions{ExpectedTimezone: "UTC"}, "TIMEZONE_MISMATCH", "")
}

// A type with both interfaces runs a reply with a time zone on its Conn. When
// that leads to another database, the verified SQL is never sent.
func TestExecuteVerifiedTimezoneOnMySQL(t *testing.T) {
	pg, my := &zonedDB{}, &mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(0)}
	pgDB, myDB := sql.OpenDB(pg), sql.OpenDB(my)
	defer pgDB.Close()
	defer myDB.Close()
	my.failures = map[string]error{timeoutQuery: errors.New("Error 1064")}
	for _, listed := range []bool{false, true} {
		if listed {
			useZonedDriver(t, false)
		}
		spy := &spyBeginner{db: pgDB, conn: myDB.Conn}
		_, err := runZoned(spy, zonedReply(), ExecuteVerifiedOptions{})
		if err == nil || spy.begins != 0 || spy.conns != 1 || len(pg.calls) != 0 || strings.Contains(fmt.Sprint(my.calls), verifiedSQL) {
			t.Errorf("BeginTx %d, Conn %d, calls %q %q, %v", spy.begins, spy.conns, pg.calls, my.calls, err)
		}
	}
}

// On a driver that finds statements by their text, the SQL runs under a new name
// each time and the statement is gone after the run.
func TestExecuteVerifiedNamedStatement(t *testing.T) {
	useZonedDriver(t, true)
	d := &namedDB{}
	db := sql.OpenDB(d)
	defer db.Close()
	names := map[any]bool{}
	for i := 0; i < 3; i++ {
		d.calls = nil
		if _, err := runZoned(db, zonedReply(), ExecuteVerifiedOptions{}); err != nil {
			t.Fatal(err)
		}
		name := d.calls[3][1]
		names[name] = true
		want := [][]any{{"begin"}, {timeoutQuery, "5000ms"}, {zoneQuery, chicago}, {prepareSQL, name}, {name}, {"commit"}, {"deallocate", name}}
		if text, _ := name.(string); !strings.HasPrefix(text, "kaizen_run_") || len(text) != 43 || !reflect.DeepEqual(d.calls, want) {
			t.Fatalf("calls %q", d.calls)
		}
	}
	if len(names) != 3 || d.closed != 0 {
		t.Errorf("names %v, closed %d", names, d.closed)
	}
	// Without a zone too: the caller can have run the same text under another one.
	d.calls = nil
	if _, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{}); err != nil || len(d.calls) != 6 ||
		!reflect.DeepEqual(d.calls[2:], [][]any{{prepareSQL, d.calls[3][0]}, {d.calls[3][0]}, {"commit"}, {"deallocate", d.calls[3][0]}}) || names[d.calls[3][0]] {
		t.Errorf("no zone: %q, %v", d.calls, err)
	}
	// A statement that may still exist closes its connection. The rows are good.
	d.deallocateErr = errors.New("lost")
	if rows, err := runZoned(db, zonedReply(), ExecuteVerifiedOptions{}); err != nil || rows == nil || d.closed == 0 || db.Stats().OpenConnections != 0 {
		t.Errorf("deallocate failed: %v, closed %d, %v", rows, d.closed, err)
	}
	d.deallocateErr, d.calls, d.fail, d.closed = nil, nil, prepareSQL, 0
	if _, err := runZoned(db, zonedReply(), ExecuteVerifiedOptions{}); err == nil || d.calls[len(d.calls)-1][0] != "rollback" || d.closed != 0 {
		t.Errorf("prepare failed: %q, closed %d, %v", d.calls, d.closed, err)
	}
	// After a failed query the statement goes too, once the transaction is over.
	d.calls, d.fail, d.failRun = nil, "", true
	_, err := runZoned(db, zonedReply(), ExecuteVerifiedOptions{})
	if last := d.calls[len(d.calls)-2:]; err == nil || last[0][0] != "rollback" || !reflect.DeepEqual(last[1], []any{"deallocate", d.fail}) || d.closed != 0 {
		t.Errorf("query failed: %q, closed %d, %v", d.calls, d.closed, err)
	}
	// The Close of pgx can lead to a pgxpool. So on a pgx of another shape, only database/sql
	// calls it once the transaction is over.
	d.calls, d.fail, d.failure, d.failRun = nil, timeoutQuery, driver.ErrBadConn, false
	if _, err := runZoned(db, zonedReply(), ExecuteVerifiedOptions{}); err != driver.ErrBadConn || d.closed != 1 || db.Stats().OpenConnections != 0 {
		t.Errorf("a bad connection: %q, closed %d, %v", d.calls, d.closed, err)
	}
}

// When the end of a transaction is uncertain, the runner closes the connection it
// holds: the caller's own too. On another type it can only roll back.
func TestExecuteVerifiedPostgresCleanup(t *testing.T) {
	useZonedDriver(t, false)
	steps := []string{"begin", timeoutQuery, zoneQuery, settingQuery, prepareSQL, verifiedSQL, "close", "close stmt", "commit"}
	run := func(d *zonedDB, reply *AkumaInteractiveQueryResponse, ctx context.Context) (string, error) {
		db := sql.OpenDB(d)
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = new(AkumaClient).ExecuteVerified(ctx, conn, reply, ExecuteVerifiedOptions{TenantID: "a", RLSSetting: "app.tenant"})
		state := "open"
		if errors.Is(conn.Close(), sql.ErrConnDone) {
			state = "closed"
		}
		if inUse := db.Stats().InUse; inUse != 0 {
			t.Errorf("%d connections in use", inUse)
		}
		return state, err
	}
	for _, step := range steps {
		for name, reply := range map[string]*AkumaInteractiveQueryResponse{"zone": zonedReply(), "no zone": verifiedReply()} {
			if step == zoneQuery && name == "no zone" {
				continue
			}
			name += ", " + step
			// The step fails and the rollback works. A failed COMMIT has no rollback.
			d := &zonedDB{verifiedDB: verifiedDB{fail: step}}
			want := "open"
			if step == "commit" {
				want = "closed"
			}
			if state, err := run(d, reply, context.Background()); err == nil || state != want {
				t.Errorf("%s fails: %s, %v", name, state, err)
			}
			// The step and the rollback fail.
			d = &zonedDB{verifiedDB: verifiedDB{fail: step}, rollbackErr: errors.New("rollback failed")}
			want = "closed"
			if step == "begin" {
				want = "open" // There is no transaction.
			}
			if state, err := run(d, reply, context.Background()); err == nil || err.Error() != step || state != want {
				t.Errorf("%s and ROLLBACK fail: %s, %v", name, state, err)
			}
		}
	}
	// The caller cancels after each statement.
	for i, step := range []string{"begin", timeoutQuery, zoneQuery, settingQuery, prepareSQL} {
		ctx, cancel := context.WithCancel(context.Background())
		d := &zonedDB{onCall: func(q string) {
			if q == step {
				cancel()
			}
		}}
		state, err := run(d, zonedReply(), ctx)
		sent := d.calls[:len(d.calls)-1] // but the ROLLBACK
		if step == prepareSQL {
			sent = d.calls[:len(d.calls)-2] // nor the end of the statement
		}
		if err != context.Canceled || state != "closed" || len(sent) != i+1 {
			t.Errorf("canceled after %s: %s, %v, %q", step, state, err, d.calls)
		}
		cancel()
	}
	// The same on a *sql.Conn, for a runner that prepares there.
	preparing, prepared := context.WithCancel(context.Background())
	onConn := &zonedDB{onCall: func(string) { prepared() }}
	pool := sql.OpenDB(onConn)
	defer pool.Close()
	conn, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := queryVerified(preparing, conn, verifiedSQL, mysqlBinaryType, nil); err != context.Canceled || !reflect.DeepEqual(onConn.calls, [][]any{{prepareSQL}, {"close stmt"}}) {
		t.Errorf("canceled after prepare on a *sql.Conn: %v, %q", err, onConn.calls)
	}
	// A driver can end the read with an error of its own.
	reading, stop := context.WithCancel(context.Background())
	stopped := &zonedDB{verifiedDB: verifiedDB{fail: "next", onRun: stop}}
	if state, err := run(stopped, zonedReply(), reading); err != context.Canceled || state != "closed" {
		t.Errorf("canceled during the read: %s, %v", state, err)
	}
	// The context ends during BEGIN, so a transaction can be open. The caller closes the
	// connection at that moment, and it does not go back to the pool.
	beginning, canceled := context.WithCancel(context.Background())
	d := &zonedDB{verifiedDB: verifiedDB{fail: "begin"}}
	begun := sql.OpenDB(d)
	defer begun.Close()
	if conn, err = begun.Conn(context.Background()); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	d.onCall = func(string) {
		go func() { closed <- conn.Close() }()
		time.Sleep(10 * time.Millisecond) // for Close to claim the connection
		canceled()
	}
	if _, err := new(AkumaClient).ExecuteVerified(beginning, conn, zonedReply(), ExecuteVerifiedOptions{TenantID: "a"}); err == nil || <-closed != nil || atomic.LoadInt32(&d.closed) == 0 {
		t.Errorf("canceled during BEGIN: closed %d, %v", d.closed, err)
	}
	// Nothing was sent.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d = &zonedDB{}
	if state, err := run(d, zonedReply(), ctx); !errors.Is(err, context.Canceled) || state != "open" || len(d.calls) != 0 {
		t.Errorf("canceled before: %s, %q, %v", state, d.calls, err)
	}
	// A type of the caller's keeps its connection, as before.
	d = &zonedDB{verifiedDB: verifiedDB{fail: verifiedSQL}, rollbackErr: errors.New("rollback failed")}
	db := sql.OpenDB(d)
	defer db.Close()
	if _, err := runZoned(txOnly{db}, verifiedReply(), ExecuteVerifiedOptions{}); err == nil || d.closed != 0 {
		t.Errorf("BeginTx only: closed %d, %v", d.closed, err)
	}
}

// A transaction ends once, and not with COMMIT after its context.
func TestConnTxEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d := &zonedDB{}
	tx := &connTx{ctx: ctx, tx: d}
	if err := tx.Commit(); err != context.Canceled || len(d.calls) != 0 {
		t.Errorf("COMMIT after the context: %v, %q", err, d.calls)
	}
	if err := tx.Rollback(); err != context.Canceled || !tx.unclean {
		t.Errorf("ROLLBACK after the context: %v, unclean %t", err, tx.unclean)
	}
	tx.ctx = context.Background()
	if commit, rollback := tx.Commit(), tx.Rollback(); commit != sql.ErrTxDone || rollback != sql.ErrTxDone || len(d.calls) != 1 {
		t.Errorf("after the end: %v, %v, %q", commit, rollback, d.calls)
	}
	(&heldConn{conn: struct{ driver.Conn }{}}).close(false) // A driver that panics does not end the process.
}

// lib/pq starts a goroutine with the transaction. It ends with COMMIT or ROLLBACK. If the
// context ends first, it asks the server to cancel what the connection does then.
type watchedDB struct {
	zonedDB
	watching, asked atomic.Int32
	ended           chan struct{}
}

func (d *watchedDB) Connect(context.Context) (driver.Conn, error) { d.opened++; return d, nil }
func (d *watchedDB) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if _, err := d.zonedDB.BeginTx(ctx, opts); err != nil {
		return nil, err
	}
	d.ended = make(chan struct{}, 1)
	d.watching.Add(1)
	go func() {
		defer d.watching.Add(-1)
		select {
		case <-d.ended:
		case <-ctx.Done():
			d.asked.Add(1)
		}
	}()
	return d, nil
}
func (d *watchedDB) Commit() error   { d.ended <- struct{}{}; return d.zonedDB.Commit() }
func (d *watchedDB) Rollback() error { d.ended <- struct{}{}; return d.zonedDB.Rollback() }

// The driver's transaction ends with the run, whatever the driver reported and however
// long the caller's context lives. A connection that the driver called bad is closed, also
// when it could still roll back, and the next borrower gets another one.
func TestExecuteVerifiedEndsTheDriverTransaction(t *testing.T) {
	useZonedDriver(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, step := range []string{"nothing", timeoutQuery, zoneQuery, settingQuery, prepareSQL, verifiedSQL, "next", "close", "close stmt", "commit"} {
		for _, own := range []bool{false, true} {
			d := &watchedDB{zonedDB: zonedDB{verifiedDB: verifiedDB{fail: step, failure: driver.ErrBadConn}}}
			db := sql.OpenDB(d)
			var target SQLTxBeginner = db
			if own {
				conn, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				target = conn
			}
			_, err := new(AkumaClient).ExecuteVerified(ctx, target, zonedReply(), ExecuteVerifiedOptions{TenantID: "a", RLSSetting: "app.tenant"})
			if conn, ok := target.(*sql.Conn); ok {
				conn.Close()
			}
			kept, closed := 0, atomic.LoadInt32(&d.closed) != 0
			if step == "nothing" {
				kept = 1
			}
			if stats := db.Stats(); stats.InUse != 0 || stats.OpenConnections != kept || closed == (kept == 1) {
				t.Errorf("%s, own connection %t: %+v, closed %t", step, own, stats, closed)
			}
			next, borrowed := db.Conn(ctx)
			if borrowed != nil || d.opened != int32(2-kept) {
				t.Fatalf("%s, own connection %t: the next borrower, %d connections: %v", step, own, d.opened, borrowed)
			}
			next.Close()
			if step == "nothing" && err != nil || step != "nothing" && err != driver.ErrBadConn {
				t.Errorf("%s, own connection %t: %v", step, own, err)
			}
			for start := time.Now(); d.watching.Load() != 0 && time.Since(start) < time.Second; {
				time.Sleep(time.Millisecond)
			}
			if d.watching.Load() != 0 || d.asked.Load() != 0 {
				t.Errorf("%s, own connection %t: %d goroutines are left, %d asked to cancel", step, own, d.watching.Load(), d.asked.Load())
			}
			db.Close()
		}
	}
}

// A driver can call the connection bad when it closes the rows or the statement of a run that
// has failed already. The caller gets the first error, and the next borrower another
// connection. After any other error of the closing the connection stays.
func TestExecuteVerifiedBadConnectionAfterAnError(t *testing.T) {
	twice := []string{"id", "id"}
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("lib/pq %t", listed), func(t *testing.T) {
			steps := []string{"close", "close stmt"}
			if listed {
				useZonedDriver(t, false)
				steps = append(steps, zoneQuery)
			}
			for _, step := range steps {
				for _, failure := range []error{driver.ErrBadConn, fmt.Errorf("lost: %w", driver.ErrBadConn), errors.New("refused")} {
					for _, own := range []bool{false, true} {
						name := fmt.Sprintf("%s: %v, own connection %t", step, failure, own)
						d, reply := &zonedDB{verifiedDB: verifiedDB{columns: twice, fail: step, failure: failure}}, verifiedReply()
						if step == zoneQuery {
							d.zoneRows = &verifiedRows{&verifiedDB{columns: twice, fail: "close", failure: failure}}
							d.fail, reply = "", zonedReply()
						}
						db := sql.OpenDB(d)
						var target SQLTxBeginner = db
						if own {
							conn, err := db.Conn(context.Background())
							if err != nil {
								t.Fatal(err)
							}
							target = conn
						}
						if rows, err := runZoned(target, reply, ExecuteVerifiedOptions{}); rows != nil || !hasCode(err, "INVALID_RESPONSE") || d.calls[len(d.calls)-1][0] != "rollback" {
							t.Errorf("%s: %v, %v, %q", name, rows, err, d.calls)
						}
						bad, want := errors.Is(failure, driver.ErrBadConn), error(nil)
						if bad {
							want = sql.ErrConnDone
						}
						if conn, ok := target.(*sql.Conn); ok {
							if err := conn.Close(); err != want {
								t.Errorf("%s: the caller's connection: %v", name, err)
							}
						}
						if stats, closed := db.Stats(), d.closed != 0; stats.InUse != 0 || closed != bad || stats.OpenConnections == 0 != bad {
							t.Errorf("%s: closed %d times, %+v", name, d.closed, stats)
						}
						d.columns, d.fail, d.zoneRows = nil, "", nil
						if _, err := runZoned(db, reply, ExecuteVerifiedOptions{}); err != nil || d.opened == 2 != bad {
							t.Errorf("%s: the next run: %v, %d connections", name, err, d.opened)
						}
						db.Close()
					}
				}
			}
		})
	}
}

// leasedDB is a pgxpool below database/sql. Its connections are in a wrapper that hides pgx's
// Conn method, so the runner does not know them. Close gives a connection back, and the pool
// lends it to someone else at once. If a transaction is open, it ends the connection.
type leasedDB struct {
	failure error         // of the SQL on the first connection
	commit  error         // of the COMMIT there, if the SQL works
	panics  bool          // the ROLLBACK does that, if the SQL fails
	open    bool          // the server's transaction is then still open
	broken  bool          // the driver then panics
	result  error         // of the ROLLBACK there
	rolling chan struct{} // closed when that one starts, or the COMMIT that fails
	answer  chan struct{} // ends it
	conns   []*leasedConn
	mu      sync.Mutex
	misused []string
}

type leasedConn struct {
	verifiedDB
	pool                             *leasedDB
	commit                           error // of the next one
	open, busy, released, terminated atomic.Bool
}

func (d *leasedDB) Driver() driver.Driver { return nil }
func (d *leasedDB) Connect(context.Context) (driver.Conn, error) {
	conn := &leasedConn{pool: d}
	if len(d.conns) == 0 {
		if conn.commit = d.commit; d.commit == nil {
			conn.fail, conn.failure = verifiedSQL, d.failure
		}
	}
	d.conns = append(d.conns, conn)
	return conn, nil
}

func (d *leasedDB) misuse(what string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.misused = append(d.misused, what)
}

// use is each call of the driver but Close.
func (c *leasedConn) use(what string) error {
	if c.busy.Load() {
		c.pool.misuse(what + " during the ROLLBACK")
	}
	if c.released.Load() && !c.terminated.Load() {
		c.pool.misuse(what + " after the release")
	}
	if c.terminated.Load() {
		return driver.ErrBadConn
	}
	return nil
}
func (c *leasedConn) Close() error {
	if c.busy.Load() {
		c.pool.misuse("Close during the ROLLBACK")
	}
	if !c.released.Swap(true) && c.open.Load() {
		c.terminated.Store(true)
	}
	return nil
}
func (c *leasedConn) Ping(context.Context) error {
	if c.released.Load() {
		c.pool.misuse("Ping after Close")
	}
	return c.use("Ping")
}
func (c *leasedConn) ResetSession(context.Context) error { return c.use("ResetSession") }
func (c *leasedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.use("BEGIN"); err != nil {
		return nil, err
	}
	if c.open.Swap(true) {
		c.pool.misuse("BEGIN in an open transaction")
	}
	_, err := c.verifiedDB.BeginTx(ctx, opts)
	return c, err
}
func (c *leasedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.use(q); err != nil {
		return nil, err
	}
	if q == "ROLLBACK" {
		if c.pool.commit == nil && !c.pool.panics {
			c.pool.misuse("a second ROLLBACK")
		}
		if c.pool.broken {
			panic("the driver")
		}
		if err := errors.Join(ctx.Err(), c.pool.result); err != nil {
			return nil, err
		}
		c.open.Store(false)
	}
	return c.verifiedDB.ExecContext(ctx, q, args)
}
func (c *leasedConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	if err := c.use(q); err != nil {
		return nil, err
	}
	return c.verifiedDB.PrepareContext(ctx, q)
}
func (c *leasedConn) Commit() error {
	err := c.commit
	c.commit = nil
	c.open.Store(err != nil && c.pool.open)
	if err != nil {
		close(c.pool.rolling)
		<-c.pool.answer
		return err
	}
	return c.use("COMMIT")
}
func (c *leasedConn) Rollback() error {
	if err := c.use("ROLLBACK"); err != nil {
		return err
	}
	c.busy.Store(true)
	close(c.pool.rolling)
	<-c.pool.answer
	c.busy.Store(false)
	c.fail = ""
	if c.pool.panics {
		c.open.Store(c.pool.open)
		panic("the driver")
	}
	c.open.Store(c.pool.result != nil)
	return c.pool.result
}

// One of the two pools has the connection at any time, never both, and never with an open
// transaction. The runner does not call Close during the ROLLBACK, however long that takes,
// and does not use the connection after it.
func TestExecuteVerifiedLeasedConnection(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	for name, tc := range map[string]struct {
		failure, commit, result              error
		canceled, late, panics, open, broken bool // late: the ROLLBACK ends after the run
	}{
		"it works":                     {failure: refused},
		"it works, but canceled":       {failure: refused, canceled: true},
		"it works on a bad connection": {failure: driver.ErrBadConn},
		"it works late":                {failure: refused, late: true},
		"it fails":                     {failure: refused, result: errors.New("lost")},
		"it fails late":                {failure: refused, result: errors.New("lost"), late: true},
		"COMMIT fails":                 {commit: refused},
		"COMMIT fails, and canceled":   {commit: refused, canceled: true},
		"COMMIT on a bad connection":   {commit: driver.ErrBadConn},
		"COMMIT fails, still open":     {commit: refused, open: true},
		"COMMIT fails, then ROLLBACK":  {commit: refused, open: true, result: errors.New("lost")},
		"COMMIT breaks the driver":     {commit: refused, open: true, broken: true},
		"it panics":                    {failure: refused, panics: true, open: true},
		"it panics, but worked":        {failure: refused, panics: true},
		"it panics, and canceled":      {failure: refused, panics: true, open: true, canceled: true},
		"it panics late":               {failure: refused, panics: true, open: true, late: true},
		"it panics, then fails":        {failure: refused, panics: true, open: true, result: errors.New("lost")},
		"it panics twice":              {failure: refused, panics: true, open: true, broken: true},
	} {
		for _, user := range []string{"the pool", "own connection", "own connection, closed meanwhile"} {
			name, tc, user := name, tc, user
			t.Run(name+", "+user, func(t *testing.T) {
				t.Parallel()
				d := &leasedDB{failure: tc.failure, commit: tc.commit, panics: tc.panics, open: tc.open, broken: tc.broken, result: tc.result, rolling: make(chan struct{}), answer: make(chan struct{})}
				db := sql.OpenDB(d)
				defer db.Close()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var target SQLTxBeginner = db
				var conn *sql.Conn
				if user != "the pool" {
					var err error
					if conn, err = db.Conn(ctx); err != nil {
						t.Fatal(err)
					}
					target = conn
				}
				ran, closed := make(chan error, 1), make(chan struct{})
				go func() {
					_, err := new(AkumaClient).ExecuteVerified(ctx, target, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
					ran <- err
				}()
				<-d.rolling
				if tc.canceled {
					cancel()
				}
				if user == "own connection, closed meanwhile" {
					go func() { defer close(closed); _ = conn.Close() }()
					time.Sleep(20 * time.Millisecond) // for Close to claim the connection
				}
				if !tc.late {
					close(d.answer)
				}
				if err := <-ran; err == nil || err != tc.failure && err != tc.commit {
					t.Errorf("the run: %v", err)
				}
				if tc.late {
					close(d.answer)
				}
				if user == "own connection" {
					_ = conn.Close()
				} else if conn != nil {
					<-closed
				}
				for start := time.Now(); db.Stats().InUse != 0 && time.Since(start) < interruptTimeout; {
					time.Sleep(time.Millisecond)
				}
				// The next run gets the connection only if the run did not give it away.
				_, err := new(AkumaClient).ExecuteVerified(context.Background(), db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
				first, kept, lost := d.conns[0], len(d.conns) == 1, tc.result != nil || tc.broken
				mayKeep := !lost && (name == "it works" || user == "own connection, closed meanwhile" || tc.late && conn != nil)
				if err != nil || kept != mayKeep || first.released.Load() == kept || first.terminated.Load() != lost || db.Stats().OpenConnections != 1 {
					t.Errorf("the next run: %v, %d connections, the first released %t, terminated %t, %+v", err, len(d.conns), first.released.Load(), first.terminated.Load(), db.Stats())
				}
				d.mu.Lock()
				defer d.mu.Unlock()
				if len(d.misused) != 0 {
					t.Errorf("%q", d.misused)
				}
			})
		}
	}
}

// A panic of the driver reaches the caller, and nobody gets the connection after it. That is
// so also if the cleanup then panics too.
func TestExecuteVerifiedDriverPanics(t *testing.T) {
	useZonedDriver(t, false)
	for i := 0; i < 4; i++ {
		own, twice := i%2 == 1, i > 1
		d := &zonedDB{onCall: func(q string) {
			if q == zoneQuery {
				panic("driver")
			}
			if q == "rollback" && twice {
				panic("cleanup")
			}
		}}
		db := sql.OpenDB(d)
		var target SQLTxBeginner = db
		if own {
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			target = conn
		}
		func() {
			defer func() {
				if got := recover(); got != "driver" {
					t.Errorf("own connection %t, twice %t: recovered %v", own, twice, got)
				}
			}()
			_, _ = runZoned(target, zonedReply(), ExecuteVerifiedOptions{})
		}()
		if stats := db.Stats(); stats.OpenConnections != 0 || atomic.LoadInt32(&d.closed) == 0 || d.calls[len(d.calls)-1][0] != "rollback" {
			t.Errorf("own connection %t, twice %t: %+v, closed %d, %q", own, twice, stats, d.closed, d.calls)
		}
		db.Close()
	}
}

// panickingDB opens connections of pgx's shape. Only the first is special.
type panickingDB struct {
	first *fakePgx
	conns []*fakePgx
}

func (d *panickingDB) Driver() driver.Driver { return fakeDriver{} }
func (d *panickingDB) Connect(ctx context.Context) (driver.Conn, error) {
	conn := d.first
	if len(d.conns) != 0 {
		conn = newFakePgx(1)
	}
	d.conns = append(d.conns, conn)
	return conn.Connect(ctx)
}

// The cleanup has a goroutine of its own, where a panic of the driver would end the process. It
// is a cleanup that failed instead: the run returns what it has, also when the panic comes
// after the time of the cleanup, and nobody gets the connection after it.
func TestExecuteVerifiedCleanupPanics(t *testing.T) {
	allowFakes(t)
	const forget, unsent, worked, closing, late = "forget " + verifiedSQL, "before it is sent", "after it worked", "when the socket closes", "after the run"
	for name, tc := range map[string]struct {
		at      string // the statement that panics
		failure error  // of the SQL
		when    []string
	}{
		"ROLLBACK":                  {"ROLLBACK", errors.New("refused"), []string{unsent, worked}}, // for the others see stuckDB
		"deallocate":                {forget, nil, []string{unsent, worked, closing, late}},
		"deallocate after ROLLBACK": {forget, errors.New("refused"), []string{unsent, worked}},
	} {
		for _, when := range tc.when {
			for _, user := range []string{"the pool", "own connection", "own connection, closed meanwhile"} {
				tc, when, user := tc, when, user
				t.Run(fmt.Sprintf("%s, %s, %s", name, when, user), func(t *testing.T) {
					t.Parallel()
					first, reached, answer := newFakePgx(1), make(chan struct{}), make(chan struct{})
					if tc.failure != nil {
						first.fail["run "+verifiedSQL] = tc.failure
					}
					hook := func(statement string) {
						if statement == tc.at {
							close(reached)
							<-answer
							panic("driver")
						}
					}
					if first.before = hook; when == worked {
						first.before, first.after = nil, hook
					}
					if when == closing {
						socket, server := net.Pipe()
						first.socket = socket
						go func() { _, _ = server.Read(make([]byte, 1)); close(answer) }()
					}
					d := &panickingDB{first: first}
					db := sql.OpenDB(d)
					defer db.Close()
					var target SQLTxBeginner = db
					var conn *sql.Conn
					if user != "the pool" {
						var err error
						if conn, err = db.Conn(context.Background()); err != nil {
							t.Fatal(err)
						}
						target = conn
					}
					var rows []map[string]any
					var err error
					done, closed := make(chan struct{}), make(chan error, 1)
					go func() {
						defer close(done)
						rows, err = runZoned(target, verifiedReply(), ExecuteVerifiedOptions{})
					}()
					<-reached
					if user == "own connection, closed meanwhile" {
						go func() { closed <- conn.Close() }()
						time.Sleep(20 * time.Millisecond) // for Close to claim the connection
					}
					started := time.Now()
					if when == unsent || when == worked {
						close(answer)
					}
					<-done
					took, waits := time.Since(started), when == closing || when == late
					if err != tc.failure || reflect.DeepEqual(rows, []map[string]any{{"id": int64(0)}}) != (err == nil) {
						t.Errorf("the run: %v, %v", rows, err)
					}
					if took > cleanupTimeout-time.Second != waits || took > cleanupTimeout+2*interruptTimeout {
						t.Errorf("the run took %s", took)
					}
					if when == late {
						close(answer)
					}
					switch user {
					case "own connection":
						want := sql.ErrConnDone
						if when == late {
							want = nil // The caller had its connection back before the panic.
						}
						if err := conn.Close(); err != want {
							t.Errorf("the caller's Close: %v", err)
						}
					case "own connection, closed meanwhile":
						if err := <-closed; err != nil {
							t.Errorf("Close came too late: %v", err)
						}
					}
					for start := time.Now(); db.Stats().InUse != 0 && time.Since(start) < interruptTimeout; {
						time.Sleep(time.Millisecond)
					}
					// Nothing uses the connection after the panic, and it is closed.
					if last := first.calls[len(first.calls)-2:]; !reflect.DeepEqual(last, []string{tc.at, "close"}) {
						t.Errorf("calls %q", first.calls)
					}
					if _, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{}); err != nil || len(d.conns) != 2 || db.Stats().OpenConnections != 1 || db.Stats().InUse != 0 {
						t.Errorf("the next run: %v, %d connections, %+v", err, len(d.conns), db.Stats())
					}
				})
			}
		}
	}
}

// brokenDB opens a first connection that panics also where database/sql calls the driver.
type brokenDB struct {
	inClose, inIsValid bool
	opened             int
}

type brokenConn struct {
	*zonedDB
	pool *brokenDB
}

func (d *brokenDB) Driver() driver.Driver { return nil }
func (d *brokenDB) Connect(context.Context) (driver.Conn, error) {
	if d.opened++; d.opened > 1 {
		return &zonedDB{}, nil
	}
	conn := &zonedDB{}
	if d.inClose {
		conn.fail = verifiedSQL
		conn.onCall = func(q string) {
			if q == "rollback" {
				panic("driver")
			}
		}
	}
	return brokenConn{conn, d}, nil
}
func (c brokenConn) Close() error {
	if c.pool.inClose {
		panic("driver")
	}
	return nil
}
func (c brokenConn) IsValid() bool {
	if c.pool.inIsValid {
		panic("driver")
	}
	return true
}

// After the cleanup database/sql calls the driver in the same goroutine. A panic there does not
// end the process either, the run does not wait for its time to be up, and the pool does not
// lend the connection out again.
func TestExecuteVerifiedPanicsUnderThePool(t *testing.T) {
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("lib/pq %t", listed), func(t *testing.T) {
			if listed {
				useZonedDriver(t, false)
			}
			for name, tc := range map[string]struct {
				inClose, own bool
			}{
				"Close":                 {inClose: true},
				"Close, own connection": {inClose: true, own: true},
				"IsValid":               {}, // On its own connection the caller makes that call.
			} {
				d := &brokenDB{inClose: tc.inClose, inIsValid: !tc.inClose}
				db := sql.OpenDB(d)
				var target SQLTxBeginner = db
				var conn *sql.Conn
				if tc.own {
					var err error
					if conn, err = db.Conn(context.Background()); err != nil {
						t.Fatal(err)
					}
					target = conn
				}
				started := time.Now()
				_, err := runZoned(target, verifiedReply(), ExecuteVerifiedOptions{})
				if took := time.Since(started); (err != nil) != tc.inClose || err != nil && err.Error() != verifiedSQL || took > cleanupTimeout-time.Second {
					t.Errorf("%s: %v after %s", name, err, took)
				}
				if tc.own {
					if err := conn.Close(); err != sql.ErrConnDone {
						t.Errorf("%s: the caller's Close: %v", name, err)
					}
				}
				if _, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{}); err != nil || d.opened != 2 {
					t.Errorf("%s: the next run: %v, %d connections", name, err, d.opened)
				}
				db.Close()
			}
		})
	}
}

// A driver need not know more than Prepare and Query, or can pass a statement on (ErrSkip).
type plainDB struct {
	driver.Conn
	calls   []string
	noBegin bool
	opened  int
}
type skippingConn struct{ plainConn }
type plainConn struct{ *plainDB }
type plainStmt struct {
	driver.Stmt
	db   *plainDB
	text string
}

func (d *plainDB) Driver() driver.Driver { return nil }
func (d *plainDB) Connect(context.Context) (driver.Conn, error) {
	if d.opened++; d.noBegin {
		return d, nil
	}
	return plainConn{d}, nil
}
func (d *plainDB) Close() error { return nil }
func (d *plainDB) Prepare(text string) (driver.Stmt, error) {
	return &plainStmt{db: d, text: text}, nil
}
func (d *plainDB) Commit() error   { d.calls = append(d.calls, "commit"); return nil }
func (d *plainDB) Rollback() error { return nil }
func (c plainConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c.plainDB, nil
}
func (c skippingConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, driver.ErrSkip
}
func (s *plainStmt) NumInput() int { return -1 }
func (s *plainStmt) Close() error  { return nil }
func (s *plainStmt) Exec(args []driver.Value) (driver.Result, error) {
	_, err := s.Query(args)
	return driver.ResultNoRows, err
}
func (s *plainStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.db.calls = append(s.db.calls, fmt.Sprint(s.text, args))
	return &verifiedRows{&verifiedDB{rows: [][]driver.Value{{int64(1), []byte("b")}}}}, nil
}

type skippingDB struct{ *plainDB }

func (d skippingDB) Connect(context.Context) (driver.Conn, error) {
	return skippingConn{plainConn{d.plainDB}}, nil
}

func TestExecuteVerifiedPlainDrivers(t *testing.T) {
	want := []string{timeoutQuery + "[5000ms]", settingQuery + "[app.tenant a]", verifiedSQL + "[]", "commit"}
	for name, wrap := range map[string]func(*plainDB) driver.Connector{
		"Prepare and Query": func(d *plainDB) driver.Connector { return d },
		"ErrSkip":           func(d *plainDB) driver.Connector { return skippingDB{d} },
	} {
		d := &plainDB{}
		db := sql.OpenDB(wrap(d))
		rows, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{RLSSetting: "app.tenant"})
		if err != nil || !reflect.DeepEqual(rows, []map[string]any{{"amount": int64(1), "note": "b"}}) || !reflect.DeepEqual(d.calls, want) {
			t.Errorf("%s: %v, %v, %q", name, rows, err, d.calls)
		}
		db.Close()
	}
	db := sql.OpenDB(&plainDB{noBegin: true})
	defer db.Close()
	if _, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{}); err == nil || err.Error() != "sql: driver does not support read-only transactions" || db.Stats().InUse != 0 {
		t.Errorf("no BeginTx: %v, %+v", err, db.Stats())
	}
}

// A ROLLBACK that gets no answer does not keep the caller. When the time is up the runner
// closes the network connection, and the pool opens a new one, also when the rollback
// reports success after that. Nothing here ends the rollback but the runner itself.
//
// Some drivers do not even return then. The run ends all the same, but the connection stays
// in use: the pool does not close it or lend it out before the driver is done with it.
func TestExecuteVerifiedStuckRollback(t *testing.T) {
	useZonedDriver(t, false)
	for name, stuck := range map[string]*stuckDB{
		"the driver closes":               {result: errors.New("connection closed")},
		"the rollback succeeds late":      {},
		"pgx, by its socket":              {pgx: true, result: errors.New("connection closed")},
		"it works late, and Close lags":   {lag: true},
		"nothing ends it, then works":     {deaf: true},
		"nothing ends it, nor Close":      {deaf: true, slow: true},
		"the rollback fails, Close waits": {result: errors.New("connection closed"), prompt: true, slow: true},
		"the driver closes, then panics":  {panics: true},
		"nothing ends it, then it panics": {deaf: true, panics: true},
	} {
		for _, own := range []bool{false, true} {
			stuck, own, name := *stuck, own, fmt.Sprintf("%s, own connection %t", name, own)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				db := sql.OpenDB(&stuck)
				defer db.Close()
				stuck.unaware = !own // so the pool has to learn it from the runner
				held := 0            // connections that the driver still uses after the run
				if stuck.deaf || stuck.slow {
					held = 1
				}
				db.SetMaxOpenConns(1 + held)
				var target SQLTxBeginner = db
				var conn *sql.Conn
				if own {
					var err error
					if conn, err = db.Conn(ctx); err != nil {
						t.Fatal(err)
					}
					target = conn
				}
				started := time.Now()
				_, err := runZoned(target, verifiedReply(), ExecuteVerifiedOptions{})
				if took := time.Since(started); err == nil || err.Error() != verifiedSQL || took < cleanupTimeout || took > cleanupTimeout+2*interruptTimeout {
					t.Errorf("%v after %s", err, took)
				}
				first := stuck.conns[0]
				if stats := db.Stats(); stats.OpenConnections != held || stats.InUse != held {
					t.Errorf("after the run: %+v", stats)
				}
				// The next borrower gets another connection, while the driver still uses this one.
				limited, cancel := context.WithTimeout(ctx, interruptTimeout)
				defer cancel()
				if _, err := new(AkumaClient).ExecuteVerified(limited, db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"}); err != nil {
					t.Errorf("the next run: %v", err)
				}
				if len(stuck.conns) != 2 || first.closes.Load() == 0 || first.early.Load() || db.Stats().OpenConnections != 1+held {
					t.Errorf("%d connections, the first closed %d times (early %t), %+v", len(stuck.conns), first.closes.Load(), first.early.Load(), db.Stats())
				}
				if held == 0 {
					if own {
						if ping, closed := conn.PingContext(ctx), conn.Close(); ping != sql.ErrConnDone || closed != sql.ErrConnDone {
							t.Errorf("the caller's connection: %v, %v", ping, closed)
						}
					}
					return
				}
				if closes := first.closes.Load(); closes != 1 {
					t.Errorf("closed %d times while the driver used it", closes)
				}
				if !own {
					close(first.ended)
				} else {
					// The caller has its connection back and uses it all the time. The runner does
					// not close it under that, which could panic. This driver has no Ping, so
					// nothing but the runner could tell database/sql that it is closed.
					stop, pinged := make(chan struct{}), make(chan error, 1)
					go func() {
						for {
							select {
							case <-stop:
								pinged <- nil
								return
							default:
							}
							if err := conn.PingContext(ctx); err != nil {
								pinged <- err
								return
							}
						}
					}()
					time.Sleep(10 * time.Millisecond) // for Ping to wait for the connection
					close(first.ended)
					time.Sleep(20 * time.Millisecond)
					close(stop)
					if err := <-pinged; err != nil {
						t.Errorf("the run closed the caller's connection after its end: %v", err)
					}
					if err := conn.Close(); err != nil {
						t.Errorf("the caller's Close: %v", err)
					}
				}
				for start := time.Now(); db.Stats().OpenConnections != 1 && time.Since(start) < interruptTimeout; {
					time.Sleep(time.Millisecond)
				}
				if stats := db.Stats(); stats.OpenConnections != 1 || stats.InUse != 0 || first.early.Load() || first.closes.Load() < 2 {
					t.Errorf("in the end: %+v, the first closed %d times (early %t)", stats, first.closes.Load(), first.early.Load())
				}
			})
		}
	}
}

// A caller that closes its connection during the ROLLBACK decides what database/sql does
// with it, although the cleanup then reports ErrBadConn. The connection is closed all the
// same, so the next borrower gets another one.
func TestExecuteVerifiedClosedDuringCleanup(t *testing.T) {
	useZonedDriver(t, false)
	failed := errors.New("connection closed")
	for name, tc := range map[string]struct {
		stuck    *stuckDB
		canceled bool
		ends     bool // the rollback, before its time is up
	}{
		"in time and it works":   {stuck: &stuckDB{}, ends: true},
		"in time and it fails":   {stuck: &stuckDB{result: failed}, ends: true},
		"in time, but canceled":  {stuck: &stuckDB{}, canceled: true, ends: true},
		"in time and it panics":  {stuck: &stuckDB{panics: true}, ends: true},
		"late and it panics":     {stuck: &stuckDB{panics: true}},
		"late and it works":      {stuck: &stuckDB{}},
		"late and it fails":      {stuck: &stuckDB{result: failed}},
		"never":                  {stuck: &stuckDB{deaf: true}},
		"pgx, late and it works": {stuck: &stuckDB{pgx: true}},
	} {
		tc := tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := sql.OpenDB(tc.stuck)
			defer db.Close()
			db.SetMaxOpenConns(1)
			if tc.stuck.deaf {
				db.SetMaxOpenConns(2)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			first, done := tc.stuck.conns[0], make(chan struct{})
			go func() {
				defer close(done)
				_, _ = new(AkumaClient).ExecuteVerified(ctx, conn, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
			}()
			<-first.rolling
			closed := make(chan error, 1)
			go func() { closed <- conn.Close() }()
			time.Sleep(20 * time.Millisecond) // for Close to claim the connection
			if tc.canceled {
				cancel()
			}
			if tc.ends {
				close(first.ended)
			}
			<-done
			if tc.stuck.deaf {
				// The driver still uses the connection. So Close waits, and a borrower gets
				// another one.
				if _, err := new(AkumaClient).ExecuteVerified(context.Background(), db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"}); err != nil || len(tc.stuck.conns) != 2 {
					t.Errorf("a run during the ROLLBACK: %v, %d connections", err, len(tc.stuck.conns))
				}
				select {
				case err := <-closed:
					t.Errorf("Close did not wait: %v", err)
				default:
				}
				if closes := first.closes.Load(); closes != 1 {
					t.Errorf("closed %d times during the ROLLBACK", closes)
				}
				close(first.ended)
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Close came too late: %v", err)
				}
			case <-time.After(interruptTimeout):
				t.Fatal("the run still holds the connection")
			}
			want := 2
			if tc.ends && tc.stuck.result == nil && !tc.canceled && !tc.stuck.panics {
				want = 1 // The session is as the run found it.
			}
			if stats := db.Stats(); stats.OpenConnections > 1 || stats.InUse != 0 {
				t.Errorf("the pool kept the connection: %+v", stats)
			}
			// A borrower that does not try again gets a good connection at once.
			next, err := db.Conn(context.Background())
			if err != nil || len(tc.stuck.conns) != want {
				t.Fatalf("%d connections, %v", len(tc.stuck.conns), err)
			}
			next.Close()
			if _, err := new(AkumaClient).ExecuteVerified(context.Background(), db, verifiedReply(), ExecuteVerifiedOptions{TenantID: "a"}); want == 2 && err != nil || len(tc.stuck.conns) != want || first.early.Load() {
				t.Errorf("the next run: %v, %d connections, early %t", err, len(tc.stuck.conns), first.early.Load())
			}
		})
	}
}

// stuckDB opens connections of which the first fails at the SQL and then waits in
// ROLLBACK until it is closed.
type stuckDB struct {
	verifiedDB
	result    error // of the rollback, in the end
	panics    bool  // it panics then instead
	deaf, pgx bool  // closing does not end the rollback; pgx's shape
	slow      bool  // Close waits until the test ends it
	prompt    bool  // the rollback does not wait
	lag       bool  // the last Close, by database/sql, takes longer than the run waits for a driver
	unaware   bool  // the driver cannot tell that it was closed
	conns     []*stuckConn
}

type stuckConn struct {
	zonedDB
	pool    *stuckDB
	rolling chan struct{} // closed when the ROLLBACK starts
	ended   chan struct{}
	closes  atomic.Int32
	noticed atomic.Bool  // a use after it was closed
	closing atomic.Bool  // its socket
	active  atomic.Int32 // calls of Close
	busy    atomic.Bool  // in ROLLBACK
	// A use that came too early: two calls of Close at once, one of database/sql during the
	// rollback, or pgx was closed during the rollback or before its socket was.
	early atomic.Bool
}

// silentConn is a driver's connection without Ping.
type silentConn struct {
	driver.Conn
	driver.ConnBeginTx
	driver.ExecerContext
	driver.ConnPrepareContext
	driver.Validator
}

func (d *stuckDB) Connect(context.Context) (driver.Conn, error) {
	conn := &stuckConn{pool: d, rolling: make(chan struct{}), ended: make(chan struct{})}
	if len(d.conns) == 0 {
		conn.fail = verifiedSQL
	}
	d.conns = append(d.conns, conn)
	if d.pgx {
		return stuckPgx{conn}, nil
	}
	if d.deaf || d.slow {
		return silentConn{conn, conn, conn, conn, conn}, nil
	}
	return conn, nil
}
func (c *stuckConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return stuckTx{c}, c.Ping(nil)
}

// As lib/pq, a closed connection is valid until it was used once more. Without Ping it is
// not valid at once.
func (c *stuckConn) IsValid() bool {
	if c.busy.Load() {
		c.early.Store(true)
	}
	return c.pool.unaware || !c.noticed.Load() && !((c.pool.deaf || c.pool.slow) && c.closes.Load() != 0)
}
func (c *stuckConn) Ping(context.Context) error {
	if c.busy.Load() {
		c.early.Store(true)
	}
	if c.closes.Load() == 0 {
		return nil
	}
	c.noticed.Store(true)
	return driver.ErrBadConn
}
func (c *stuckConn) Close() error { return c.end() }
func (c *stuckConn) end() error {
	if c.active.Add(1) != 1 {
		c.early.Store(true)
	}
	defer c.active.Add(-1)
	switch n := c.closes.Add(1); {
	case n == 1 && !c.pool.deaf && !c.pool.slow:
		closeOnce(c.ended)
	case n == 3 && c.pool.lag:
		time.Sleep(interruptTimeout * 5 / 4)
	}
	if c.pool.slow && c.fail != "" { // the first connection
		<-c.ended
	}
	return nil
}

func closeOnce(c chan struct{}) {
	select {
	case <-c:
	default:
		close(c)
	}
}

type stuckTx struct{ conn *stuckConn }

func (stuckTx) Commit() error { return nil }
func (tx stuckTx) Rollback() error {
	closeOnce(tx.conn.rolling)
	if !tx.conn.pool.prompt {
		tx.conn.busy.Store(true)
		<-tx.conn.ended
		tx.conn.busy.Store(false)
	}
	if tx.conn.pool.panics {
		panic("driver")
	}
	return tx.conn.pool.result
}

// stuckPgx leads to its socket as pgx's connection does.
type stuckPgx struct{ *stuckConn }
type stuckPgxConn struct{ conn *stuckConn }
type stuckPgConn struct{ conn *stuckConn }
type stuckSocket struct {
	net.Conn
	conn *stuckConn
}

func (c stuckPgx) Conn() stuckPgxConn      { return stuckPgxConn{c.stuckConn} }
func (c stuckPgxConn) PgConn() stuckPgConn { return stuckPgConn(c) }
func (c stuckPgConn) Conn() net.Conn       { return stuckSocket{conn: c.conn} }

// Close ends the rollback at once and still takes a while, as with TLS.
func (s stuckSocket) Close() error {
	s.conn.closing.Store(true)
	defer s.conn.closing.Store(false)
	_ = s.conn.end()
	time.Sleep(100 * time.Millisecond)
	return nil
}

// Close can give the connection to someone else: a pgxpool.
func (c stuckPgx) Close() error {
	if c.closes.Load() == 0 || c.closing.Load() {
		c.early.Store(true)
	}
	return c.end()
}

// A caller's BeginTx can keep the options it gets and change them. The next
// transaction is read only all the same.
func TestExecuteVerifiedOptionsAreNotShared(t *testing.T) {
	db := sql.OpenDB(&zonedDB{})
	defer db.Close()
	caller := &changingBeginner{db: db}
	for i := 0; i < 2; i++ {
		if _, err := runZoned(caller, verifiedReply(), ExecuteVerifiedOptions{}); err != nil {
			t.Errorf("run %d on the caller's type: %v", i, err)
		}
		if _, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{}); err != nil {
			t.Errorf("run %d on *sql.DB: %v", i, err)
		}
	}
	if len(caller.got) != 2 || caller.got[0] == caller.got[1] {
		t.Errorf("options %p", caller.got)
	}
}

type changingBeginner struct {
	db  *sql.DB
	got []*sql.TxOptions
}

func (b *changingBeginner) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if *opts != (sql.TxOptions{ReadOnly: true}) {
		return nil, fmt.Errorf("options %+v", *opts)
	}
	tx, err := b.db.BeginTx(ctx, opts)
	b.got = append(b.got, opts)
	*opts = sql.TxOptions{Isolation: sql.LevelSerializable}
	return tx, err
}

// A pool can hold connections that the server has closed. The runner passes over
// them as db.BeginTx does.
func TestExecuteVerifiedStaleConnections(t *testing.T) {
	for _, idle := range []int{0, 2, 5} {
		d := &zonedDB{}
		db := sql.OpenDB(d)
		db.SetMaxIdleConns(10)
		var conns []*sql.Conn
		for i := 0; i < idle; i++ {
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, conn)
		}
		for _, conn := range conns {
			conn.Close()
		}
		d.stale = max(idle, 2)
		// The runner closes each stale one before it leaves Raw, and database/sql after that.
		if _, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{}); err != nil || d.closed != 2*(d.opened-1) || db.Stats().InUse != 0 || db.Stats().OpenConnections != 1 {
			t.Errorf("%d idle: opened %d, closed %d, %+v, %v", idle, d.opened, d.closed, db.Stats(), err)
		}
		d.stale = 100
		if _, err := runZoned(db, verifiedReply(), ExecuteVerifiedOptions{}); !errors.Is(err, driver.ErrBadConn) || db.Stats().OpenConnections != 0 {
			t.Errorf("%d idle, all stale: %v, %+v", idle, err, db.Stats())
		}
		db.Close()
	}
}

// 24 of the 60 combinations are valid, in a response and at the runner.
func TestTenantScopeMatrix(t *testing.T) {
	useZonedDriver(t, false)
	f, valid := loadReportingFixture(t), 0
	for _, mode := range []string{"column_ast", "column_ast_and_rls", "schema_per_tenant"} {
		for checker, meaning := range tenantScopeCheckers {
			for _, armed := range []bool{false, true} {
				name := fmt.Sprintf("%s, %s, armed %t", mode, checker, armed)
				want := !armed && mode != "column_ast_and_rls" || armed && mode == "column_ast_and_rls" && strings.Contains(checker, "+db_txn")
				tc := reportingCase{Set: map[string]any{"/tenantScope/mode": mode, "/tenantScope/checker": checker, "/tenantScope/rlsArmed": armed}}
				if meaning.sessionTZ {
					tc.Set["/reporting/timezone"] = chicago
				}
				if meaning.rowProbe {
					tc.Set["/rowBound"] = map[string]any{"cap": 3, "sqlLimit": 4, "source": "injected", "probe": true, "probeRequested": true}
				}
				if meaning.mysql {
					tc.Set["/reporting/checker"] = "reporting_ast_mysql"
				}
				_, err := parseAkumaInteractiveResponse(f.reply(t, tc))
				d, my := &zonedDB{}, &mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(0)}
				db, setting := sql.OpenDB(d), "app.tenant"
				if meaning.mysql {
					db.Close()
					db, setting = sql.OpenDB(my), ""
				}
				reply := verifiedReply()
				if meaning.rowProbe {
					reply.Result.SQL = verifiedSQL // a bound describes the exact text
					reply.RowBound = &AkumaRowBound{Cap: 3, SQLLimit: 4, Source: "injected", Probe: true, ProbeRequested: true}
				}
				reply.TenantScope.Mode, reply.TenantScope.Checker, reply.TenantScope.RLSArmed = mode, checker, armed
				if meaning.sessionTZ {
					reply.Reporting = zonedReply().Reporting
				}
				_, runErr := runZoned(db, reply, ExecuteVerifiedOptions{RLSSetting: setting})
				db.Close()
				if (err == nil) != want || (runErr == nil) != want || (len(d.calls)+len(my.calls) != 0) != want {
					t.Errorf("%s: response %v, runner %v", name, err, runErr)
				}
				if want {
					valid++
				}
			}
		}
	}
	if valid != 24 || len(tenantScopeCheckers) != 10 {
		t.Errorf("%d valid combinations of %d checkers", valid, len(tenantScopeCheckers))
	}
}

// Each decision about a checker reads tenantScopeCheckers. A string compared elsewhere
// would miss a value that is added later.
func TestCheckerLiterals(t *testing.T) {
	files := token.NewFileSet()
	packages, err := parser.ParseDir(files, ".", func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	inTable, outside := 0, 0
	for _, file := range packages["kaizen"].Files {
		var table ast.Node
		ast.Inspect(file, func(node ast.Node) bool {
			if spec, ok := node.(*ast.ValueSpec); ok && spec.Names[0].Name == "tenantScopeCheckers" {
				table = spec
			}
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING || !strings.Contains(literal.Value, "sql_parser_") {
				return true
			}
			if table != nil && literal.Pos() >= table.Pos() && literal.End() <= table.End() {
				inTable++
			} else {
				outside++
				t.Errorf("%s: %s outside tenantScopeCheckers", files.Position(literal.Pos()), literal.Value)
			}
			return true
		})
	}
	if inTable != 10 || outside != 0 {
		t.Errorf("%d checkers in the table, %d outside", inTable, outside)
	}
}

func TestTimezoneRequests(t *testing.T) {
	ctx := context.Background()
	var body, response string
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "kz_owner"})
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = io.WriteString(w, response)
	})
	tenant, zone := "a", chicago
	zoned := strings.Replace(tenantTokenJSON, `{`, `{"timezone":"America/Chicago",`, 1)
	response = zoned
	token, err := client.Akuma.MintTenantToken(ctx, "s", &AkumaTenantTokenRequest{TenantValue: &tenant, Timezone: &zone})
	if err != nil || token.Timezone != chicago || body != `{"tenantValue":"a","timezone":"America/Chicago"}` {
		t.Errorf("mint: %+v, %s, %v", token, body, err)
	}
	// A token without the zone that was asked for would answer in another one.
	for name, tc := range map[string]struct {
		zone     *string
		response string
	}{
		"the zone is missing":  {&zone, tenantTokenJSON},
		"another zone":         {&zone, strings.Replace(zoned, "Chicago", "Denver", 1)},
		"a zone not asked for": {nil, zoned},
		"null":                 {&zone, strings.Replace(zoned, `"America/Chicago"`, "null", 1)},
		"null, not asked for":  {nil, strings.Replace(zoned, `"America/Chicago"`, "null", 1)},
		"empty, not asked for": {nil, strings.Replace(zoned, "America/Chicago", "", 1)},
	} {
		response = tc.response
		_, err := client.Akuma.MintTenantToken(ctx, "s", &AkumaTenantTokenRequest{TenantValue: &tenant, Timezone: tc.zone})
		requireKaizenCode(t, name, err, "INVALID_RESPONSE")
	}
	for _, bad := range []string{"", " ", "+05:30", "America/New York", "a/b/c/d", "UTC\n", strings.Repeat("a", 65)} {
		body = "not sent"
		_, err := client.Akuma.MintTenantToken(ctx, "s", &AkumaTenantTokenRequest{TenantValue: &tenant, Timezone: &bad})
		requireKaizenCode(t, bad, err, "INVALID_REQUEST")
		if body != "not sent" {
			t.Errorf("%q was sent: %s", bad, body)
		}
	}

	response = `{"status":"abstained","sql":"SELECT 1"}`
	for want, execution := range map[string]*AkumaQueryExecution{
		`{}`: nil, `{"execution":{"sessionTimezone":true}}`: {SessionTimezone: true}, `{"execution":{}}`: {},
	} {
		query := &AkumaInteractiveQueryRequest{Dialect: DialectPostgres, Prompt: "p", Execution: execution}
		consume := &AkumaInteractiveConsumeRequest{ClarificationToken: "c", OptionID: "o", IdempotencyKey: "k", Execution: execution}
		check := func(name string, err error, members map[string]any) {
			t.Helper()
			var sent map[string]any
			if json.Unmarshal([]byte(want), &members) != nil || json.Unmarshal([]byte(body), &sent) != nil || err != nil || !reflect.DeepEqual(sent, members) {
				t.Errorf("%s with %s: %s, %v", name, want, body, err)
			}
		}
		_, err := client.Akuma.QueryInteractive(ctx, query)
		check("query", err, map[string]any{"dialect": "postgres", "prompt": "p"})
		_, err = client.Akuma.ConsumeClarification(ctx, consume)
		check("consume", err, map[string]any{"clarificationToken": "c", "optionId": "o"})
		// The other endpoint does not know the member.
		if _, err := client.Akuma.Query(ctx, query); err != nil || body != `{"dialect":"postgres","prompt":"p"}` || query.Execution != execution {
			t.Errorf("Query sent %s, %v", body, err)
		}
	}
}
