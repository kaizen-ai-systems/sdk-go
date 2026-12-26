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
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// rowBoundContract is shared byte for byte with the server and the other SDKs.
type rowBoundContract struct {
	Checkers []struct {
		Checker, Dialect string
		DBTxn, SessionTZ bool
		RowProbe         bool
	}
	InvalidCheckers []string
	RunnerSQL       []struct {
		Name, Dialect, SQL string
		Accepted           bool
	}
	RowBounds []struct {
		Name, Checker string
		RowBound      json.RawMessage
		Valid         bool
	}
	Truncation []struct {
		Name, Checker, State string
		RowBound             json.RawMessage
		Fetched, Returned    int
	}
}

const rowBoundSQL = "SELECT id FROM s.t LIMIT 4"

func loadRowBoundContract(t *testing.T) (c rowBoundContract) {
	t.Helper()
	raw, err := os.ReadFile("testdata/row_bound_contract.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &c); err != nil || len(c.Checkers) != 10 || len(c.RowBounds) == 0 || len(c.Truncation) == 0 || len(c.RunnerSQL) == 0 {
		t.Fatalf("contract fixture: %+v, %v", c, err)
	}
	return c
}

func boundFor(checker string) string {
	if strings.HasSuffix(checker, "+row_probe") {
		return `{"cap":3,"sqlLimit":4,"source":"injected","probe":true,"probeRequested":true}`
	}
	return `{"cap":3,"sqlLimit":3,"source":"injected","probe":false,"probeRequested":false}`
}

// rowBoundBody is a reply. A null bound in the fixture is a reply without one.
func rowBoundBody(checker, mode string, armed bool, bound string) string {
	member := ""
	if bound != "null" {
		member = `,"rowBound":` + bound
	}
	if strings.Contains(checker, "+session_tz") {
		member += `,"reporting":{"verified":true,"checker":"reporting_ast_pg","rules":{"requiredFilters":0,"enumColumns":0,"unitColumns":0,"measures":[]},"timezone":"` + chicago + `"}`
	}
	return fmt.Sprintf(`{"status":"completed","result":{"sql":%q},"tenantScope":{"mode":%q,"verified":true,"scopedTables":1,"sharedReferenceTables":0,"rlsArmed":%t,"checker":%q}%s}`,
		rowBoundSQL, mode, armed, checker, member)
}

func rowBoundReply(t *testing.T, checker, bound string) *AkumaInteractiveQueryResponse {
	t.Helper()
	reply, err := parseAkumaInteractiveResponse([]byte(rowBoundBody(checker, "column_ast", false, bound)))
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func hasCode(err error, code string) bool {
	var k *KaizenError
	return errors.As(err, &k) && k.Code == code
}

// rowBoundDB returns rows rows for the verified SQL, whatever its LIMIT says,
// and counts how many the runner reads.
type rowBoundDB struct {
	mysqlVerifiedDB
	reads  int
	during func() // what the caller does while the runner waits
}

func newRowBoundDB(rows int) *rowBoundDB {
	d := &rowBoundDB{mysqlVerifiedDB: mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(0)}}
	d.columns = []string{"id"}
	for i := 0; i < rows; i++ {
		d.rows = append(d.rows, []driver.Value{int64(i)})
	}
	return d
}

func (d *rowBoundDB) Connect(context.Context) (driver.Conn, error) {
	if d.during != nil {
		d.during()
	}
	return d, nil
}
func (d *rowBoundDB) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	d.calls = append(d.calls, []any{q})
	return driver.RowsAffected(0), nil
}
func (d *rowBoundDB) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if q != zoneQuery {
		return d.mysqlVerifiedDB.QueryContext(ctx, q, args)
	}
	d.calls = append(d.calls, []any{q})
	return &fakeRows{columns: []string{"set_config"}, values: []driver.Value{args[0].Value}}, nil
}
func (d *rowBoundDB) PrepareContext(_ context.Context, q string) (driver.Stmt, error) {
	d.calls = append(d.calls, []any{q})
	return &rowBoundStmt{db: d}, nil
}

type rowBoundStmt struct {
	driver.Stmt
	db   *rowBoundDB
	next int
}

