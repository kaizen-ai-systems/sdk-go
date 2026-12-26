package kaizen

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// reportingFixture is shared with the TypeScript and Python SDKs and the MCP server.
type reportingFixture struct {
	Contracts []struct {
		Dialect, ContractHash string
		Contract              json.RawMessage
	}
	Reply                 json.RawMessage
	Valid, Zoned, Invalid []reportingCase
}

// A reportingCase is an edit of the fixture's reply. Remove runs first.
type reportingCase struct {
	Name   string
	Set    map[string]any
	Remove []string
}

func loadReportingFixture(t *testing.T) (f reportingFixture) {
	t.Helper()
	raw, err := os.ReadFile("testdata/reporting_contract.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Contracts) != 4 || len(f.Valid) == 0 || len(f.Zoned) == 0 || len(f.Invalid) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	return f
}

func (f reportingFixture) reply(t *testing.T, tc reportingCase) []byte {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal(f.Reply, &root); err != nil {
		t.Fatal(err)
	}
	parent := func(path string) (node any, key string) {
		keys := strings.Split(path[1:], "/")
		node = root
		for _, key := range keys[:len(keys)-1] {
			if list, ok := node.([]any); ok {
				i, _ := strconv.Atoi(key)
				node = list[i]
			} else {
				node = node.(map[string]any)[key]
			}
		}
		return node, keys[len(keys)-1]
	}
	for _, path := range tc.Remove {
		node, key := parent(path)
		delete(node.(map[string]any), key)
	}
	for path, value := range tc.Set {
		switch node, key := parent(path); node := node.(type) {
		case []any:
			i, _ := strconv.Atoi(key)
			node[i] = value
		case map[string]any:
			node[key] = value
		}
	}
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func requireKaizenCode(t *testing.T, name string, err error, code string) {
	t.Helper()
	var k *KaizenError
	if !errors.As(err, &k) || k.Code != code {
		t.Errorf("%s: %v, want %s", name, err, code)
	}
}

func TestReportingReply(t *testing.T) {
	f := loadReportingFixture(t)
	reply, err := parseAkumaInteractiveResponse(f.Reply)
	if err != nil {
		t.Fatal(err)
	}
	assertAkumaJSONRoundTrip(t, string(f.Reply), reply)
	if reply.Reporting.ContractHash != f.Contracts[0].ContractHash || reply.Reporting.ContractRevision != 7 ||
		reply.ColumnMetadata[1].Enum.Values["2"] != "paid" || reply.ColumnMetadata[2].Unit.CurrencyOutput != "currency" {
		t.Errorf("reply: %+v", reply)
	}
	for _, tc := range f.Valid {
		reply, err := parseAkumaInteractiveResponse(f.reply(t, tc))
		if err != nil {
			t.Errorf("%s: %v", tc.Name, err)
			continue
		}
		if tc.Name == "empty column metadata" {
			if reply.ColumnMetadata == nil || len(reply.ColumnMetadata) != 0 {
				t.Errorf("%s: %#v", tc.Name, reply.ColumnMetadata)
			}
			assertAkumaJSONRoundTrip(t, string(f.reply(t, tc)), reply)
		}
	}
	for _, tc := range f.Zoned {
		reply, err := parseAkumaInteractiveResponse(f.reply(t, tc))
		if err != nil || reply.Reporting.Timezone != tc.Set["/reporting/timezone"] {
			t.Errorf("%s: %+v, %v", tc.Name, reply, err)
			continue
		}
		assertAkumaJSONRoundTrip(t, string(f.reply(t, tc)), reply)
	}
	for _, tc := range f.Invalid {
		_, err := parseAkumaInteractiveResponse(f.reply(t, tc))
		requireKaizenCode(t, tc.Name, err, "INVALID_RESPONSE")
	}
	abstained, err := parseAkumaInteractiveResponse([]byte(`{"status":"abstained","code":"reporting_contract_unproven"}`))
	if err != nil || abstained.Code != "reporting_contract_unproven" {
		t.Errorf("abstained: %+v, %v", abstained, err)
	}
	unanswered, err := parseAkumaInteractiveResponse([]byte(`{"status":"abstained","code":"join_fanout_unproven"}`))
	if err != nil || unanswered.Status != AkumaInteractiveQueryStatusAbstained || unanswered.Code != AkumaCodeJoinFanoutUnproven ||
		unanswered.Result != nil || unanswered.TenantScope != nil || unanswered.Reporting != nil {
		t.Errorf("unanswered total: %+v, %v", unanswered, err)
	}
	for name, raw := range map[string][]byte{
		"a receipt and an unproven total":  f.reply(t, reportingCase{Set: map[string]any{"/code": "join_fanout_unproven"}}),
		"no receipt and an unproven total": []byte(`{"status":"completed","code":"join_fanout_unproven","result":{"sql":"SELECT 1"}}`),
	} {
		_, err := parseAkumaInteractiveResponse(raw)
		requireKaizenCode(t, name, err, "INVALID_RESPONSE")
	}
}

// A caller can decode, build or change a reply without the client, so the runner
// checks it again. No reply that the client refuses reaches the database.
func TestReportingRunnerEntry(t *testing.T) {
	useZonedDriver(t, false)
	f := loadReportingFixture(t)
	d := &zonedDB{}
	db := sql.OpenDB(d)
	defer db.Close()
	run := func(reply *AkumaInteractiveQueryResponse) error {
		_, err := new(AkumaClient).ExecuteVerified(context.Background(), db, reply, ExecuteVerifiedOptions{TenantID: "a", RLSSetting: "app.t"})
		return err
	}
	decodeAndRun := func(raw []byte) error {
		var reply AkumaInteractiveQueryResponse
		if err := json.Unmarshal(raw, &reply); err != nil {
			return err
		}
		return run(&reply)
	}
	requireRefused := func(name string, err error) {
		t.Helper()
		var refused *KaizenError
		var mismatch *json.UnmarshalTypeError
		if !errors.As(err, &mismatch) && (!errors.As(err, &refused) || refused.Code != "INVALID_RESPONSE" && refused.Code != "INVALID_REQUEST") {
			t.Errorf("%s: %v", name, err)
		}
		if len(d.calls) != 0 {
			t.Errorf("%s: database calls %q", name, d.calls)
			d.calls = nil
		}
	}
	for _, tc := range f.Invalid {
		requireRefused(tc.Name, decodeAndRun(f.reply(t, tc)))
	}
	// Null is no value of either member, also when the other one is absent. An
	// answer without reporting looks the same to ExecuteVerified after decoding.
	for name, tc := range map[string]reportingCase{
		"reporting null, no column metadata": {Set: map[string]any{"/reporting": nil}, Remove: []string{"/columnMetadata"}},
		"column metadata null, no reporting": {Set: map[string]any{"/columnMetadata": nil}, Remove: []string{"/reporting"}},
		"column metadata null":               {Set: map[string]any{"/columnMetadata": nil}},
		"both null":                          {Set: map[string]any{"/reporting": nil, "/columnMetadata": nil}},
	} {
		raw := f.reply(t, tc)
		_, err := parseAkumaInteractiveResponse(raw)
		requireKaizenCode(t, name+", client", err, "INVALID_RESPONSE")
		var reply AkumaInteractiveQueryResponse
		requireKaizenCode(t, name+", encoding/json", json.Unmarshal(raw, &reply), "INVALID_RESPONSE")
		requireRefused(name+", the error ignored", run(&reply))
	}
	// Entries that a caller stored without the reply.
	var entries []AkumaColumnMetadata
	requireRefused("an entry without its index", json.Unmarshal([]byte(`[{"name":"status"}]`), &entries))

	built := func(change func(*AkumaInteractiveQueryResponse)) *AkumaInteractiveQueryResponse {
		reply, err := parseAkumaInteractiveResponse(f.Reply)
		if err != nil {
			t.Fatal(err)
		}
		change(reply)
		return reply
	}
	for name, change := range map[string]func(*AkumaInteractiveQueryResponse){
		"no measures":        func(r *AkumaInteractiveQueryResponse) { r.Reporting.Rules.Measures = nil },
		"no rules":           func(r *AkumaInteractiveQueryResponse) { r.Reporting.Rules = AkumaReportingRules{} },
		"an empty receipt":   func(r *AkumaInteractiveQueryResponse) { r.Reporting = &AkumaReportingReceipt{} },
		"no codes":           func(r *AkumaInteractiveQueryResponse) { r.ColumnMetadata[1].Enum.Values = nil },
		"no code type":       func(r *AkumaInteractiveQueryResponse) { r.ColumnMetadata[1].Enum.Type = "" },
		"no unit":            func(r *AkumaInteractiveQueryResponse) { r.ColumnMetadata[2].Unit = &AkumaColumnUnit{} },
		"metadata only":      func(r *AkumaInteractiveQueryResponse) { r.Reporting = nil },
		"empty metadata":     func(r *AkumaInteractiveQueryResponse) { r.Reporting, r.ColumnMetadata = nil, AkumaColumnMetadataList{} },
		"a duplicate index":  func(r *AkumaInteractiveQueryResponse) { r.ColumnMetadata[1].Index = 0 },
		"a refused question": func(r *AkumaInteractiveQueryResponse) { r.Code = "reporting_contract_unproven" },
		"an unproven total":  func(r *AkumaInteractiveQueryResponse) { r.Code = AkumaCodeJoinFanoutUnproven },
		"no receipt": func(r *AkumaInteractiveQueryResponse) {
			r.Reporting, r.ColumnMetadata, r.TenantScope.Checker = nil, nil, "sql_parser_pg+session_tz"
		},
	} {
		requireRefused(name, run(built(change)))
	}

	// Zero counts and empty collections are values.
	runs := map[string]error{
		"built, nothing applied": run(built(func(r *AkumaInteractiveQueryResponse) {
			r.Reporting.Rules = AkumaReportingRules{Measures: []string{}}
			r.ColumnMetadata[1].Enum.Values = map[string]string{}
		})),
		"built, no metadata": run(built(func(r *AkumaInteractiveQueryResponse) { r.ColumnMetadata = nil })),
		"built, a plain slice": run(built(func(r *AkumaInteractiveQueryResponse) {
			r.ColumnMetadata = []AkumaColumnMetadata{{Index: 0, Name: "currency"}}
		})),
	}
	for _, tc := range append(f.Valid, f.Zoned...) {
		if tc.Name != "MySQL" { // TestExecuteVerifiedDispatch runs one.
			runs[tc.Name] = decodeAndRun(f.reply(t, tc))
		}
	}
	for name, err := range runs {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if begins := len(slices.DeleteFunc(d.calls, func(call []any) bool { return call[0] != "begin" })); begins != len(runs) {
		t.Errorf("%d of %d valid replies ran", begins, len(runs))
	}
}

// encoding/json reads every member of a reply as it did before the reply had an
// UnmarshalJSON, and keeps what the JSON does not name.
func TestInteractiveResponseUnmarshal(t *testing.T) {
	f := loadReportingFixture(t)
	type plain AkumaInteractiveQueryResponse
	replies := [][]byte{[]byte("null"), []byte("{}"), []byte(`{"status":"needs_clarification","clarification":{"clarificationToken":"c","options":[{"id":"a","label":"A"}]}}`),
		[]byte(`{"status":"completed","metric":{"slug":"m"},"result":{"sql":"SELECT 1","rows":[{"n":1}],"warnings":["w"]},"provenance":{"dialect":"postgres"},"confirmedSemantics":[],"driftedSemantics":[],"later":1}`)}
	for _, tc := range append(f.Valid, f.Zoned...) {
		replies = append(replies, f.reply(t, tc))
	}
	for _, raw := range replies {
		got := AkumaInteractiveQueryResponse{Code: "kept", RawResponse: map[string]json.RawMessage{"kept": nil}}
		want := plain(got)
		if err := errors.Join(json.Unmarshal(raw, &got), json.Unmarshal(raw, &want)); err != nil || !reflect.DeepEqual(plain(got), want) {
			t.Errorf("%s:\n got  %+v\n want %+v, %v", raw, got, want, err)
		}
	}
}

func TestExpectedReportingContractHash(t *testing.T) {
	f := loadReportingFixture(t)
	for _, tc := range []struct {
		name, expected string
		reporting      bool
		code           string
	}{
		{"match", f.Contracts[0].ContractHash, true, ""},
		{"not asked", "", false, ""},
		{"another contract", f.Contracts[2].ContractHash, true, "REPORTING_CONTRACT_MISMATCH"},
		{"another case", strings.ToUpper(f.Contracts[0].ContractHash), true, "REPORTING_CONTRACT_MISMATCH"},
		{"no contract", f.Contracts[0].ContractHash, false, "REPORTING_CONTRACT_MISMATCH"},
	} {
		reply, err := parseAkumaInteractiveResponse(f.Reply)
		if err != nil {
			t.Fatal(err)
		}
		if !tc.reporting {
			reply.Reporting, reply.ColumnMetadata = nil, nil
		}
		d := &verifiedDB{}
		db := sql.OpenDB(d)
		_, err = new(AkumaClient).ExecuteVerified(context.Background(), db, reply, ExecuteVerifiedOptions{TenantID: "a", ExpectedReportingContractHash: tc.expected})
		db.Close()
		if tc.code == "" {
			if err != nil || len(d.calls) == 0 {
				t.Errorf("%s: %v, calls %q", tc.name, err, d.calls)
			}
			continue
		}
		requireKaizenCode(t, tc.name, err, tc.code)
		if len(d.calls) != 0 {
			t.Errorf("%s: database calls %q", tc.name, d.calls)
		}
	}
}

func TestReportingContractMethods(t *testing.T) {
	f := loadReportingFixture(t)
	ctx, revision := context.Background(), int64(6)
	for i, vector := range f.Contracts {
		var contract AkumaReportingContract
		if err := json.Unmarshal(vector.Contract, &contract); err != nil {
			t.Fatal(err)
		}
		assertAkumaJSONRoundTrip(t, string(vector.Contract), contract)
		view := fmt.Sprintf(`{"sourceId":"s","dialect":%q,"formatVersion":1,"contractRevision":7,"contractHash":%q,"contract":%s,"warnings":[{"path":"/measures/m_1","code":"integer_division"}],"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z"`,
			vector.Dialect, vector.ContractHash, vector.Contract)
		validation := fmt.Sprintf(`{"valid":true,"contractHash":%q,"contract":%s,"warnings":[]}`, vector.ContractHash, vector.Contract)
		requests := []struct{ method, path, body, response string }{
			{"GET", "", "", view + "}"},
			{"PUT", "", fmt.Sprintf(`{"contract":%s}`, vector.Contract), view + `,"unchanged":false}`},
			{"PUT", "", fmt.Sprintf(`{"contract":%s,"expectedRevision":6}`, vector.Contract), view + `,"unchanged":true}`},
			{"POST", "/validate", fmt.Sprintf(`{"contract":%s}`, vector.Contract), validation},
			{"DELETE", "", "", ""},
		}
		client := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "kz_owner"})
		client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
			want := requests[0]
			requests = requests[1:]
			var body []byte
			if r.Body != nil {
				body, _ = io.ReadAll(r.Body)
			}
			var sent, expected any
			_, _ = json.Unmarshal(body, &sent), json.Unmarshal([]byte(want.body), &expected)
			if r.Method != want.method || r.URL.RequestURI() != "/v1/akuma/sources/s%25/reporting-contract"+want.path || !reflect.DeepEqual(sent, expected) {
				t.Errorf("unexpected %s %s %s", r.Method, r.URL, body)
			}
			if want.response == "" {
				w.WriteHeader(http.StatusNoContent)
			}
			fmt.Fprint(w, want.response)
		})
		check := func(got *AkumaSourceReportingContract, err error, unchanged *bool) {
			t.Helper()
			if err != nil || got.ContractHash != vector.ContractHash || got.ContractRevision != 7 || got.Dialect != vector.Dialect ||
				!reflect.DeepEqual(got.Contract, contract) || got.Warnings[0].Code != "integer_division" || !reflect.DeepEqual(got.Unchanged, unchanged) {
				t.Errorf("contract %d: %+v, %v", i, got, err)
			}
		}
		no, yes := false, true
		got, err := client.Akuma.GetReportingContract(ctx, "s%")
		check(got, err, nil)
		got, err = client.Akuma.SetReportingContract(ctx, "s%", &contract, nil)
		check(got, err, &no)
		got, err = client.Akuma.SetReportingContract(ctx, "s%", &contract, &AkumaSetReportingContractOptions{ExpectedRevision: &revision})
		check(got, err, &yes)
		valid, err := client.Akuma.ValidateReportingContract(ctx, "s%", &contract)
		if err != nil || !valid.Valid || valid.ContractHash != vector.ContractHash || !reflect.DeepEqual(valid.Contract, contract) || valid.Warnings == nil {
			t.Errorf("validate: %+v, %v", valid, err)
		}
		if err := client.Akuma.DeleteReportingContract(ctx, "s%"); err != nil || len(requests) != 0 {
			t.Errorf("delete: %v, %d requests left", err, len(requests))
		}
	}
}

