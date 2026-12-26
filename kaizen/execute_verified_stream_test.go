package kaizen

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The lifecycle, the memory and the statement freshness of the runner are gates
// on live databases, in sdks/stream-gates. These tests need no database.

const streamSQL = "SELECT id FROM s.t LIMIT 4"

// fakePgx is a server behind the methods of pgx that the runner uses.
type fakePgx struct {
	calls   []string
	fail    map[string]error   // by statement
	answers map[string]*string // settings by statement
	columns []string
	rows    int // in the cursor
	read    int
	status  byte
	closed  bool
	opened  int
	// The statements that are prepared on the connection, by name.
	prepared map[string]string
	before   func(statement string) // runs before each statement gets to the server
	after    func(statement string) // runs after each statement that worked
	socket   net.Conn
	rowsErr  error // of closing the rows of a prepared statement
	nextErr  error // of reading its second row
}

type fakeStdlib struct{ db *fakePgx }
type fakePgxConn struct{ db *fakePgx }
type fakePgConn struct{ db *fakePgx }
type fakeResult struct{ err error }
type fakeMode int
type fakeConfig struct{ DefaultQueryExecMode fakeMode }
type fakeDriver struct{ driver.Driver }

func newFakePgx(rows int) *fakePgx {
	zero, on := "0", "on"
	return &fakePgx{rows: rows, status: 'I', columns: []string{"id"}, fail: map[string]error{}, prepared: map[string]string{}, answers: map[string]*string{idleTimeoutProbe: &zero, readOnlyProbe: &on}}
}

func (m fakeMode) String() string {
	return map[fakeMode]string{5: "simple protocol"}[m]
}

func (d *fakePgx) Connect(context.Context) (driver.Conn, error) {
	if d.opened++; d.closed {
		d.status, d.closed, d.read = 'I', false, 0
		clear(d.prepared)
	}
	return &fakeStdlib{d}, nil
}
func (d *fakePgx) Driver() driver.Driver                  { return fakeDriver{} }
func (c *fakeStdlib) Prepare(string) (driver.Stmt, error) { return nil, errors.New("prepared") }
func (c *fakeStdlib) Begin() (driver.Tx, error)           { return nil, errors.New("began") }
func (c *fakeStdlib) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !opts.ReadOnly {
		return c.Begin()
	}
	return fakePgxTx{c.db}, c.db.do(ctx, "BEGIN READ ONLY")
}
func (c *fakeStdlib) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ctx.Err() != nil {
		return nil, driver.ErrBadConn // as pgx, which has sent nothing
	}
	for _, arg := range args {
		query += fmt.Sprintf(" [%v]", arg.Value)
	}
	return driver.ResultNoRows, c.db.do(ctx, query)
}

type fakePgxTx struct{ db *fakePgx }

func (tx fakePgxTx) Commit() error   { return tx.db.do(context.Background(), "COMMIT") }
func (tx fakePgxTx) Rollback() error { return tx.db.do(context.Background(), "ROLLBACK") }

func (c *fakeStdlib) Close() error { return nil }

// As pgx, whose versions before 5.9 do not look for an open transaction here.
func (c *fakeStdlib) ResetSession(context.Context) error {
	if c.db.closed {
		return driver.ErrBadConn
	}
	return nil
}

func (c *fakeStdlib) Conn() *fakePgxConn   { return &fakePgxConn{c.db} }
func (c *fakePgxConn) PgConn() *fakePgConn { return &fakePgConn{c.db} }
func (c *fakePgxConn) Config() *fakeConfig { return &fakeConfig{} }
func (c *fakePgxConn) Close(context.Context) error {
	c.db.calls, c.db.closed = append(c.db.calls, "close"), true
	return nil
}
func (c *fakePgxConn) Prepare(ctx context.Context, name, statement string) (*struct{}, error) {
	if !regexp.MustCompile(`^kaizen_run_[0-9a-f]{32}$`).MatchString(name) || c.db.prepared[name] != "" {
		return nil, errors.New("unexpected name " + name)
	}
	if err := c.db.do(ctx, "prepare "+statement); err != nil {
		return nil, err
	}
	c.db.prepared[name] = statement
	return nil, nil
}
func (c *fakePgxConn) Deallocate(ctx context.Context, name string) error {
	if err := c.db.do(ctx, "forget "+c.db.prepared[name]); err != nil {
		return err
	}
	delete(c.db.prepared, name)
	return nil
}
func (c *fakePgConn) TxStatus() byte { return c.db.status }
func (c *fakePgConn) IsBusy() bool   { return false }
func (c *fakePgConn) IsClosed() bool { return c.db.closed }
func (c *fakePgConn) Conn() net.Conn { return c.db.socket }
func (c *fakePgConn) Exec(ctx context.Context, statement string) *fakeResult {
	return &fakeResult{c.db.do(ctx, statement)}
}
func (r *fakeResult) Close() error { return r.err }

// What is left of a budget of two minutes.
var budgetLeft = regexp.MustCompile(`\[(119\d{3}|120000)ms\]`)

