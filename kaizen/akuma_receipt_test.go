package kaizen

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// receiptContract is shared byte for byte with the server and the other SDKs.
// Its receipts carry no signature, because no SDK can check one.
type receiptContract struct {
	SQL   string
	Bases map[string]struct {
		Checker  string
		RowBound json.RawMessage
		Claims   json.RawMessage
	}
	Receipts []struct {
		Name, Base string
		Claims     json.RawMessage
		Reply      map[string]json.RawMessage // a null rowBound removes it
		Valid      bool
		Malformed  bool // the reply is refused without the receipt too
	}
	Payloads []struct {
		Name    string
		Replace []string
		Latin1  bool // each character is one byte
		Valid   bool
	}
	Tokens []struct {
		Name, Token string
		Valid       bool
	}
	Lengths []struct {
		Bytes int
		Valid bool
	}
	Summary         json.RawMessage
	ContractSummary json.RawMessage
	Summaries       []struct {
		Name, Remove string
		Set          map[string]json.RawMessage
		Valid        bool
		Aggregates   []string
	}
	Verifications []struct {
		Name, Base string // the base "verified" when empty
		Request    struct {
			SQL             string // the contract's own when empty
			Dialect         SQLDialect
			MaxRows         int
			RowProbe        *bool
			SessionTimezone *bool
			Rebound         bool
		}
		Reply  map[string]json.RawMessage
		Remove []string
		Valid  bool
	}
}

var unsignedReceipt = strings.Repeat("A", 43)

func loadReceiptContract(t *testing.T) (c receiptContract) {
	t.Helper()
	raw, err := os.ReadFile("testdata/receipt_contract.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &c); err != nil || len(c.Receipts) == 0 || len(c.Payloads) == 0 || len(c.Tokens) == 0 || len(c.Lengths) == 0 || len(c.Summaries) == 0 || len(c.Verifications) == 0 {
		t.Fatalf("contract fixture: %v", err)
	}
	return c
}