func TestReportingContractMethodErrors(t *testing.T) {
	f := loadReportingFixture(t)
	ctx, negative := context.Background(), int64(-1)
	contract := &AkumaReportingContract{Version: 1, Tables: map[string]map[string]AkumaReportingContractTable{}}
	const invalid = `{"error":"invalid reporting contract","code":"reporting_contract_invalid","problems":[{"path":"/tables","code":"empty_contract"}]}`
	a := akumaConfirmedDecodeBodyClient(t, http.StatusBadRequest, invalid).Akuma
	_, setErr := a.SetReportingContract(ctx, "s", contract, nil)
	_, validateErr := a.ValidateReportingContract(ctx, "s", contract)
	for _, err := range []error{setErr, validateErr} {
		var k *KaizenError
		if !errors.As(err, &k) || k.Status != 400 || k.Data["code"] != "reporting_contract_invalid" || len(k.Data["problems"].([]any)) != 1 {
			t.Errorf("refused contract: %#v", err)
		}
	}
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid"})
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request: %s", r.URL) })
	_, err := client.Akuma.SetReportingContract(ctx, "s", nil, nil)
	requireKaizenCode(t, "set nil", err, "INVALID_REQUEST")
	_, err = client.Akuma.SetReportingContract(ctx, "s", contract, &AkumaSetReportingContractOptions{ExpectedRevision: &negative})
	requireKaizenCode(t, "negative revision", err, "INVALID_REQUEST")
	_, err = client.Akuma.ValidateReportingContract(ctx, "s", nil)
	requireKaizenCode(t, "validate nil", err, "INVALID_REQUEST")
	_, err = client.Akuma.GetReportingContract(ctx, "s/1")
	requireKaizenCode(t, "source", err, "INVALID_REQUEST")
	requireKaizenCode(t, "delete source", client.Akuma.DeleteReportingContract(ctx, ""), "INVALID_REQUEST")

	view := fmt.Sprintf(`{"sourceId":"s","dialect":"postgres","formatVersion":1,"contractRevision":7,"contractHash":%q,"contract":%s,"warnings":[],"createdAt":"a","updatedAt":"b"}`,
		f.Contracts[0].ContractHash, f.Contracts[0].Contract)
	for _, edit := range [][2]string{{`"sourceId":"s"`, `"sourceId":""`}, {`"dialect":"postgres"`, `"dialect":"snowflake"`}, {`"formatVersion":1`, `"formatVersion":2`},
		{`"contractRevision":7`, `"contractRevision":0`}, {`"contractHash":"7a`, `"contractHash":"7A`}, {`"contract":{`, `"other":{`}, {`"warnings":[]`, `"warnings":null`},
		{`"version": 1`, `"version": 2`}, {`"updatedAt":"b"`, `"updatedAt":" "`}, {`"updatedAt":"b"`, `"updatedAt":"b","unchanged":null`}} {
		if !strings.Contains(view, edit[0]) {
			t.Fatalf("no %s in the response", edit[0])
		}
		_, err := akumaConfirmedDecodeBodyClient(t, 200, strings.Replace(view, edit[0], edit[1], 1)).Akuma.GetReportingContract(ctx, "s")
		requireKaizenCode(t, edit[1], err, "INVALID_RESPONSE")
	}
	validation := fmt.Sprintf(`{"valid":true,"contractHash":%q,"contract":{"version":1,"tables":{}},"warnings":[]}`, f.Contracts[0].ContractHash)
	for _, edit := range [][2]string{{`true`, `false`}, {`"warnings":[]`, `"warnings":{}`}, {`"tables":{}`, `"tables":null`}, {`"contractHash":"7a`, `"contractHash":"`}} {
		_, err := akumaConfirmedDecodeBodyClient(t, 200, strings.Replace(validation, edit[0], edit[1], 1)).Akuma.ValidateReportingContract(ctx, "s", contract)
		requireKaizenCode(t, edit[1], err, "INVALID_RESPONSE")
	}
}