func (d *fakePgx) do(ctx context.Context, statement string) error {
	statement = budgetLeft.ReplaceAllString(statement, "[120000ms]")
	d.calls = append(d.calls, statement)
	if d.before != nil {
		d.before(statement)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.fail[statement]; err != nil {
		if d.status == 'T' {
			d.status = 'E'
		}
		return err
	}
	switch statement {
	case "BEGIN READ ONLY":
		d.status = 'T'
	case "COMMIT", "ROLLBACK":
		d.status = 'I'
	}
	if d.after != nil {
		d.after(statement)
	}
	return nil
}

func (c *fakeStdlib) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if ctx.Err() != nil {
		return nil, driver.ErrBadConn
	}
	d, statement, mode := c.db, query, ""
	if prepared, ok := d.prepared[query]; ok && len(args) == 0 {
		statement, mode = "run "+prepared, "prepared"
	}
	for _, arg := range args {
		if m, ok := arg.Value.(fakeMode); ok {
			mode = m.String()
		} else {
			statement += fmt.Sprintf(" [%v]", arg.Value)
		}
	}
	if err := d.do(ctx, statement); err != nil {
		return nil, err
	}
	rows := &fakeRows{columns: []string{"value"}}
	switch {
	case query == setLocal:
		value := args[1].Value.(string)
		if answer, ok := d.answers[args[0].Value.(string)]; ok {
			value = *answer
		}
		rows.values = []driver.Value{value}
	case mode == "prepared":
		most := d.rows // of the verified SQL itself
		_, _ = fmt.Sscanf(statement, "run FETCH FORWARD %d FROM kaizen_verified", &most)
		rows.columns, rows.err, rows.nextErr = d.columns, d.rowsErr, d.nextErr
		for ; most > 0 && d.read < d.rows; most-- {
			rows.values = append(rows.values, int64(d.read))
			d.read++
		}
	case mode != "simple protocol":
		return nil, errors.New("unexpected " + query + " in the mode " + mode)
	case d.answers[query] == nil:
		rows.values = []driver.Value{nil}
	default:
		rows.values = []driver.Value{*d.answers[query]}
	}
	return rows, nil
}

type fakeRows struct {
	columns []string
	values  []driver.Value
	err     error // of Close
	nextErr error // of the second Next
	read    int
}

func (r *fakeRows) Columns() []string { return r.columns }
func (r *fakeRows) Close() error      { return r.err }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.read++; r.read == 2 && r.nextErr != nil {
		return r.nextErr
	}
	if len(r.values) == 0 {
		return io.EOF
	}
	for i := range dest {
		dest[i] = r.values[0]
	}
	r.values = r.values[1:]
	return nil
}

// allowFakes makes the fakes of this package count as the supported drivers.
func allowFakes(t *testing.T) {
	saved := streamDriverPackage
	streamDriverPackage = map[bool]string{false: reflect.TypeOf(fakePgx{}).PkgPath(), true: reflect.TypeOf(fakePgx{}).PkgPath()}
	t.Cleanup(func() { streamDriverPackage = saved })
	useZonedDriver(t, true)
}

func (d *rowBoundDB) Driver() driver.Driver { return fakeDriver{} }

func streamReply(t *testing.T, checker, bound string) *AkumaInteractiveQueryResponse {
	reply := rowBoundReply(t, checker, bound)
	reply.Result.SQL = streamSQL
	return reply
}

func TestStreamTruncation(t *testing.T) {
	allowFakes(t)
	for _, tc := range loadRowBoundContract(t).Truncation {
		if string(tc.RowBound) == "null" {
			continue
		}
		mysql := strings.Contains(tc.Checker, "mysql")
		for _, batchRows := range []int{1, 2, 7} {
			pg, my, reply := newFakePgx(tc.Fetched), newRowBoundDB(tc.Fetched), streamReply(t, tc.Checker, string(tc.RowBound))
			db := sql.OpenDB(pg)
			if mysql {
				db = sql.OpenDB(my)
			}
			var sizes, ids []int
			result, err := streamVerified(context.Background(), db, reply, VerifiedStreamOptions{TenantID: "a", BatchRows: batchRows}, func(_ context.Context, rows []map[string]any) error {
				sizes = append(sizes, len(rows))
				for _, row := range rows {
					ids = append(ids, int(row["id"].(int64)))
				}
				return nil
			})
			db.Close()
			for i, id := range ids {
				if id != i {
					t.Errorf("%s: rows %v", tc.Name, ids)
				}
			}
			if slices.ContainsFunc(sizes, func(n int) bool { return n < 1 || n > batchRows }) {
				t.Errorf("%s: batches of %v", tc.Name, sizes)
			}
			if tc.State == "invalid" {
				if result != nil || !hasCode(err, "INVALID_RESPONSE") || len(ids) > reply.RowBound.Cap || pg.closed == mysql || my.reads > reply.RowBound.SQLLimit+batchRows {
					t.Errorf("%s: %+v, %v, %d rows", tc.Name, result, err, len(ids))
				}
				continue
			}
			want := &VerifiedStreamResult{RowCount: tc.Returned, RowCap: reply.RowBound.Cap, Truncation: AkumaTruncation(tc.State), Truncated: tc.State == "exact" || tc.State == "possible"}
			if err != nil || !reflect.DeepEqual(result, want) || len(ids) != tc.Returned || pg.closed {
				t.Errorf("%s in batches of %d: %+v, %v, %d rows", tc.Name, batchRows, result, err, len(ids))
			}
		}
	}
}