func (s *rowBoundStmt) NumInput() int { return 0 }
func (s *rowBoundStmt) Close() error  { return nil }
func (s *rowBoundStmt) QueryContext(context.Context, []driver.NamedValue) (driver.Rows, error) {
	return s, nil
}
func (s *rowBoundStmt) Columns() []string { return s.db.columns }
func (s *rowBoundStmt) Next(dest []driver.Value) error {
	if s.db.during != nil {
		s.db.during()
	}
	if s.next == len(s.db.rows) {
		return io.EOF
	}
	copy(dest, s.db.rows[s.next])
	s.next++
	s.db.reads++
	return nil
}

func (d *rowBoundDB) texts() (texts []string) {
	for _, call := range d.calls {
		texts = append(texts, call[0].(string))
	}
	return texts
}

func (d *rowBoundDB) run(reply *AkumaInteractiveQueryResponse, opts VerifiedRunOptions) (*VerifiedResult, error) {
	db := sql.OpenDB(d)
	defer db.Close()
	return new(AkumaClient).ExecuteVerifiedResult(context.Background(), db, reply, opts)
}

func TestTenantScopeCheckerContract(t *testing.T) {
	contract, accepted := loadRowBoundContract(t), 0
	for _, c := range contract.Checkers {
		for _, mode := range []string{"column_ast", "schema_per_tenant", "column_ast_and_rls"} {
			for _, armed := range []bool{false, true} {
				_, err := parseAkumaInteractiveResponse([]byte(rowBoundBody(c.Checker, mode, armed, boundFor(c.Checker))))
				if valid := armed == (mode == "column_ast_and_rls") && (!armed || c.DBTxn); valid != (err == nil) || !valid && !hasCode(err, "INVALID_RESPONSE") {
					t.Errorf("%s, %s, armed %t: %v", c.Checker, mode, armed, err)
				} else if valid {
					accepted++
				}
			}
		}
		if got := tenantScopeCheckers[c.Checker]; got != (tenantScopeChecker{mysql: c.Dialect == "mysql", dbTxn: c.DBTxn, sessionTZ: c.SessionTZ, rowProbe: c.RowProbe}) {
			t.Errorf("%s = %+v", c.Checker, got)
		}
	}
	if accepted != 24 || len(tenantScopeCheckers) != len(contract.Checkers) {
		t.Fatalf("accepted %d pairs and hold %d checkers", accepted, len(tenantScopeCheckers))
	}
	for _, checker := range contract.InvalidCheckers {
		if _, err := parseAkumaInteractiveResponse([]byte(rowBoundBody(checker, "column_ast", false, boundFor("")))); !hasCode(err, "INVALID_RESPONSE") {
			t.Errorf("accepted %q: %v", checker, err)
		}
		d, reply := newRowBoundDB(0), rowBoundReply(t, "sql_parser_pg", boundFor(""))
		reply.TenantScope.Checker = checker
		if _, err := d.run(reply, VerifiedRunOptions{TenantID: "a"}); !hasCode(err, "INVALID_REQUEST") || len(d.calls) != 0 {
			t.Errorf("ran %q: %q, %v", checker, d.texts(), err)
		}
	}
}

// Every checker comparison goes through the one table.
func TestTenantScopeCheckerLiterals(t *testing.T) {
	files, err := parser.ParseDir(token.NewFileSet(), ".", func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, file := range files["kaizen"].Files {
		ast.Inspect(file, func(n ast.Node) bool {
			if spec, ok := n.(*ast.ValueSpec); ok && spec.Names[0].Name == "tenantScopeCheckers" {
				return false
			}
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "sql_parser_") {
				found = append(found, lit.Value)
			}
			return true
		})
	}
	if len(files["kaizen"].Files) == 0 || len(found) != 0 {
		t.Fatalf("checker values outside the table: %q", found)
	}
}

