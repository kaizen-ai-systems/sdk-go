package kaizen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// scopedPolicyJSON is a policy as the API returns it, with table scopes.
var scopedPolicyJSON = strings.Replace(strings.Replace(tenantPolicyJSON, `"allowedTables":[]`, `"allowedTables":["app.ledger","app.orders"]`, 1),
	`"createdAt"`, `"tableScopes":{"app.ledger":{"tenantColumn":"owner_id"}},"warnings":[{"table":"app.ledger","code":"table_scope_stale","problem":"table_scope_column_missing"},{"code":"contract_rebind"}],"createdAt"`, 1)

const policyValidationJSON = `{"valid":true,"policy":{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","rlsSessionSetting":null,"allowedTables":["app.ledger","app.orders"],"sharedReferenceTables":[],"tenantSchemaPrefix":null,"sharedReferenceSchemas":[],"tableScopes":{"app.ledger":{"tenantColumn":"owner_id"}}},` +
	`"resolution":[{"table":"app.ledger","kind":"tenant_column","column":"owner_id","depth":0,"evidence":["inheritance_isolated","ownership_column"]},{"table":"app.orders","kind":"tenant_column","column":"org_id","depth":0,"evidence":[]}],"warnings":[]}`

// C10: a request has tableScopes exactly when its caller supplied it.
func TestTableScopesWirePresence(t *testing.T) {
	ctx := context.Background()
	column, text := "org_id", "text"
	tables := []string{"app.ledger", "app.orders"}
	policy := func(scopes *map[string]AkumaTableScope) *AkumaTenantPolicyInput {
		return &AkumaTenantPolicyInput{Mode: "column_scope", TenantColumn: &column, TenantValueType: &text, AllowedTables: tables, TableScopes: scopes}
	}
	const start = `{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","allowedTables":["app.ledger","app.orders"]`
	via := AkumaTableScope{Via: &AkumaViaScope{Column: "order_id", Parent: "app.orders", ParentKey: "id"}}
	for want, input := range map[string]*AkumaTenantPolicyInput{
		start + `}`:                  policy(nil),
		start + `,"tableScopes":{}}`: policy(&map[string]AkumaTableScope{}),
		start + `,"tableScopes":{"app.ledger":{"tenantColumn":"owner_id"}}}`:                                         policy(&map[string]AkumaTableScope{"app.ledger": {TenantColumn: "owner_id"}}),
		start + `,"tableScopes":{"app.items":{"via":{"column":"order_id","parent":"app.orders","parentKey":"id"}}}}`: policy(&map[string]AkumaTableScope{"app.items": via}),
		`{"mode":"schema_per_tenant","tableScopes":{}}`:                                                              {Mode: "schema_per_tenant", TableScopes: &map[string]AkumaTableScope{}},
	} {
		var sent []string
		client := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "kz_owner"})
		client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			sent = append(sent, r.Method+" "+r.URL.RequestURI()+" "+string(body))
			if r.Method == "POST" {
				fmt.Fprint(w, policyValidationJSON)
			} else {
				fmt.Fprint(w, tenantPolicyJSON)
			}
		})
		if _, err := client.Akuma.UpsertTenantPolicy(ctx, "s%", input); err != nil {
			t.Errorf("upsert: %v", err)
		}
		if _, err := client.Akuma.ValidateTenantPolicy(ctx, "s%", input); err != nil {
			t.Errorf("validate: %v", err)
		}
		const path = " /v1/akuma/sources/s%25/tenant-policy"
		if expected := []string{"PUT" + path + " " + want, "POST" + path + "/validate " + want}; !reflect.DeepEqual(sent, expected) {
			t.Errorf("sent %q, want %q", sent, expected)
		}
	}

	// What was read can be sent back, with and without scopes.
	for body, want := range map[string]string{
		tenantPolicyJSON: `{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","rlsSessionSetting":"app.org_id"}`,
		scopedPolicyJSON: `{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","rlsSessionSetting":"app.org_id","allowedTables":["app.ledger","app.orders"],"tableScopes":{"app.ledger":{"tenantColumn":"owner_id"}}}`,
	} {
		read, err := akumaConfirmedDecodeBodyClient(t, 200, body).Akuma.GetTenantPolicy(ctx, "s")
		if err != nil {
			t.Fatal(err)
		}
		if raw, err := json.Marshal(read.AkumaTenantPolicyInput); err != nil || string(raw) != want {
			t.Errorf("sent back %s, %v, want %s", raw, err, want)
		}
		assertAkumaJSONRoundTrip(t, body, read)
	}
}