func TestStreamPostgresStatements(t *testing.T) {
	allowFakes(t)
	const fetch = "FETCH FORWARD 3 FROM kaizen_verified"
	setup := []string{idleTimeoutProbe, "BEGIN READ ONLY", setLocal + " [statement_timeout] [60000ms]", setLocal + " [idle_in_transaction_session_timeout] [120000ms]",
		setLocal + " [app.tenant] [ a'b ]", readOnlyProbe}
	run := []string{declareCursor + streamSQL, "prepare " + fetch, "run " + fetch, "run " + fetch, "forget " + fetch, "CLOSE kaizen_verified", "COMMIT"}
	kept := 0 // connections in the pool after the run
	start := func(d *fakePgx, onRows func(context.Context, []map[string]any) error) (*VerifiedStreamResult, error) {
		db := sql.OpenDB(d)
		defer db.Close()
		defer func() { kept = db.Stats().OpenConnections }()
		opts := VerifiedStreamOptions{TenantID: " a'b ", RLSSetting: "app.tenant", Timeout: 2 * time.Minute, BatchRows: 3}
		return streamVerified(context.Background(), db, streamReply(t, "sql_parser_pg+row_probe", boundFor("+row_probe")), opts, onRows)
	}
	none := func(context.Context, []map[string]any) error { return nil }

	d := newFakePgx(4)
	if result, err := start(d, none); err != nil || result.RowCount != 3 || !slices.Equal(d.calls, append(slices.Clone(setup), run...)) {
		t.Fatalf("%+v, %v, %q", result, err, d.calls)
	}

	// Each statement that the server refuses ends the run. The connection stays
	// only if the ROLLBACK left it idle.
	all, refused := append(slices.Clone(setup), run...), errors.New("refused")
	for i, statement := range all {
		if i > 0 && statement == all[i-1] {
			continue
		}
		for _, rollback := range []error{nil, errors.New("rollback")} {
			d := newFakePgx(4)
			d.fail[statement], d.fail["ROLLBACK"] = refused, rollback
			result, err := start(d, none)
			want := slices.Clone(all[:i+1])
			forgotten := i <= 7 || i > 10 // the statement of the run is not open
			closed := i > 1 && rollback != nil || statement == "forget "+fetch
			if i > 1 { // the transaction is open
				want = append(want, "ROLLBACK")
			}
			if !forgotten && rollback == nil {
				want = append(want, "forget "+fetch)
			}
			if closed {
				want = append(want, "close")
			}
			if result != nil || !errors.Is(err, refused) || !slices.Equal(d.calls, want) || d.closed != closed || !closed && len(d.prepared) != 0 {
				t.Errorf("%s: %+v, %v, %q", statement, result, err, d.calls)
			}
		}
	}

	// A connection that the driver calls bad is closed, although a ROLLBACK would work. The
	// caller gets the driver's error.
	for _, bad := range []error{driver.ErrBadConn, fmt.Errorf("lost: %w", driver.ErrBadConn)} {
		for i, statement := range append(slices.Clone(all), "a row of "+fetch) {
			d := newFakePgx(4)
			if d.fail[statement] = bad; i == len(all) {
				i, d.nextErr = slices.Index(all, "run "+fetch), bad
			} else if i > 0 && statement == all[i-1] {
				continue
			}
			result, err := start(d, none)
			if result != nil || err != bad || !slices.Equal(d.calls, append(slices.Clone(all[:i+1]), "close")) || kept != 0 {
				t.Errorf("%s: %v: %+v, %v, %q, the pool kept %d", statement, bad, result, err, d.calls, kept)
			}
		}
	}
	// After another error of the read the connection stays.
	d = newFakePgx(4)
	d.nextErr = refused
	if _, err := start(d, none); err != refused || !slices.Equal(d.calls[len(d.calls)-2:], []string{"ROLLBACK", "forget " + fetch}) || kept != 1 {
		t.Errorf("a failed read: %v, %q, the pool kept %d", err, d.calls, kept)
	}

	// Settings that the server answers otherwise.
	zero, empty, other, off := "0", "", "b", "off"
	for name, tc := range map[string]struct {
		setting string
		answer  *string
		message string
		sent    []string
	}{
		"no idle timeout":        {idleTimeoutProbe, nil, "Export needs a PostgreSQL server with an idle-in-transaction timeout.", setup[:1]},
		"no statement timeout":   {"statement_timeout", &zero, "the database did not accept statement_timeout", append(slices.Clone(setup[:3]), "ROLLBACK")},
		"an empty idle timeout":  {"idle_in_transaction_session_timeout", &empty, "the database did not accept idle_in_transaction_session_timeout", append(slices.Clone(setup[:4]), "ROLLBACK")},
		"another tenant":         {"app.tenant", &other, "the database did not accept app.tenant", append(slices.Clone(setup[:5]), "ROLLBACK")},
		"a read-write session":   {readOnlyProbe, &off, "the database did not open a read-only transaction", append(slices.Clone(setup), "ROLLBACK")},
		"no answer to read only": {readOnlyProbe, nil, "the database did not open a read-only transaction", append(slices.Clone(setup), "ROLLBACK")},
	} {
		d := newFakePgx(4)
		d.answers[tc.setting] = tc.answer
		if result, err := start(d, none); result != nil || err == nil || err.Error() != tc.message || !slices.Equal(d.calls, tc.sent) || d.closed {
			t.Errorf("%s: %+v, %v, %q", name, result, err, d.calls)
		}
	}

	d = newFakePgx(4)
	d.status = 'T'
	if _, err := start(d, none); !hasCode(err, "INVALID_REQUEST") || len(d.calls) != 0 || d.closed {
		t.Errorf("an open transaction: %v, %q", err, d.calls)
	}
	d = newFakePgx(4)
	d.columns = []string{"id", "id"}
	if _, err := start(d, none); !hasCode(err, "INVALID_RESPONSE") || !slices.Equal(d.calls[len(d.calls)-2:], []string{"ROLLBACK", "forget " + fetch}) || d.closed {
		t.Errorf("duplicate columns: %v, %q", err, d.calls)
	}
	// A driver that then calls the connection bad ends it, and the first error stays.
	d = newFakePgx(4)
	d.columns, d.rowsErr = []string{"id", "id"}, driver.ErrBadConn
	if _, err := start(d, none); !hasCode(err, "INVALID_RESPONSE") || d.calls[len(d.calls)-1] != "close" {
		t.Errorf("duplicate columns on a bad connection: %v, %q", err, d.calls)
	}
	// After a failed sink nothing is sent.
	d = newFakePgx(4)
	if _, err := start(d, func(context.Context, []map[string]any) error { return refused }); !errors.Is(err, refused) || !slices.Equal(d.calls, append(slices.Clone(all[:9]), "close")) {
		t.Errorf("a failed sink: %v, %q", err, d.calls)
	}
}