func TestRowBoundContract(t *testing.T) {
	for _, tc := range loadRowBoundContract(t).RowBounds {
		reply, err := parseAkumaInteractiveResponse([]byte(rowBoundBody(tc.Checker, "column_ast", false, string(tc.RowBound))))
		if !tc.Valid {
			if !hasCode(err, "INVALID_RESPONSE") {
				t.Errorf("%s: parsed, %v", tc.Name, err)
			}
			// A bound that a Go value can hold is refused again before any I/O.
			forged, d := rowBoundReply(t, tc.Checker, boundFor(tc.Checker)), newRowBoundDB(0)
			if forged.RowBound = nil; string(tc.RowBound) != "null" && json.Unmarshal(tc.RowBound, &forged.RowBound) != nil || tc.Name == "missing probeRequested" {
				continue
			}
			if _, err := d.run(forged, VerifiedRunOptions{TenantID: "a"}); !hasCode(err, "INVALID_REQUEST") || len(d.calls) != 0 {
				t.Errorf("%s: ran %q, %v", tc.Name, d.texts(), err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.Name, err)
			continue
		}
		d := newRowBoundDB(0)
		result, err := d.run(reply, VerifiedRunOptions{TenantID: "a"})
		if reply.RowBound.Cap > 1000 {
			if !hasCode(err, "INVALID_REQUEST") || len(d.calls) != 0 {
				t.Errorf("%s: ran a cap of %d: %v", tc.Name, reply.RowBound.Cap, err)
			}
		} else if want := (&VerifiedResult{Rows: []map[string]any{}, RowCap: reply.RowBound.Cap, Truncation: "none"}); err != nil || !reflect.DeepEqual(result, want) {
			t.Errorf("%s: %+v, %v", tc.Name, result, err)
		}
	}
	for _, body := range []string{
		`{"status":"completed","result":{"sql":"SELECT 1 LIMIT 3"},"rowBound":` + boundFor("") + `}`,
		`{"status":"completed","result":{"sql":"SELECT 1 LIMIT 3"},"rowBound":null}`,
		`{"status":"completed","result":{"sql":"SELECT 1 LIMIT 3"},"code":"row_bound_unproven"}`,
		`{"status":"abstained","code":"row_bound_unproven","rowBound":` + boundFor("") + `}`,
		strings.TrimSuffix(rowBoundBody("sql_parser_pg", "column_ast", false, "null"), "}") + `,"rowBound":null}`,
	} {
		if _, err := parseAkumaInteractiveResponse([]byte(body)); !hasCode(err, "INVALID_RESPONSE") {
			t.Errorf("accepted %s: %v", body, err)
		}
	}
	if reply, err := parseAkumaInteractiveResponse([]byte(`{"status":"abstained","code":"row_bound_unproven"}`)); err != nil || reply.Code != "row_bound_unproven" {
		t.Fatalf("refusal: %+v, %v", reply, err)
	}
}

func TestRowBoundRunnerSQL(t *testing.T) {
	for _, tc := range loadRowBoundContract(t).RunnerSQL {
		checker := "sql_parser_pg"
		if tc.Dialect == "mysql" {
			checker = "sql_parser_mysql"
		}
		d, reply := newRowBoundDB(1), rowBoundReply(t, checker, boundFor(checker))
		reply.Result.SQL = tc.SQL
		result, err := d.run(reply, VerifiedRunOptions{TenantID: "a"})
		if tc.Accepted {
			if err != nil || result.RowCount != 1 || !slices.Contains(d.texts(), tc.SQL) {
				t.Errorf("%s: %+v, %q, %v", tc.Name, result, d.texts(), err)
			}
		} else if !hasCode(err, "INVALID_REQUEST") || len(d.calls) != 0 {
			t.Errorf("%s: ran %q, %v", tc.Name, d.texts(), err)
		}
	}
}

func TestVerifiedResultTruncation(t *testing.T) {
	for _, tc := range loadRowBoundContract(t).Truncation {
		reply := rowBoundReply(t, tc.Checker, string(tc.RowBound))
		// Five more rows than the case names, so that a runner that reads on is seen.
		extra := 0
		if tc.State == "invalid" {
			extra = 5
		}
		d := newRowBoundDB(tc.Fetched + extra)
		result, err := d.run(reply, VerifiedRunOptions{TenantID: "a"})
		legacyDB := newRowBoundDB(tc.Fetched + extra)
		db := sql.OpenDB(legacyDB)
		rows, legacyErr := new(AkumaClient).ExecuteVerified(context.Background(), db, reply, ExecuteVerifiedOptions{TenantID: "a"})
		db.Close()
		if tc.State == "invalid" {
			if result != nil || rows != nil || !hasCode(err, "INVALID_RESPONSE") || !hasCode(legacyErr, "INVALID_RESPONSE") || d.reads != reply.RowBound.SQLLimit+1 {
				t.Errorf("%s: %+v after %d reads, %v, %v", tc.Name, result, d.reads, err, legacyErr)
			}
			if texts := d.texts(); reply.TenantScope.Checker == "sql_parser_mysql" && !slices.Contains(texts, "ROLLBACK") {
				t.Errorf("%s: left the transaction open: %q", tc.Name, texts)
			}
			continue
		}
		want := &VerifiedResult{Rows: []map[string]any{}, RowCount: tc.Returned, Truncation: AkumaTruncation(tc.State), Truncated: tc.State == "exact" || tc.State == "possible"}
		for i := 0; i < tc.Returned; i++ {
			want.Rows = append(want.Rows, map[string]any{"id": int64(i)})
		}
		if reply.RowBound != nil {
			want.RowCap = reply.RowBound.Cap
		}
		if err != nil || !reflect.DeepEqual(result, want) {
			t.Errorf("%s: %+v, %v, want %+v", tc.Name, result, err, want)
		}
		if tc.State != "exact" {
			if legacyErr != nil || !reflect.DeepEqual(rows, want.Rows) {
				t.Errorf("%s: ExecuteVerified = %v, %v", tc.Name, rows, legacyErr)
			}
			continue
		}
		var truncated *ResultTruncatedError
		message := fmt.Sprintf("The result has more rows than the cap of %d. Use ExecuteVerifiedResult to read the first %d and see that rows were left out.", tc.Returned, tc.Returned)
		if rows != nil || !errors.As(legacyErr, &truncated) || truncated.RowCap != tc.Returned || !hasCode(legacyErr, "RESULT_TRUNCATED") || legacyErr.Error() != message {
			t.Errorf("%s: ExecuteVerified = %v, %v", tc.Name, rows, legacyErr)
		}
	}
}

// The caller keeps the reply. A change to it while the query runs must not lift
// the cap that was checked.
func TestVerifiedReplyChangedWhileRunning(t *testing.T) {
	changes := map[string]func(*AkumaInteractiveQueryResponse){
		"removed":               func(r *AkumaInteractiveQueryResponse) { r.RowBound = nil },
		"replaced":              func(r *AkumaInteractiveQueryResponse) { r.RowBound = &AkumaRowBound{Cap: 100, SQLLimit: 100} },
		"cap raised":            func(r *AkumaInteractiveQueryResponse) { r.RowBound.Cap = 4 },
		"cap and limit raised":  func(r *AkumaInteractiveQueryResponse) { r.RowBound.Cap, r.RowBound.SQLLimit = 1000, 1001 },
		"probe dropped":         func(r *AkumaInteractiveQueryResponse) { r.RowBound.Cap, r.RowBound.Probe = 4, false },
		"the whole reply reset": func(r *AkumaInteractiveQueryResponse) { *r = AkumaInteractiveQueryResponse{} },
	}
	for _, checker := range []string{"sql_parser_pg+row_probe", "sql_parser_mysql+row_probe"} {
		for name, change := range changes {
			// Four rows are three and the probe row. Five are more than the SQL allows.
			for _, available := range []int{4, 5} {
				run := func(call func(*sql.DB, *AkumaInteractiveQueryResponse)) {
					reply, d := rowBoundReply(t, checker, boundFor(checker)), newRowBoundDB(available)
					checked := *reply.RowBound
					d.during = func() {
						if reply.RowBound != nil {
							change(reply)
						}
					}
					db := sql.OpenDB(d)
					defer db.Close()
					call(db, reply)
					if reply.RowBound != nil && *reply.RowBound == checked {
						t.Fatalf("%s, %s: the reply did not change", checker, name)
					}
				}
				run(func(db *sql.DB, reply *AkumaInteractiveQueryResponse) {
					result, err := new(AkumaClient).ExecuteVerifiedResult(context.Background(), db, reply, VerifiedRunOptions{TenantID: "a"})
					if available == 5 {
						if result != nil || !hasCode(err, "INVALID_RESPONSE") {
							t.Errorf("%s, %s: %+v, %v", checker, name, result, err)
						}
						return
					}
					want := &VerifiedResult{Rows: []map[string]any{{"id": int64(0)}, {"id": int64(1)}, {"id": int64(2)}}, RowCount: 3, RowCap: 3, Truncation: "exact", Truncated: true}
					if err != nil || !reflect.DeepEqual(result, want) || cap(result.Rows) != 3 {
						t.Errorf("%s, %s: %+v, %v", checker, name, result, err)
					}
				})
				run(func(db *sql.DB, reply *AkumaInteractiveQueryResponse) {
					rows, err := new(AkumaClient).ExecuteVerified(context.Background(), db, reply, ExecuteVerifiedOptions{TenantID: "a"})
					var truncated *ResultTruncatedError
					if rows != nil || available == 5 && !hasCode(err, "INVALID_RESPONSE") || available == 4 && (!errors.As(err, &truncated) || truncated.RowCap != 3) {
						t.Errorf("%s, %s: ExecuteVerified = %v, %v", checker, name, rows, err)
					}
				})
			}
		}
	}
}

// Nothing is added to the SQL, bound into it or run beside it.
func TestVerifiedStatementSet(t *testing.T) {
	useZonedDriver(t, false)
	allowed := map[string]bool{timeoutQuery: true, zoneQuery: true, settingQuery: true, "begin": true, "commit": true, "rollback": true, "SELECT VERSION()": true,
		"SELECT @@session.sql_mode, @@character_set_client, @@character_set_connection, @@session.max_execution_time": true,
		"SET TRANSACTION READ ONLY": true, "START TRANSACTION READ ONLY": true, "SET SESSION max_execution_time = 5000": true,
		"SET SESSION max_execution_time = 0": true, "ROLLBACK": true}
	for _, c := range loadRowBoundContract(t).Checkers {
		for _, armed := range []bool{false, true} {
			if armed && !c.DBTxn {
				continue
			}
			for fetched := 0; fetched < 6; fetched++ {
				reply, opts := rowBoundReply(t, c.Checker, boundFor(c.Checker)), VerifiedRunOptions{TenantID: "a"}
				if armed {
					reply.TenantScope.Mode, reply.TenantScope.RLSArmed, opts.RLSSetting = "column_ast_and_rls", true, "app.tenant"
				}
				d, ran := newRowBoundDB(fetched), 0
				_, _ = d.run(reply, opts)
				for _, text := range d.texts() {
					if text == rowBoundSQL {
						ran++
					} else if !allowed[text] {
						t.Errorf("%s: unexpected statement %q", c.Checker, text)
					}
				}
				if ran != 1 {
					t.Errorf("%s: ran the SQL %d times: %q", c.Checker, ran, d.texts())
				}
			}
		}
	}
}

// ExecuteVerifiedOptions keeps the fields of sdk-go v0.26.0, in order and before
// the two that reporting contracts and time zones added. SDK_CONTRACT.md says that
// those two break a literal without field names. Every option of
// ExecuteVerifiedResult that this struct does not have goes to VerifiedRunOptions.
func TestExecuteVerifiedOptionsShape(t *testing.T) {
	var fields []string
	for shape, i := reflect.TypeOf(ExecuteVerifiedOptions{}), 0; i < shape.NumField(); i++ {
		fields = append(fields, shape.Field(i).Name+" "+shape.Field(i).Type.String())
	}
	want := []string{"TenantID string", "RLSSetting string", "Timeout time.Duration", "ExpectedReportingContractHash string", "ExpectedTimezone string"}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("options = %q, want %q", fields, want)
	}
	// The signature too.
	var _ func(*AkumaClient, context.Context, SQLTxBeginner, *AkumaInteractiveQueryResponse, ExecuteVerifiedOptions) ([]map[string]any, error) = (*AkumaClient).ExecuteVerified
}