// A policy that has members this version does not know can be sent back.
func TestTableScopesUnknownMembersRoundTrip(t *testing.T) {
	ctx := context.Background()
	const known = `{"app.items":{"via":{"column":"order_id","parent":"app.orders","parentKey":"id"}},"app.ledger":{"tenantColumn":"owner_id"}}`
	later := strings.NewReplacer(`{"app.ledger":{"tenantColumn":"owner_id"}}`,
		`{"app.items":{"later":null,"via":{"column":"order_id","later":[1],"parent":"app.orders","parentKey":"id"}},"app.ledger":{"tenantColumn":"owner_id","later":1}}`,
		`"createdAt"`, `"later":{"a":1},"createdAt"`).Replace(scopedPolicyJSON)
	if strings.Count(later, `"later"`) != 4 {
		t.Fatalf("the response has not every unknown member: %s", later)
	}
	var sent []string
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "kz_owner"})
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			body, _ := io.ReadAll(r.Body)
			sent = append(sent, string(body))
		}
		if r.Method == "POST" {
			fmt.Fprint(w, policyValidationJSON)
		} else {
			fmt.Fprint(w, later)
		}
	})
	read, err := client.Akuma.GetTenantPolicy(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Akuma.UpsertTenantPolicy(ctx, "s", &read.AkumaTenantPolicyInput); err != nil {
		t.Errorf("upsert: %v", err)
	}
	if _, err := client.Akuma.ValidateTenantPolicy(ctx, "s", &read.AkumaTenantPolicyInput); err != nil {
		t.Errorf("validate: %v", err)
	}
	want := `{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","rlsSessionSetting":"app.org_id","allowedTables":["app.ledger","app.orders"],"tableScopes":` + known + `}`
	if !reflect.DeepEqual(sent, []string{want, want}) {
		t.Errorf("sent %q, want %s twice", sent, want)
	}
}