// payload is the claims JSON of a base with some claims changed.
func (c receiptContract) payload(t *testing.T, base string, changes json.RawMessage) string {
	t.Helper()
	var claims receiptClaims
	if err := json.Unmarshal(c.Bases[base].Claims, &claims); err != nil {
		t.Fatal(err)
	}
	if len(changes) > 0 {
		if err := json.Unmarshal(changes, &claims); err != nil {
			t.Fatal(err)
		}
	}
	if sum := sha256.Sum256([]byte(c.SQL)); claims.SQLHash == "$sql" {
		claims.SQLHash = hex.EncodeToString(sum[:])
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func receiptOf(payload string) string {
	return "kzr_v1." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + unsignedReceipt
}

// envelope is a base's reply with some members changed.
func (c receiptContract) envelope(t *testing.T, base string, members ...map[string]json.RawMessage) []byte {
	t.Helper()
	reply := map[string]json.RawMessage{
		"status": json.RawMessage(`"completed"`), "rowBound": c.Bases[base].RowBound,
		"tenantScope": json.RawMessage(fmt.Sprintf(`{"mode":"column_ast","verified":true,"scopedTables":1,"sharedReferenceTables":0,"rlsArmed":false,"checker":%q}`, c.Bases[base].Checker)),
	}
	sqlText, _ := json.Marshal(c.SQL)
	for _, changes := range members {
		maps.Copy(reply, changes)
	}
	if text, ok := reply["sql"]; ok {
		sqlText = text
		delete(reply, "sql")
	}
	if string(reply["rowBound"]) == "null" {
		delete(reply, "rowBound")
	}
	reply["result"] = json.RawMessage(`{"sql":` + string(sqlText) + `}`)
	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// checkReceipt gives a receipt to the parser and, on a reply that has none, to
// the runner.
func checkReceipt(t *testing.T, name string, c receiptContract, base, receipt string, reply map[string]json.RawMessage, valid bool) {
	t.Helper()
	encoded, _ := json.Marshal(receipt)
	parsed, err := parseAkumaInteractiveResponse(c.envelope(t, base, reply, map[string]json.RawMessage{"receipt": encoded}))
	if valid && (err != nil || parsed.Receipt != receipt) || !valid && !hasCode(err, "INVALID_RESPONSE") {
		t.Errorf("%s: parsed %+v, %v", name, parsed, err)
	}
	held, err := parseAkumaInteractiveResponse(c.envelope(t, base, reply))
	if err != nil || held.Receipt != "" {
		t.Fatalf("%s without a receipt: %+v, %v", name, held, err)
	}
	if held.Receipt = receipt; receipt == "" {
		return // "" is no receipt in Go
	}
	useZonedDriver(t, false)
	d := newRowBoundDB(1)
	result, err := d.run(held, VerifiedRunOptions{TenantID: "a"})
	if valid && held.RowBound.Cap <= akumaDefaultRowCap {
		if err != nil || result.RowCount != 1 {
			t.Errorf("%s: ran %+v, %v", name, result, err)
		}
	} else if !hasCode(err, "INVALID_REQUEST") || len(d.calls) != 0 {
		t.Errorf("%s: ran %q, %v", name, d.texts(), err)
	}
}

func TestReceiptContract(t *testing.T) {
	c := loadReceiptContract(t)
	for _, tc := range c.Receipts {
		if tc.Malformed {
			for _, receipt := range []map[string]json.RawMessage{nil, {"receipt": json.RawMessage(`"` + receiptOf(c.payload(t, tc.Base, tc.Claims)) + `"`)}} {
				if _, err := parseAkumaInteractiveResponse(c.envelope(t, tc.Base, tc.Reply, receipt)); tc.Valid || !hasCode(err, "INVALID_RESPONSE") {
					t.Errorf("%s: %v", tc.Name, err)
				}
			}
			continue
		}
		checkReceipt(t, tc.Name, c, tc.Base, receiptOf(c.payload(t, tc.Base, tc.Claims)), tc.Reply, tc.Valid)
	}
	plain := c.payload(t, "plain", nil)
	for _, tc := range c.Payloads {
		payload := plain
		if tc.Replace != nil {
			if strings.Count(plain, tc.Replace[0]) != 1 {
				t.Fatalf("%s: %q is not in the claims once", tc.Name, tc.Replace[0])
			}
			payload = strings.Replace(plain, tc.Replace[0], tc.Replace[1], 1)
		}
		if tc.Latin1 {
			var raw []byte
			for _, char := range payload {
				raw = append(raw, byte(char))
			}
			payload = string(raw)
		}
		checkReceipt(t, tc.Name, c, "plain", receiptOf(payload), nil, tc.Valid)
	}
	for _, tc := range c.Tokens {
		receipt := strings.NewReplacer("{payload}", base64.RawURLEncoding.EncodeToString([]byte(plain)), "{signature}", unsignedReceipt).Replace(tc.Token)
		checkReceipt(t, tc.Name, c, "plain", receipt, nil, tc.Valid)
	}
	for _, tc := range c.Lengths {
		receipt := receiptOf(plain)
		for n := 1; len(receipt)-len("kzr_v1.") < tc.Bytes; n++ {
			receipt = receiptOf(strings.Replace(plain, `"jti":"`, `"jti":"`+strings.Repeat("0", n), 1))
		}
		if len(receipt)-len("kzr_v1.") != tc.Bytes {
			t.Fatalf("no receipt of %d bytes", tc.Bytes)
		}
		checkReceipt(t, fmt.Sprint(tc.Bytes, " bytes"), c, "plain", receipt, nil, tc.Valid)
	}
}

func TestScopeSummaryContract(t *testing.T) {
	c := loadReceiptContract(t)
	var members map[string]json.RawMessage
	if err := json.Unmarshal(c.Summary, &members); err != nil {
		t.Fatal(err)
	}
	for _, tc := range c.Summaries {
		changed := maps.Clone(members)
		maps.Copy(changed, tc.Set)
		delete(changed, tc.Remove)
		raw, _ := json.Marshal(changed)
		reply, err := parseAkumaInteractiveResponse(c.envelope(t, "plain", map[string]json.RawMessage{"scopeSummary": raw}))
		if !tc.Valid {
			if !hasCode(err, "INVALID_RESPONSE") {
				t.Errorf("%s: parsed, %v", tc.Name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.Name, err)
			continue
		}
		var aggregates []string
		for _, unit := range reply.ScopeSummary.Units {
			aggregates = append(aggregates, unit.Aggregate)
		}
		if !slices.Equal(aggregates, tc.Aggregates) {
			t.Errorf("%s: aggregates %q", tc.Name, aggregates)
		}
		if result, err := newRowBoundDB(1).run(reply, VerifiedRunOptions{TenantID: "a"}); err != nil || result.RowCount != 1 {
			t.Errorf("%s: ran %+v, %v", tc.Name, result, err)
		}
	}

	// Every member the server sends has a field, and encodes back unchanged.
	var reply *AkumaInteractiveQueryResponse
	for _, summary := range []json.RawMessage{c.ContractSummary, c.Summary} {
		var err error
		if reply, err = parseAkumaInteractiveResponse(c.envelope(t, "plain", map[string]json.RawMessage{"scopeSummary": summary})); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		var again struct{ ScopeSummary any }
		var sent any
		if json.Unmarshal(encoded, &again) != nil || json.Unmarshal(summary, &sent) != nil || !reflect.DeepEqual(again.ScopeSummary, sent) {
			t.Errorf("encoded %s", encoded)
		}
	}
	// A nested member of a later version may have another type.
	changed := maps.Clone(members)
	changed["limit"], changed["reads"] = json.RawMessage(`"none"`), json.RawMessage(`[{"table":5,"role":"tenant_column"}]`)
	raw, _ := json.Marshal(changed)
	if later, ok := akumaDecodeScopeSummary(raw); !ok || later.Reads[0].Role != "tenant_column" || later.Sort == nil || later.Text != reply.ScopeSummary.Text {
		t.Errorf("later version: %+v", later)
	}
	// The runner refuses a summary that lost a list.
	reply.ScopeSummary.Filters = nil
	d := newRowBoundDB(0)
	if _, err := d.run(reply, VerifiedRunOptions{TenantID: "a"}); !hasCode(err, "INVALID_REQUEST") || len(d.calls) != 0 {
		t.Errorf("ran a damaged summary: %q, %v", d.texts(), err)
	}
}

// The two members belong to a proven reply.
func TestReceiptNeedsAProvenReply(t *testing.T) {
	c := loadReceiptContract(t)
	receipt, _ := json.Marshal(receiptOf(c.payload(t, "plain", nil)))
	for name, member := range map[string]string{"receipt": string(receipt), "scopeSummary": string(c.Summary)} {
		for _, body := range []string{
			`{"status":"completed","result":{"sql":"SELECT 1"},%q:%s}`,
			`{"status":"abstained","code":"row_bound_unproven",%q:%s}`,
			`{"status":"rejected","result":{"sql":"","error":"no"},%q:%s}`,
		} {
			if reply, err := parseAkumaInteractiveResponse([]byte(fmt.Sprintf(body, name, member))); !hasCode(err, "INVALID_RESPONSE") {
				t.Errorf("%s: %+v, %v", name, reply, err)
			}
		}
		for _, value := range []string{"null", "5", "[]"} {
			if reply, err := parseAkumaInteractiveResponse(c.envelope(t, "plain", map[string]json.RawMessage{name: json.RawMessage(value)})); !hasCode(err, "INVALID_RESPONSE") {
				t.Errorf("%s %s: %+v, %v", name, value, reply, err)
			}
		}
	}
}

func TestVerifyTenantSQL(t *testing.T) {
	c := loadReceiptContract(t)
	client, ctx := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "test"}), context.Background()
	var sent []string
	reply := `{"status":"abstained","code":"tenant_scope_unproven"}`
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+string(body))
		fmt.Fprint(w, reply)
	})
	refused, err := client.Akuma.VerifyTenantSQL(ctx, &AkumaVerifyTenantSQLRequest{SQL: "SELECT 1", Dialect: "postgres"})
	if err != nil || refused.Status != "abstained" || refused.Code != "tenant_scope_unproven" || refused.Result != nil {
		t.Fatalf("refused: %+v, %v", refused, err)
	}
	receipt, _ := json.Marshal(receiptOf(c.payload(t, "verified", nil)))
	reply = string(c.envelope(t, "verified", map[string]json.RawMessage{"receipt": receipt, "scopeSummary": c.Summary}))
	proven, err := client.Akuma.VerifyTenantSQL(ctx, &AkumaVerifyTenantSQLRequest{SQL: c.SQL, Dialect: "postgres", MaxRows: 1000, Execution: &AkumaQueryExecution{}})
	if err != nil || proven.Result.SQL != c.SQL || proven.Receipt == "" || proven.ScopeSummary.Version != 1 || proven.RowBound.Source != "saved" {
		t.Fatalf("proven: %+v, %v", proven, err)
	}
	if result, err := newRowBoundDB(50).run(proven, VerifiedRunOptions{TenantID: "a"}); err != nil || result.Truncation != AkumaTruncationLimitReached {
		t.Fatalf("ran %+v, %v", result, err)
	}
	reply = `{"id":"q","sourceId":"s","verified":true}`
	if saved, err := client.Akuma.VerifySavedQuery(ctx, "s", "q", nil); err != nil || saved.ID != "q" {
		t.Fatalf("owner's saved query: %+v, %v", saved, err)
	}
	quoted, _ := json.Marshal(c.SQL)
	want := []string{
		`POST /v1/akuma/queries/verify {"sql":"SELECT 1","dialect":"postgres"}`,
		`POST /v1/akuma/queries/verify {"sql":` + string(quoted) + `,"dialect":"postgres","maxRows":1000,"execution":{}}`,
	}
	if len(sent) != 3 || !slices.Equal(sent[:2], want) || !strings.HasPrefix(sent[2], "POST /v1/akuma/sources/s/saved-queries/q/verify ") {
		t.Fatalf("sent %q", sent)
	}
	for _, req := range []*AkumaVerifyTenantSQLRequest{nil, {}, {SQL: " ", Dialect: "postgres"}, {SQL: "SELECT 1"}, {SQL: "SELECT 1", Dialect: "postgres", MaxRows: -1}} {
		if _, err := client.Akuma.VerifyTenantSQL(ctx, req); !hasCode(err, "INVALID_REQUEST") || len(sent) != 3 {
			t.Errorf("%+v: %v", req, err)
		}
	}
}