func TestQueryExecutionIsExplicit(t *testing.T) {
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "test"})
	var bodies []string
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		fmt.Fprint(w, `{"status":"abstained"}`)
	})
	for _, execution := range []*AkumaQueryExecution{nil, {RowProbe: true}} {
		if _, err := client.Akuma.QueryInteractive(context.Background(), &AkumaInteractiveQueryRequest{Dialect: "postgres", Prompt: "Rows?", Execution: execution}); err != nil {
			t.Fatal(err)
		}
	}
	// The legacy endpoint refuses execution, so Query leaves it out and keeps the
	// caller's request as it was.
	legacy := &AkumaQueryRequest{Dialect: "postgres", Prompt: "Rows?", Execution: &AkumaQueryExecution{RowProbe: true}}
	if _, err := client.Akuma.Query(context.Background(), legacy); err != nil || legacy.Execution == nil {
		t.Fatalf("legacy query: %+v, %v", legacy, err)
	}
	if want := []string{`{"dialect":"postgres","prompt":"Rows?"}`, `{"dialect":"postgres","prompt":"Rows?","execution":{"rowProbe":true}}`, `{"dialect":"postgres","prompt":"Rows?"}`}; !slices.Equal(bodies, want) {
		t.Fatalf("sent %q", bodies)
	}
}
