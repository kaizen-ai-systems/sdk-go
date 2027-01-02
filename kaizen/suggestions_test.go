package kaizen

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const suggestionsJSON = `{"sourceId":"s","days":7,"since":"2026-12-25","subjectsSuppressed":false,"signals":[
	{"reason":"code_filter_undeclared","schema":"public","table":"orders","column":"status","events":14,"lastSeenDay":"2026-12-30","action":"declare_meaning","detail":""},
	{"reason":"table_not_allowed","schema":"public","table":"support_notes","column":"","events":6,"lastSeenDay":"2026-12-29","action":"review_policy","detail":"no_tenant_column"}],
	"reasonTotals":[{"reason":"model_abstained","events":3}],"truncated":false}`

const inventoryJSON = `{"sourceId":"s","dialect":"postgres","schemaRevision":7,"tables":[
	{"name":"invoices","servedAs":"public.invoices","columns":["id","org_id"]},{"name":"empty","columns":[]}]}`

// answeringOnce serves one reply and returns the request that it got.
func answeringOnce(t *testing.T, status int, reply string) (*AkumaClient, func() (*http.Request, string)) {
	t.Helper()
	var got *http.Request
	var body strings.Builder
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			t.Errorf("a second request: %s %s", r.Method, r.URL)
		}
		got = r
		var raw json.RawMessage
		if r.Body != nil && json.NewDecoder(r.Body).Decode(&raw) == nil {
			body.Write(raw)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(server.Close)
	return NewClient(&ClientConfig{APIKey: "kz_live_x", BaseURL: server.URL}).Akuma, func() (*http.Request, string) { return got, body.String() }
}

func TestListSuggestions(t *testing.T) {
	ctx, seven, one := context.Background(), 7, 1
	a, request := answeringOnce(t, 200, suggestionsJSON)
	got, err := a.ListSuggestions(ctx, "s%", &AkumaListSuggestionsRequest{Days: &seven})
	if err != nil || got.Days != 7 || got.Since != "2026-12-25" || len(got.Signals) != 2 || got.Truncated || got.SubjectsSuppressed ||
		!reflect.DeepEqual(got.Signals[1], AkumaSuggestion{Reason: "table_not_allowed", Schema: "public", Table: "support_notes", Events: 6, LastSeenDay: "2026-12-29", Action: "review_policy", Detail: "no_tenant_column"}) ||
		!reflect.DeepEqual(got.ReasonTotals, []AkumaReasonTotal{{Reason: "model_abstained", Events: 3}}) {
		t.Fatalf("suggestions = %+v, %v", got, err)
	}
	if r, _ := request(); r.Method != http.MethodGet || r.RequestURI != "/v1/akuma/sources/s%25/suggestions?days=7" {
		t.Errorf("request = %s %s", r.Method, r.RequestURI)
	}
	a, request = answeringOnce(t, 200, `{"sourceId":"s","days":7,"since":"2026-12-25","subjectsSuppressed":true,"signals":[],"reasonTotals":[],"truncated":false,"later":1}`)
	if got, err := a.ListSuggestions(ctx, "s", nil); err != nil || !got.SubjectsSuppressed || got.Signals == nil || got.ReasonTotals == nil {
		t.Errorf("suppressed = %+v, %v", got, err)
	}
	if r, _ := request(); r.RequestURI != "/v1/akuma/sources/s/suggestions" {
		t.Errorf("default request = %s", r.RequestURI)
	}

	refused := func(what string, err error, code string) {
		t.Helper()
		var apiErr *KaizenError
		if !errors.As(err, &apiErr) || apiErr.Code != code {
			t.Errorf("%s = %v, want %s", what, err, code)
		}
	}
	offline := NewClient(&ClientConfig{BaseURL: "http://127.0.0.1:1"}).Akuma
	for _, days := range []int{0, -1, 31} {
		_, err := offline.ListSuggestions(ctx, "s", &AkumaListSuggestionsRequest{Days: &days})
		refused("days", err, "INVALID_REQUEST")
	}
	for _, id := range []string{"", ".", "..", "s/1", "s?", "s 1"} {
		_, err := offline.ListSuggestions(ctx, id, nil)
		refused("source "+id, err, "INVALID_REQUEST")
		_, err = offline.GetSchemaInventory(ctx, id)
		refused("source "+id, err, "INVALID_REQUEST")
	}
	for _, change := range [][2]string{
		{`"sourceId":"s"`, `"sourceId":""`}, {`"days":7`, `"days":31`}, {`"days":7`, `"days":"7"`}, {`"days":7`, `"Days":7`}, {`"since":"2026-12-25"`, `"since":null`},
		{`"subjectsSuppressed":false`, `"subjectsSuppressed":true`}, {`"subjectsSuppressed":false,`, ``}, {`"truncated":false`, `"truncated":0`},
		{`"signals"`, `"other"`}, {`"reasonTotals":[{"reason":"model_abstained","events":3}]`, `"reasonTotals":null`}, {`"events":3`, `"events":0`},
		{`"events":14`, `"events":1.5`}, {`"reason":"code_filter_undeclared"`, `"reason":" "`}, {`"column":""`, `"column":null`}, {`,"detail":""`, ``}, {`"detail":""`, `"detail":1`},
		{`"action":"declare_meaning"`, `"action":""`}, {`"table":"orders",`, ``},
	} {
		if strings.Count(suggestionsJSON, change[0]) == 0 {
			t.Fatalf("no %s", change[0])
		}
		a, _ := answeringOnce(t, 200, strings.Replace(suggestionsJSON, change[0], change[1], 1))
		_, err := a.ListSuggestions(ctx, "s", nil)
		refused(change[1], err, "INVALID_RESPONSE")
	}
	a, _ = answeringOnce(t, 200, suggestionsJSON)
	_, err = a.ListSuggestions(ctx, "s", &AkumaListSuggestionsRequest{Days: &one})
	refused("a reply for other days", err, "INVALID_RESPONSE")
	a, _ = answeringOnce(t, 404, `{"error":"data source not found"}`)
	var apiErr *KaizenError
	if _, err := a.ListSuggestions(ctx, "s", nil); !errors.As(err, &apiErr) || apiErr.Status != 404 {
		t.Errorf("not found = %v", err)
	}
}