// A reply with a time zone sets it in the transaction, before the cursor reads
// the SQL, and an answer that does not name that zone ends the run.
func TestStreamTimezone(t *testing.T) {
	allowFakes(t)
	const zone = setLocal + " [TimeZone] [" + chicago + "]"
	none := func(context.Context, []map[string]any) error { return nil }
	start := func(d *fakePgx, checker string, opts VerifiedStreamOptions) (*VerifiedStreamResult, error) {
		db := sql.OpenDB(d)
		defer db.Close()
		opts.TenantID, opts.RLSSetting = "a", "app.tenant"
		return new(AkumaClient).ExecuteVerifiedStream(context.Background(), db, streamReply(t, checker, boundFor(checker)), opts, none)
	}
	for _, checker := range []string{"sql_parser_pg+session_tz", "sql_parser_pg+session_tz+row_probe"} {
		d := newFakePgx(3)
		_, err := start(d, checker, VerifiedStreamOptions{ExpectedTimezone: chicago})
		at := slices.Index(d.calls, zone)
		if err != nil || at < 3 || d.calls[at+1] != setLocal+" [app.tenant] [a]" || d.calls[at+2] != readOnlyProbe || d.calls[at+3] != declareCursor+streamSQL {
			t.Errorf("%s: %v, %q", checker, err, d.calls)
		}
	}
	d := newFakePgx(3)
	if _, err := start(d, "sql_parser_pg", VerifiedStreamOptions{}); err != nil || slices.Contains(d.calls, zone) {
		t.Errorf("a reply without a zone: %v, %q", err, d.calls)
	}

	other, lost := "UTC", errors.New("lost")
	for name, tc := range map[string]struct {
		answer map[string]*string
		fail   error
		code   string
	}{
		"another zone is set": {answer: map[string]*string{"TimeZone": &other}, code: "TIMEZONE_UNSUPPORTED"},
		"refused":             {fail: stateError("22023"), code: "TIMEZONE_UNSUPPORTED"},
		"lost":                {fail: lost},
	} {
		d := newFakePgx(3)
		maps.Copy(d.answers, tc.answer)
		if tc.fail != nil {
			d.fail[zone] = tc.fail
		}
		result, err := start(d, "sql_parser_pg+session_tz", VerifiedStreamOptions{})
		if result != nil || tc.code != "" && !hasCode(err, tc.code) || tc.code == "" && !errors.Is(err, tc.fail) ||
			!slices.Equal(d.calls[len(d.calls)-2:], []string{zone, "ROLLBACK"}) || d.closed {
			t.Errorf("%s: %+v, %v, %q", name, result, err, d.calls)
		}
	}

	// The two expectations are checked before a connection is taken.
	for code, opts := range map[string]VerifiedStreamOptions{
		"TIMEZONE_MISMATCH": {ExpectedTimezone: "UTC"}, "REPORTING_CONTRACT_MISMATCH": {ExpectedReportingContractHash: strings.Repeat("a", 64)},
	} {
		d := newFakePgx(3)
		if _, err := start(d, "sql_parser_pg+session_tz", opts); !hasCode(err, code) || d.opened != 0 {
			t.Errorf("%s: %v, opened %d", code, err, d.opened)
		}
	}
}