func TestTableScopesResponses(t *testing.T) {
	ctx := context.Background()
	read := func(body string) (*AkumaSourceTenantPolicy, error) {
		return akumaConfirmedDecodeBodyClient(t, 200, body).Akuma.GetTenantPolicy(ctx, "s")
	}
	policy, err := read(scopedPolicyJSON)
	if err != nil || !reflect.DeepEqual(*policy.TableScopes, map[string]AkumaTableScope{"app.ledger": {TenantColumn: "owner_id"}}) ||
		!reflect.DeepEqual(policy.Warnings, []AkumaTenantPolicyWarning{{"app.ledger", "table_scope_stale", "table_scope_column_missing"}, {Code: "contract_rebind"}}) {
		t.Errorf("policy = %+v, %v", policy, err)
	}
	if policy, err := read(strings.Replace(scopedPolicyJSON, `{"tenantColumn":"owner_id"}`, `{"tenantColumn":"owner_id","later":1}`, 1)); err != nil || (*policy.TableScopes)["app.ledger"].TenantColumn != "owner_id" {
		t.Errorf("an unknown member: %+v, %v", policy, err)
	}
	const scope = `{"tenantColumn":"owner_id"}`
	for _, edit := range [][2]string{{`{"app.ledger":` + scope + `}`, `null`}, {`{"app.ledger":` + scope + `}`, `[]`}, {scope, `null`}, {scope, `{}`}, {scope, `{"TenantColumn":"owner_id"}`},
		{scope, `{"tenantColumn":" "}`}, {scope, `{"tenantColumn":1}`}, {scope, `{"via":{"column":"a","parent":"app.orders"}}`}, {scope, `{"tenantColumn":"a","via":{"column":"a","parent":"b","parentKey":"c"}}`},
		{scope, `{"tenantColumn":"owner_id","via":null}`}, {scope, `{"tenantColumn":null,"via":{"column":"a","parent":"b","parentKey":"c"}}`}, {scope, `{"via":null}`},
		{`"app.ledger":{`, `"":{`}, {`"code":"contract_rebind"`, `"code":""`}, {`{"code":"contract_rebind"}`, `null`}, {`{"code":"contract_rebind"}`, `"contract_rebind"`}, {`"problem":"`, `"problem":1,"x":"`}} {
		if !strings.Contains(scopedPolicyJSON, edit[0]) {
			t.Fatalf("no %s in the response", edit[0])
		}
		_, err := read(strings.Replace(scopedPolicyJSON, edit[0], edit[1], 1))
		requireKaizenCode(t, edit[1], err, "INVALID_RESPONSE")
	}
	_, err = read(strings.Replace(tenantPolicyJSON, `"createdAt"`, `"warnings":null,"createdAt"`, 1))
	requireKaizenCode(t, "warnings null", err, "INVALID_RESPONSE")

	column, text := "org_id", "text"
	input := &AkumaTenantPolicyInput{Mode: "column_scope", TenantColumn: &column, TenantValueType: &text}
	validate := func(status int, body string) (*AkumaTenantPolicyValidation, error) {
		return akumaConfirmedDecodeBodyClient(t, status, body).Akuma.ValidateTenantPolicy(ctx, "s", input)
	}
	valid, err := validate(200, policyValidationJSON)
	if err != nil || !valid.Valid || (*valid.Policy.TableScopes)["app.ledger"].TenantColumn != "owner_id" || valid.Warnings == nil || len(valid.Resolution) != 2 ||
		!reflect.DeepEqual(valid.Resolution[0], AkumaTableResolution{Table: "app.ledger", Kind: "tenant_column", Column: "owner_id", Evidence: []string{"inheritance_isolated", "ownership_column"}}) {
		t.Errorf("validation = %+v, %v", valid, err)
	}
	cleared, err := validate(200, strings.Replace(policyValidationJSON, `{"app.ledger":`+scope+`}`, `{}`, 1))
	if err != nil || cleared.Policy.TableScopes == nil || len(*cleared.Policy.TableScopes) != 0 {
		t.Errorf("{} became %+v, %v", cleared, err)
	}
	for _, edit := range [][2]string{{`true`, `false`}, {`"policy":{`, `"other":{`}, {`"allowedTables":["app.ledger","app.orders"]`, `"allowedTables":null`}, {`"kind":"tenant_column"`, `"kind":""`},
		{`"depth":0`, `"depth":-1`}, {`"depth":0`, `"depth":null`}, {`"depth":0,`, ``}, {`"evidence":[]`, `"evidence":null`}, {`"evidence":[]`, `"evidence":[1]`}, {`"warnings":[]`, `"warnings":null`}, {`"resolution"`, `"other"`}} {
		if !strings.Contains(policyValidationJSON, edit[0]) {
			t.Fatalf("no %s in the response", edit[0])
		}
		_, err := validate(200, strings.Replace(policyValidationJSON, edit[0], edit[1], 1))
		requireKaizenCode(t, edit[1], err, "INVALID_RESPONSE")
	}
	_, err = validate(400, `{"error":"invalid tenant policy","code":"tenant_policy_invalid","problems":[{"path":"/tableScopes/app.items/via","code":"table_scope_via_unavailable"}]}`)
	var refused *KaizenError
	if !errors.As(err, &refused) || refused.Status != 400 || refused.Data["code"] != "tenant_policy_invalid" || len(refused.Data["problems"].([]any)) != 1 {
		t.Errorf("refused policy: %#v", err)
	}
}