func TestGetSchemaInventory(t *testing.T) {
	ctx := context.Background()
	a, request := answeringOnce(t, 200, inventoryJSON)
	got, err := a.GetSchemaInventory(ctx, "s%")
	if err != nil || !reflect.DeepEqual(got, &AkumaSchemaInventory{SourceID: "s", Dialect: "postgres", SchemaRevision: 7, Tables: []AkumaInventoryTable{
		{Name: "invoices", ServedAs: "public.invoices", Columns: []string{"id", "org_id"}}, {Name: "empty", Columns: []string{}}}}) {
		t.Fatalf("inventory = %+v, %v", got, err)
	}
	if r, _ := request(); r.Method != http.MethodGet || r.RequestURI != "/v1/akuma/sources/s%25/schema-inventory" {
		t.Errorf("request = %s %s", r.Method, r.RequestURI)
	}
	a, _ = answeringOnce(t, 200, `{"sourceId":"s","dialect":"mysql","schemaRevision":0,"tables":[]}`)
	if got, err := a.GetSchemaInventory(ctx, "s"); err != nil || got.Tables == nil || got.SchemaRevision != 0 {
		t.Errorf("no schema = %+v, %v", got, err)
	}
	for _, change := range [][2]string{
		{`"sourceId":"s"`, `"sourceId":1`}, {`"dialect":"postgres"`, `"dialect":""`}, {`"schemaRevision":7`, `"schemaRevision":-1`}, {`"schemaRevision":7,`, ``}, {`"tables"`, `"Tables"`},
		{`"name":"invoices",`, ``}, {`"servedAs":"public.invoices"`, `"servedAs":null`}, {`"servedAs":"public.invoices"`, `"servedAs":""`}, {`["id","org_id"]`, `["id",1]`}, {`["id","org_id"]`, `["id",null]`}, {`"columns":[]`, `"columns":null`},
	} {
		if strings.Count(inventoryJSON, change[0]) == 0 {
			t.Fatalf("no %s", change[0])
		}
		a, _ := answeringOnce(t, 200, strings.Replace(inventoryJSON, change[0], change[1], 1))
		_, err := a.GetSchemaInventory(ctx, "s")
		var apiErr *KaizenError
		if !errors.As(err, &apiErr) || apiErr.Code != "INVALID_RESPONSE" {
			t.Errorf("%s = %v, want INVALID_RESPONSE", change[1], err)
		}
	}
	a, _ = answeringOnce(t, 409, `{"error":"schema_too_large","code":"schema_too_large"}`)
	var apiErr *KaizenError
	if _, err := a.GetSchemaInventory(ctx, "s"); !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Data["code"] != "schema_too_large" {
		t.Errorf("too large = %+v", apiErr)
	}
}

// The two members are sent exactly when they are set, 0 included, and a conflict keeps
// the live revision.
func TestSetSchemaWithTenantPolicy(t *testing.T) {
	ctx, none, twelve, column, text := context.Background(), int64(0), int64(12), "org_id", "text"
	policy := &AkumaTenantPolicyInput{Mode: "column_scope", TenantColumn: &column, TenantValueType: &text, AllowedTables: []string{"public.invoices"}}
	for name, tc := range map[string]struct {
		revision *int64
		policy   *AkumaTenantPolicyInput
		sent     string
		reply    string
		live     *int64
	}{
		"neither":     {nil, nil, ``, `{"status":"updated"}`, nil},
		"no policy":   {&none, nil, `,"expectedTenantPolicyRevision":0`, `{"status":"updated","tenantPolicyRevision":0}`, &none},
		"with policy": {&none, policy, `,"expectedTenantPolicyRevision":0,"tenantPolicy":{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","allowedTables":["public.invoices"]}`, `{"status":"updated","tenantPolicyRevision":12}`, &twelve},
	} {
		a, request := answeringOnce(t, 200, tc.reply)
		got, err := a.SetSchema(ctx, &AkumaSchemaRequest{SourceID: "s", Dialect: "postgres", Tables: []AkumaTable{}, ExpectedTenantPolicyRevision: tc.revision, TenantPolicy: tc.policy})
		if err != nil || !reflect.DeepEqual(got.TenantPolicyRevision, tc.live) {
			t.Errorf("%s = %+v, %v", name, got, err)
		}
		if _, body := request(); body != `{"sourceId":"s","dialect":"postgres","tables":[]`+tc.sent+`}` {
			t.Errorf("%s sent %s", name, body)
		}
	}
	a, _ := answeringOnce(t, 409, `{"error":"tenant policy or schema changed during the request; retry","code":"tenant_policy_conflict","currentRevision":13}`)
	_, err := a.SetSchema(ctx, &AkumaSchemaRequest{SourceID: "s", Dialect: "postgres", ExpectedTenantPolicyRevision: &twelve})
	var apiErr *KaizenError
	if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Data["code"] != "tenant_policy_conflict" || apiErr.Data["currentRevision"] != float64(13) {
		t.Errorf("conflict = %+v, %v", apiErr, err)
	}
}