// A completed reply must prove the SQL of this request, on its terms.
func TestVerifyTenantSQLMatchesTheRequest(t *testing.T) {
	c := loadReceiptContract(t)
	client, reply := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "test"}), ""
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, reply) })
	for _, tc := range c.Verifications {
		base := tc.Base
		if base == "" {
			base = "verified"
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(c.envelope(t, base, map[string]json.RawMessage{"scopeSummary": c.Summary}, tc.Reply), &members); err != nil {
			t.Fatal(err)
		}
		for _, name := range tc.Remove {
			if members[name] == nil {
				t.Fatalf("%s: the reply has no %s", tc.Name, name)
			}
			delete(members, name)
		}
		raw, _ := json.Marshal(members)
		// The shared parser accepts every one of these replies.
		if _, err := parseAkumaInteractiveResponse(raw); err != nil {
			t.Fatalf("%s: %v", tc.Name, err)
		}
		req := &AkumaVerifyTenantSQLRequest{SQL: c.SQL, Dialect: tc.Request.Dialect, MaxRows: tc.Request.MaxRows}
		if tc.Request.SQL != "" {
			req.SQL = tc.Request.SQL
		}
		if probe, zone := tc.Request.RowProbe, tc.Request.SessionTimezone; probe != nil || zone != nil {
			req.Execution = &AkumaQueryExecution{RowProbe: probe != nil && *probe, SessionTimezone: zone != nil && *zone}
		}
		if tc.Request.Rebound {
			req.Rebound = &AkumaRebound{Receipt: "kzr_v1.test.test"}
		}
		want := c.SQL
		if text := tc.Reply["sql"]; text != nil {
			_ = json.Unmarshal(text, &want)
		}
		reply = string(raw)
		got, err := client.Akuma.VerifyTenantSQL(context.Background(), req)
		if tc.Valid && (err != nil || got.Result.SQL != want) || !tc.Valid && (got != nil || !hasCode(err, "INVALID_RESPONSE")) {
			t.Errorf("%s: %+v, %v", tc.Name, got, err)
		}
	}
	for _, status := range []string{`"abstained","code":"row_bound_unproven"`, `"later"`} {
		reply = `{"status":` + status + `}`
		if got, err := client.Akuma.VerifyTenantSQL(context.Background(), &AkumaVerifyTenantSQLRequest{SQL: c.SQL, Dialect: "mysql"}); err != nil || got.Result != nil {
			t.Errorf("%s: %+v, %v", status, got, err)
		}
	}
}