// On pgx the buffered runner prepares the SQL for itself, whether it gets the
// pool or a connection. A type of the caller's own keeps its transaction.
func TestBufferedPgxStatements(t *testing.T) {
	setup, all := bufferedPgxCalls[:3], bufferedPgxCalls
	start := func(d *fakePgx, wrap func(*sql.DB) SQLTxBeginner) (*VerifiedResult, error) {
		pool := sql.OpenDB(d)
		defer pool.Close()
		return new(AkumaClient).ExecuteVerifiedResult(context.Background(), wrap(pool), streamReply(t, "sql_parser_pg+row_probe", boundFor("+row_probe")), VerifiedRunOptions{TenantID: "a", RLSSetting: "app.tenant"})
	}
	pool := func(db *sql.DB) SQLTxBeginner { return db }
	single := func(db *sql.DB) SQLTxBeginner {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	if _, err := start(newFakePgx(4), pool); err == nil || err.Error() != "prepared" {
		t.Errorf("another driver: %v", err)
	}
	allowFakes(t)
	for name, wrap := range map[string]func(*sql.DB) SQLTxBeginner{
		"BeginTx only": func(db *sql.DB) SQLTxBeginner { return txOnly{db} },
		"a provider":   func(db *sql.DB) SQLTxBeginner { return txAndConn{db, db} },
	} {
		d := newFakePgx(4)
		if _, err := start(d, wrap); err == nil || err.Error() != "prepared" || !slices.Equal(d.calls, append(slices.Clone(setup), "ROLLBACK")) {
			t.Errorf("%s: %v, %q", name, err, d.calls)
		}
	}
	for name, wrap := range map[string]func(*sql.DB) SQLTxBeginner{"pool": pool, "connection": single} {
		d := newFakePgx(4)
		result, err := start(d, wrap)
		if err != nil || result.RowCount != 3 || result.Truncation != AkumaTruncationExact || !slices.Equal(d.calls, all) || len(d.prepared) != 0 {
			t.Errorf("%s: %+v, %v, %q", name, result, err, d.calls)
		}
		d = newFakePgx(5)
		if result, err := start(d, wrap); result != nil || !hasCode(err, "INVALID_RESPONSE") || len(d.prepared) != 0 {
			t.Errorf("%s, a row too many: %+v, %v, %q", name, result, err, d.calls)
		}
	}
}

// bufferedPgx is a run on a pool with one connection, or on that connection.
type bufferedPgx struct {
	*testing.T
	*fakePgx
	name string
	pool *sql.DB
	conn *sql.Conn // the caller's own, or nil
}

var bufferedPgxCalls = []string{"BEGIN READ ONLY", "SELECT pg_catalog.set_config('statement_timeout', $1, true) [5000ms]", setLocal + " [app.tenant] [a]",
	"prepare " + streamSQL, "run " + streamSQL, "COMMIT", "forget " + streamSQL}

func eachBufferedPgx(t *testing.T, name string, test func(b *bufferedPgx)) {
	for _, own := range []bool{false, true} {
		b := &bufferedPgx{T: t, fakePgx: newFakePgx(4), name: fmt.Sprintf("%s, own connection %t", name, own)}
		b.pool = sql.OpenDB(b.fakePgx)
		b.pool.SetMaxOpenConns(1)
		if own {
			var err error
			if b.conn, err = b.pool.Conn(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		test(b)
		if b.conn != nil { // the test did not need it
			if err := b.conn.Close(); err != nil {
				t.Errorf("%s: the caller's connection: %v", b.name, err)
			}
		}
		if stats := b.pool.Stats(); stats.InUse != 0 {
			t.Errorf("%s: a connection stayed out: %+v", b.name, stats)
		}
		b.pool.Close()
	}
}

func (b *bufferedPgx) run(ctx context.Context) (*VerifiedResult, error) {
	var target SQLTxBeginner = b.pool
	if b.conn != nil {
		target = b.conn
	}
	return new(AkumaClient).ExecuteVerifiedResult(ctx, target, streamReply(b.T, "sql_parser_pg+row_probe", boundFor("+row_probe")), VerifiedRunOptions{TenantID: "a", RLSSetting: "app.tenant"})
}

// left checks what the run sent, and that the next borrower gets the same connection, or
// a new one after a run that discarded it.
func (b *bufferedPgx) left(calls []string, discarded bool) {
	b.Helper()
	want, opened := error(nil), 1
	if discarded {
		calls, want, opened = append(slices.Clone(calls), "close"), sql.ErrConnDone, 2
		if stats := b.pool.Stats(); stats.OpenConnections != 0 {
			b.Errorf("%s: the pool kept the connection: %+v", b.name, stats)
		}
	}
	if !slices.Equal(b.calls, calls) {
		b.Errorf("%s: %q", b.name, b.calls)
	}
	if b.conn != nil {
		if err := b.conn.Close(); err != want {
			b.Errorf("%s: the caller's connection: %v", b.name, err)
		}
		b.conn = nil
	}
	if stats := b.pool.Stats(); stats.InUse != 0 {
		b.Errorf("%s: a connection stayed out: %+v", b.name, stats)
	}
	b.next(opened)
}

func (b *bufferedPgx) next(opened int) {
	b.Helper()
	clear(b.fail)
	b.after, b.read, b.rowsErr, b.columns = nil, 0, nil, []string{"id"}
	if result, err := b.run(context.Background()); err != nil || result.RowCount != 3 || b.opened != opened || b.status != 'I' || len(b.prepared) != 0 {
		b.Errorf("%s: the next run: %+v, %v, %d connections, state %c", b.name, result, err, b.opened, b.status)
	}
}

// Each statement that the server refuses ends the run with its error. The connection stays
// only if the transaction and the statement of the run are gone for certain.
func TestBufferedPgxRefused(t *testing.T) {
	allowFakes(t)
	for i, statement := range bufferedPgxCalls {
		for _, rollback := range []error{nil, errors.New("rollback")} {
			eachBufferedPgx(t, fmt.Sprintf("%s fails, then ROLLBACK: %v", statement, rollback), func(b *bufferedPgx) {
				refused := errors.New("refused")
				b.fail[statement], b.fail["ROLLBACK"] = refused, rollback
				result, err := b.run(context.Background())
				if statement == "forget "+streamSQL { // the rows are good
					if err != nil || result.RowCount != 3 {
						t.Errorf("%s: %+v, %v", b.name, result, err)
					}
				} else if result != nil || err != refused {
					t.Errorf("%s: %+v, %v", b.name, result, err)
				}
				calls := slices.Clone(bufferedPgxCalls[:i+1])
				if i > 0 && i < 5 { // the transaction is open
					calls = append(calls, "ROLLBACK")
				}
				if statement == "run "+streamSQL && rollback == nil {
					calls = append(calls, "forget "+streamSQL)
				}
				b.left(calls, i > 0 && rollback != nil || i >= 5)
			})
		}
	}
}

// A connection that the driver calls bad is closed although the ROLLBACK works, and the next
// borrower gets a new one. That holds too if closing the rows says it after another error.
// The caller gets the first error. After any other error the connection stays.
func TestBufferedPgxBadConnection(t *testing.T) {
	allowFakes(t)
	for _, failure := range []error{driver.ErrBadConn, fmt.Errorf("lost: %w", driver.ErrBadConn), errors.New("refused")} {
		bad := errors.Is(failure, driver.ErrBadConn)
		for _, step := range append(slices.Clone(bufferedPgxCalls[1:5]), "close", "duplicate columns, then close") {
			eachBufferedPgx(t, fmt.Sprintf("%s: %v", step, failure), func(b *bufferedPgx) {
				i := slices.Index(bufferedPgxCalls, step)
				if i > 0 {
					b.fail[step] = failure
				} else if i, b.rowsErr = 4, failure; step != "close" {
					b.columns = []string{"id", "id"}
				}
				result, err := b.run(context.Background())
				if first := err == failure; result != nil || first == (len(b.columns) == 2) || !first && !hasCode(err, "INVALID_RESPONSE") {
					t.Errorf("%s: %+v, %v", b.name, result, err)
				}
				calls := append(slices.Clone(bufferedPgxCalls[:i+1]), "ROLLBACK")
				if !bad && i == 4 {
					calls = append(calls, "forget "+streamSQL)
				}
				b.left(calls, bad)
			})
		}
	}
}

// Only the runner ends the transaction of a caller who cancels. database/sql would
// do it in a goroutine of its own and close the connection while the runner uses it,
// which can panic in Conn.Raw.
func TestBufferedPgxCancelled(t *testing.T) {
	allowFakes(t)
	for i, step := range bufferedPgxCalls {
		eachBufferedPgx(t, "canceled in "+step, func(b *bufferedPgx) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b.after = func(statement string) {
				if statement == step {
					cancel()
					time.Sleep(10 * time.Millisecond) // for database/sql to notice
				}
				if statement == "ROLLBACK" && strings.Contains(string(debug.Stack()), "awaitDone") {
					t.Errorf("%s: database/sql ended the transaction", b.name)
				}
			}
			_, err := b.run(ctx)
			if i >= 5 { // too late to cancel
				if err != nil {
					t.Errorf("%s: %v", b.name, err)
				}
				b.left(bufferedPgxCalls, false)
				return
			}
			if err != context.Canceled {
				t.Errorf("%s: %v", b.name, err)
			}
			b.left(append(slices.Clone(bufferedPgxCalls[:i+1]), "ROLLBACK"), true)
		})
	}
}

// A caller can close its own *sql.Conn at any time. The connection goes back to the pool
// only when the run is over, never with the open transaction and its tenant. After a
// failure it is closed, although database/sql then does not see ErrBadConn.
func TestBufferedPgxClosedByCaller(t *testing.T) {
	allowFakes(t)
	for i, step := range bufferedPgxCalls {
		for _, outcome := range []string{"works", "is canceled", "fails at COMMIT"} {
			eachBufferedPgx(t, fmt.Sprintf("closed in %s, and the run %s", step, outcome), func(b *bufferedPgx) {
				if b.conn == nil || outcome == "fails at COMMIT" && i >= 5 {
					return
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if outcome == "fails at COMMIT" {
					b.fail["COMMIT"] = errors.New("refused")
				}
				closed := make(chan error, 1)
				b.after = func(statement string) {
					if statement == step {
						go func() { closed <- b.conn.Close() }()
						time.Sleep(10 * time.Millisecond) // for Close to claim the connection
						if outcome == "is canceled" {
							cancel()
						}
					}
				}
				_, err := b.run(ctx)
				kept := outcome == "works" || outcome == "is canceled" && i >= 5
				if (err == nil) != kept || kept && !slices.Equal(b.calls, bufferedPgxCalls) || !kept && b.calls[len(b.calls)-1] != "close" {
					t.Errorf("%s: %v, %q", b.name, err, b.calls)
				}
				if err := <-closed; err != nil {
					t.Errorf("%s: Close came too late: %v", b.name, err)
				}
				b.conn = nil
				if kept {
					b.next(1)
				} else {
					b.next(2)
				}
			})
		}
	}
}

// A connector that reports pgx's driver and wraps its connections.
type wrappedPgx struct {
	*fakePgx
	wrap func(*fakeStdlib) driver.Conn
}

func (d wrappedPgx) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := d.fakePgx.Connect(ctx)
	return d.wrap(conn.(*fakeStdlib)), err
}

// A wrapper can hide any of pgx's methods. The runner looks at the connection, not at the
// driver of its pool, so it does not take one for pgx's and does not panic. Without BeginTx
// it sends nothing. Without ExecContext it prepares, which these connections refuse.
func TestBufferedPgxWrapped(t *testing.T) {
	allowFakes(t)
	for hidden, wrap := range map[string]func(c *fakeStdlib) driver.Conn{
		"BeginTx": func(c *fakeStdlib) driver.Conn {
			return struct {
				driver.Conn
				driver.ExecerContext
				driver.QueryerContext
			}{c, c, c}
		},
		"ExecContext": func(c *fakeStdlib) driver.Conn {
			return struct {
				driver.Conn
				driver.ConnBeginTx
				driver.QueryerContext
			}{c, c, c}
		},
		"everything": func(c *fakeStdlib) driver.Conn { return struct{ driver.Conn }{c} },
	} {
		for _, own := range []bool{false, true} {
			d := wrappedPgx{newFakePgx(4), wrap}
			b := &bufferedPgx{T: t, fakePgx: d.fakePgx, name: fmt.Sprintf("hides %s, own connection %t", hidden, own), pool: sql.OpenDB(d)}
			if own {
				var err error
				if b.conn, err = b.pool.Conn(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			calls, message := []string(nil), "sql: driver does not support read-only transactions"
			if hidden == "ExecContext" {
				calls, message = []string{"BEGIN READ ONLY", "ROLLBACK"}, "prepared"
			}
			if result, err := b.run(context.Background()); result != nil || err == nil || err.Error() != message || !slices.Equal(d.calls, calls) {
				t.Errorf("%s: %+v, %v, %q", b.name, result, err, d.calls)
			}
			if own {
				if err := b.conn.Close(); err != nil {
					t.Errorf("%s: the caller's connection: %v", b.name, err)
				}
			}
			if stats := b.pool.Stats(); stats.InUse != 0 || stats.OpenConnections != 1 {
				t.Errorf("%s: %+v", b.name, stats)
			}
			b.pool.Close()
		}
	}
}

// askedPool counts how often it is asked for a connection.
type askedPool struct {
	*sql.DB
	times int
}

func (p *askedPool) Conn(ctx context.Context) (*sql.Conn, error) {
	p.times++
	return p.DB.Conn(ctx)
}

// A run whose context has ended sends nothing and leaves the connection open.
func TestStreamCancelledBefore(t *testing.T) {
	allowFakes(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	sink := func(context.Context, []map[string]any) error { t.Error("the sink was called"); return nil }
	for _, checker := range []string{"sql_parser_pg", "sql_parser_mysql"} {
		mysql := strings.Contains(checker, "mysql")
		for _, ctx := range []context.Context{cancelled, expired} {
			pg, my := newFakePgx(3), newRowBoundDB(3)
			db := sql.OpenDB(pg)
			if mysql {
				db = sql.OpenDB(my)
			}
			run := func(on SQLTxBeginner) {
				t.Helper()
				result, err := streamVerified(ctx, on, streamReply(t, checker, boundFor(checker)), VerifiedStreamOptions{TenantID: "a", BatchRows: 1}, sink)
				if result != nil || err != ctx.Err() || len(pg.calls) != 0 || len(my.calls) != 0 {
					t.Errorf("%s: %+v, %v, %q, %q", checker, result, err, pg.calls, my.texts())
				}
			}
			run(db)
			asked := &askedPool{DB: db}
			run(asked)
			if asked.times != 0 || db.Stats().OpenConnections != 0 {
				t.Errorf("%s: the run asked for a connection %d times and has %d", checker, asked.times, db.Stats().OpenConnections)
			}
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			run(conn)
			// The context can also end while the pool looks for a connection.
			s := &rowStream{caller: ctx, run: ctx}
			plan := verifiedPlan{sql: streamSQL, mysql: mysql, opts: VerifiedRunOptions{Timeout: time.Second}}
			if mysql {
				err = s.mysql(conn, plan)
			} else {
				err = s.postgres(conn, plan)
			}
			if err != ctx.Err() || len(pg.calls) != 0 || len(my.calls) != 0 || conn.Raw(func(any) error { return nil }) != nil || db.Stats().OpenConnections != 1 {
				t.Errorf("%s: %v, %q, %q", checker, err, pg.calls, my.texts())
			}
			conn.Close()
			db.Close()
		}
	}
}

func TestStreamSink(t *testing.T) {
	allowFakes(t)
	for _, checker := range []string{"sql_parser_pg", "sql_parser_mysql"} {
		type sink = func(ctx context.Context, cancel context.CancelFunc) error
		release := make(chan struct{})
		defer close(release)
		failed := errors.New("failed")
		for name, tc := range map[string]struct {
			sink sink
			want func(error) bool
		}{
			"fails":              {func(context.Context, context.CancelFunc) error { return failed }, func(err error) bool { return errors.Is(err, failed) }},
			"ends its goroutine": {func(context.Context, context.CancelFunc) error { runtime.Goexit(); return nil }, func(err error) bool { return err != nil }},
			"never returns": {func(context.Context, context.CancelFunc) error { <-release; return nil }, func(err error) bool {
				return hasCode(err, "STREAM_SINK_TIMEOUT") && errors.Is(err, context.DeadlineExceeded)
			}},
			"returns when its context ends": {func(ctx context.Context, _ context.CancelFunc) error { <-ctx.Done(); return nil }, func(err error) bool { return hasCode(err, "STREAM_SINK_TIMEOUT") }},
			"sees the caller cancel":        {func(_ context.Context, cancel context.CancelFunc) error { cancel(); return nil }, func(err error) bool { return err == context.Canceled }},
		} {
			pg, my := newFakePgx(3), newRowBoundDB(3)
			// An abandoned sink still runs, so it shares nothing that changes.
			var calls atomic.Int32
			sink := tc.sink
			db := sql.OpenDB(pg)
			if strings.Contains(checker, "mysql") {
				db = sql.OpenDB(my)
			}
			ctx, cancel := context.WithCancel(context.Background())
			result, err := streamVerified(ctx, db, streamReply(t, checker, boundFor(checker)), VerifiedStreamOptions{TenantID: "a", BatchRows: 1, Timeout: 50 * time.Millisecond}, func(ctx context.Context, _ []map[string]any) error {
				calls.Add(1)
				return sink(ctx, cancel)
			})
			cancel()
			if result != nil || !tc.want(err) || calls.Load() != 1 {
				t.Errorf("%s, %s: %+v, %v, %d calls", checker, name, result, err, calls.Load())
			}
			if db.Stats().OpenConnections != 0 {
				t.Errorf("%s, %s: the pool kept the connection", checker, name)
			}
			db.Close()
		}
		func() {
			db := sql.OpenDB(newFakePgx(3))
			if strings.Contains(checker, "mysql") {
				db = sql.OpenDB(newRowBoundDB(3))
			}
			defer db.Close()
			defer func() {
				if p := recover(); p != "sink" || db.Stats().OpenConnections != 0 {
					t.Errorf("%s: recovered %v with %d connections", checker, p, db.Stats().OpenConnections)
				}
			}()
			_, _ = streamVerified(context.Background(), db, streamReply(t, checker, boundFor(checker)), VerifiedStreamOptions{TenantID: "a", BatchRows: 1}, func(context.Context, []map[string]any) error { panic("sink") })
		}()
	}
}

// Everything here is refused before a connection is taken.
func TestStreamRefusals(t *testing.T) {
	const export = `{"cap":5000,"sqlLimit":5000,"source":"injected","probe":false,"probeRequested":true}`
	ok := func(context.Context, []map[string]any) error { return nil }
	pg, my := newFakePgx(0), newRowBoundDB(0)
	pgDB, myDB := sql.OpenDB(pg), sql.OpenDB(my)
	defer pgDB.Close()
	defer myDB.Close()
	unbounded := streamReply(t, "sql_parser_pg", export)
	unbounded.RowBound = nil
	for name, tc := range map[string]struct {
		db      SQLTxBeginner
		reply   *AkumaInteractiveQueryResponse
		opts    VerifiedStreamOptions
		sink    func(context.Context, []map[string]any) error
		message string
	}{
		"no database":          {nil, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{}, ok, "database is required"},
		"no reply":             {pgDB, nil, VerifiedStreamOptions{}, ok, "expected completed SQL with verified tenant scope"},
		"no row bound":         {pgDB, unbounded, VerifiedStreamOptions{}, ok, "this runner needs a reply with a RowBound"},
		"no sink":              {pgDB, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{}, nil, "a sink is required"},
		"99 rows":              {pgDB, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{BatchRows: 99}, ok, "invalid BatchRows"},
		"5001 rows":            {pgDB, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{BatchRows: 5001}, ok, "invalid BatchRows"},
		"too long":             {pgDB, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{Timeout: 5*time.Minute + time.Millisecond}, ok, "invalid Timeout"},
		"too short":            {pgDB, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{Timeout: time.Microsecond}, ok, "invalid Timeout"},
		"RLS on MySQL":         {myDB, streamReply(t, "sql_parser_mysql", export), VerifiedStreamOptions{RLSSetting: "app.tenant"}, ok, "RLSSetting is PostgreSQL only"},
		"other PostgreSQL":     {pgDB, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{BatchRows: 100}, ok, "Export needs a PostgreSQL driver that stops reading when its context ends. Use pgx."},
		"other MySQL":          {myDB, streamReply(t, "sql_parser_mysql", export), VerifiedStreamOptions{BatchRows: 5000}, ok, "Export needs a MySQL driver that stops reading when its context ends. Use go-sql-driver/mysql."},
		"BeginTx only":         {txOnly{pgDB}, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{}, ok, "Export needs *sql.DB, *sql.Conn, or a type that also implements SQLConnProvider."},
		"BeginTx only, MySQL":  {txOnly{myDB}, streamReply(t, "sql_parser_mysql", export), VerifiedStreamOptions{}, ok, "Export needs *sql.DB, *sql.Conn, or a type that also implements SQLConnProvider."},
		"PostgreSQL for MySQL": {pgDB, streamReply(t, "sql_parser_mysql", export), VerifiedStreamOptions{}, ok, "Export needs a MySQL driver that stops reading when its context ends. Use go-sql-driver/mysql."},
	} {
		tc.opts.TenantID = "a"
		result, err := new(AkumaClient).ExecuteVerifiedStream(context.Background(), tc.db, tc.reply, tc.opts, tc.sink)
		if result != nil || !hasCode(err, "INVALID_REQUEST") || err.Error() != tc.message {
			t.Errorf("%s: %+v, %v", name, result, err)
		}
	}
	if pg.opened != 0 || len(pg.calls) != 0 || len(my.calls) != 0 {
		t.Errorf("sent %q and %q", pg.calls, my.texts())
	}
	// A type that only shows its driver on the connection is refused there.
	_, err := new(AkumaClient).ExecuteVerifiedStream(context.Background(), txAndConn{pgDB, pgDB}, streamReply(t, "sql_parser_pg", export), VerifiedStreamOptions{TenantID: "a"}, ok)
	if !hasCode(err, "INVALID_REQUEST") || !strings.HasSuffix(err.Error(), "Use pgx.") || pg.opened != 1 || len(pg.calls) != 0 {
		t.Errorf("a provider: %v, %q", err, pg.calls)
	}
	// The buffered runners name this one.
	for _, checker := range []string{"sql_parser_pg", "sql_parser_mysql"} {
		_, err := new(AkumaClient).ExecuteVerifiedResult(context.Background(), pgDB, streamReply(t, checker, export), VerifiedRunOptions{TenantID: "a"})
		if !hasCode(err, "INVALID_REQUEST") || err.Error() != "this runner reads at most 1000 rows and the reply's cap is 5000. Use ExecuteVerifiedStream." {
			t.Errorf("buffered: %v", err)
		}
	}
}

func TestExportMaxRows(t *testing.T) {
	client, value, answer := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "test"}), "a", 0
	var sent []string
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		extra := ""
		if answer != 0 {
			extra = fmt.Sprintf(`,"exportMaxRows":%d`, answer)
		}
		fmt.Fprintf(w, `{"token":"kzt_v1.test.test","expiresAt":"soon","policyRevision":1,"mode":"column_scope","sourceId":"s"%s}`, extra)
	})
	for _, tc := range []struct {
		ask, answer int
		code        string
	}{
		{0, 0, ""}, {1001, 1001, ""}, {100000, 100000, ""}, {1000, 0, "INVALID_REQUEST"}, {-1, 0, "INVALID_REQUEST"}, {100001, 0, "INVALID_REQUEST"},
		{5000, 0, "INVALID_RESPONSE"}, {5000, 6000, "INVALID_RESPONSE"}, {0, 5000, "INVALID_RESPONSE"},
	} {
		answer = tc.answer
		token, err := client.Akuma.MintTenantToken(context.Background(), "s", &AkumaTenantTokenRequest{TenantValue: &value, ExportMaxRows: tc.ask})
		if tc.code == "" && (err != nil || token.ExportMaxRows != tc.ask) || tc.code != "" && !hasCode(err, tc.code) {
			t.Errorf("%+v: %+v, %v", tc, token, err)
		}
	}
	if len(sent) != 6 || sent[0] != `{"tenantValue":"a"}` || sent[1] != `{"tenantValue":"a","exportMaxRows":1001}` {
		t.Errorf("sent %q", sent)
	}
}