func TestTableScopesInvalidRequests(t *testing.T) {
	ctx := context.Background()
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid"})
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request: %s", r.URL) })
	column, text := "org_id", "text"
	var missing map[string]AkumaTableScope
	many := map[string]AkumaTableScope{}
	for i := 0; i < 101; i++ {
		many[fmt.Sprintf("app.t%d", i)] = AkumaTableScope{TenantColumn: "a"}
	}
	via := &AkumaViaScope{Column: "a", Parent: "app.orders", ParentKey: "id"}
	for name, scopes := range map[string]map[string]AkumaTableScope{"a nil map": missing, "too many": many, "no table": {"": {TenantColumn: "a"}}, "no member": {"app.t": {}},
		"two members": {"app.t": {TenantColumn: "a", Via: via}}, "blank column": {"app.t": {TenantColumn: " "}}, "half a parent": {"app.t": {Via: &AkumaViaScope{Column: "a", Parent: "app.orders"}}}} {
		scopes := scopes
		input := &AkumaTenantPolicyInput{Mode: "column_scope", TenantColumn: &column, TenantValueType: &text, TableScopes: &scopes}
		_, err := client.Akuma.UpsertTenantPolicy(ctx, "s", input)
		requireKaizenCode(t, name, err, "INVALID_REQUEST")
		_, err = client.Akuma.ValidateTenantPolicy(ctx, "s", input)
		requireKaizenCode(t, name, err, "INVALID_REQUEST")
	}
	_, err := client.Akuma.UpsertTenantPolicy(ctx, "s", &AkumaTenantPolicyInput{Mode: "schema_per_tenant", TableScopes: &map[string]AkumaTableScope{"app.t": {TenantColumn: "a"}}})
	requireKaizenCode(t, "schema per tenant", err, "INVALID_REQUEST")
	_, err = client.Akuma.ValidateTenantPolicy(ctx, "s", nil)
	requireKaizenCode(t, "nil", err, "INVALID_REQUEST")
	_, err = client.Akuma.ValidateTenantPolicy(ctx, "s/1", &AkumaTenantPolicyInput{Mode: "schema_per_tenant"})
	requireKaizenCode(t, "source", err, "INVALID_REQUEST")
}

func TestSchemaEvidenceWire(t *testing.T) {
	yes, no := true, false
	for want, value := range map[string]any{
		`{"dialect":"mysql","tables":[]}`:                     AkumaSchemaRequest{Dialect: "mysql", Tables: []AkumaTable{}},
		`{"dialect":"mysql","tables":[],"keyEvidence":1}`:     AkumaSchemaRequest{Dialect: "mysql", Tables: []AkumaTable{}, KeyEvidence: 1},
		`{"notNull":true,"typeKind":"base","unsigned":false}`: AkumaColumnFacts{NotNull: true, TypeKind: "base", Unsigned: &no},
		`{"name":"t","columns":[],"uniqueKeys":[["b","a"]],"facts":{"ancestors":[],"ordinaryChildren":false,"partitionDescendants":["app.p"],"partitionDescendantsComplete":true,"keyGaps":["column_grants"]}}`: AkumaTable{Name: "t", Columns: []AkumaColumn{},
			UniqueKeys: [][]string{{"b", "a"}}, Facts: &AkumaTableFacts{Ancestors: []string{}, OrdinaryChildren: &no, PartitionDescendants: []string{"app.p"}, PartitionDescendantsComplete: &yes, KeyGaps: []string{"column_grants"}}},
		// A member that the caller did not state is null, which the API refuses.
		`{"ancestors":null,"ordinaryChildren":null,"partitionDescendants":null,"partitionDescendantsComplete":null}`: AkumaTableFacts{},
	} {
		if raw, err := json.Marshal(value); err != nil || string(raw) != want {
			t.Errorf("sent %s, %v, want %s", raw, err, want)
		}
	}
	reply, err := akumaConfirmedDecodeBodyClient(t, 200, `{"status":"updated","sourceId":"s","tables":1,"policyWarnings":[{"code":"schema_evidence_not_persisted"}]}`).Akuma.
		SetSchema(context.Background(), &AkumaSchemaRequest{SourceID: "s", Dialect: "postgres", Tables: []AkumaTable{{Name: "app.t"}}})
	if err != nil || !reflect.DeepEqual(reply.PolicyWarnings, []AkumaTenantPolicyWarning{{Code: "schema_evidence_not_persisted"}}) {
		t.Errorf("upload = %+v, %v", reply, err)
	}
}