// Receipts and SQL verification are both opt-in.
func TestReceiptOptions(t *testing.T) {
	client, ctx := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "test"}), context.Background()
	var bodies []string
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		fmt.Fprint(w, `{"status":"abstained","token":"kzt_v1.test.test","expiresAt":"soon","policyRevision":1,"mode":"column_scope","sourceId":"s"}`)
	})
	req := &AkumaQueryRequest{Dialect: "postgres", Prompt: "Rows?", Receipts: AkumaReceiptsSigned}
	if _, err := client.Akuma.QueryInteractive(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Akuma.Query(ctx, req); err != nil || req.Receipts != "signed" {
		t.Fatalf("legacy query: %+v, %v", req, err)
	}
	value := "a"
	for _, allow := range []bool{false, true} {
		if _, err := client.Akuma.MintTenantToken(ctx, "s", &AkumaTenantTokenRequest{TenantValue: &value, AllowSQLVerify: allow}); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{`{"dialect":"postgres","prompt":"Rows?","receipts":"signed"}`, `{"dialect":"postgres","prompt":"Rows?"}`, `{"tenantValue":"a"}`, `{"tenantValue":"a","allowSqlVerify":true}`}; !slices.Equal(bodies, want) {
		t.Fatalf("sent %q", bodies)
	}
}