func TestAkumaColumnFactsWire(t *testing.T) {
	yes := true
	for want, column := range map[string]AkumaColumn{
		`{"name":"a","type":"text"}`: {Name: "a", Type: "text"},
		`{"name":"a","type":"text","facts":{"notNull":false,"typeKind":"base","collation":"C","collationDeterministic":true}}`: {
			Name: "a", Type: "text", Facts: &AkumaColumnFacts{TypeKind: "base", Collation: "C", CollationDeterministic: &yes}},
	} {
		if raw, err := json.Marshal(column); err != nil || string(raw) != want {
			t.Errorf("column = %s, %v", raw, err)
		}
	}
}

// spyBeginner is a caller's type with both interfaces.
type spyBeginner struct {
	db            *sql.DB
	conn          func(context.Context) (*sql.Conn, error)
	begins, conns int
}

func (s *spyBeginner) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	s.begins++
	return s.db.BeginTx(ctx, opts)
}

func (s *spyBeginner) Conn(ctx context.Context) (*sql.Conn, error) {
	s.conns++
	return s.conn(ctx)
}

// A PostgreSQL reply runs through BeginTx, even when Conn fails or leads to
// another database, and a MySQL reply runs through Conn only.
func TestExecuteVerifiedDispatch(t *testing.T) {
	pg, my := &verifiedDB{}, &mysqlVerifiedDB{version: "8.0.46", charset: "utf8mb4", saved: int64(0)}
	pgDB, myDB := sql.OpenDB(pg), sql.OpenDB(my)
	defer pgDB.Close()
	defer myDB.Close()
	refused := func(context.Context) (*sql.Conn, error) { return nil, errors.New("no connection") }
	o := ExecuteVerifiedOptions{TenantID: "a", RLSSetting: "app.tenant"}
	want := [][]any{{"begin"}, {timeoutQuery, "5000ms"}, {settingQuery, "app.tenant", "a"}, {prepareSQL}, {verifiedSQL}, {"close"}, {"close stmt"}, {"commit"}}
	for name, conn := range map[string]func(context.Context) (*sql.Conn, error){"Conn fails": refused, "Conn is MySQL": myDB.Conn} {
		for _, checker := range []string{"sql_parser_pg", "sql_parser_pg+db_txn"} {
			pg.calls = nil
			spy, reply := &spyBeginner{db: pgDB, conn: conn}, verifiedReply()
			reply.TenantScope.Checker = checker
			_, err := new(AkumaClient).ExecuteVerified(context.Background(), spy, reply, o)
			if err != nil || spy.begins != 1 || spy.conns != 0 || !reflect.DeepEqual(pg.calls, want) || len(my.calls) != 0 {
				t.Errorf("%s, %s: BeginTx %d, Conn %d, calls %q %q, %v", name, checker, spy.begins, spy.conns, pg.calls, my.calls, err)
			}
		}
	}
	pg.calls = nil
	spy := &spyBeginner{db: pgDB, conn: myDB.Conn}
	_, err := new(AkumaClient).ExecuteVerified(context.Background(), spy, mysqlVerifiedReply(), ExecuteVerifiedOptions{TenantID: "a"})
	if err != nil || spy.begins != 0 || spy.conns != 1 || len(pg.calls) != 0 || !reflect.DeepEqual(my.calls, mysqlVerifiedCalls("max_execution_time", "5000", "0")) {
		t.Errorf("MySQL: BeginTx %d, Conn %d, calls %q %q, %v", spy.begins, spy.conns, pg.calls, my.calls, err)
	}
}
