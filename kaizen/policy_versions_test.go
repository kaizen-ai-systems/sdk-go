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

const (
	digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	policyMembersJSON = `"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","rlsSessionSetting":null,"allowedTables":["app.ledger","app.orders"],"sharedReferenceTables":[],"tenantSchemaPrefix":null,"sharedReferenceSchemas":[]`
	savedMembersJSON  = `"sourceId":"s","policyRevision":14,` + policyMembersJSON + `,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z"`

	versionMembersJSON = `"policyRevision":12,"event":"restored","provenance":"trigger","recordedAt":"2026-01-01T00:00:00Z","restoredFromRevision":3,"policyDigest":"` + digestA + `","reportingContract":{"state":"recorded","revision":7,"hash":"` + digestB + `"},"live":true`
	versionJSON        = `{` + versionMembersJSON + `,"policy":{` + policyMembersJSON + `,"tableScopes":{"app.ledger":{"tenantColumn":"owner_id"}}}}`
	deletedVersionJSON = `{"policyRevision":11,"event":"deleted","provenance":"migration","recordedAt":"2026-01-01T00:00:00Z","restoredFromRevision":null,"policyDigest":null,"reportingContract":{"state":"not_applicable","revision":null,"hash":null},"live":false}`
	versionListJSON    = `{"versions":[{` + versionMembersJSON + `},` + deletedVersionJSON + `],"nextBefore":11}`
	diffJSON           = `{"from":"3","to":"draft","changes":[{"path":"/tenantColumn","op":"replace","from":"org_id","to":null},{"path":"/allowedTables","op":"add","to":"app.items"},{"path":"/tableScopes/app.ledger","op":"remove","from":{"tenantColumn":"owner_id"}}]}`
	restoredJSON       = `{` + savedMembersJSON + `,"restoredFromRevision":3,"tokensInvalidated":true,"contractKept":{"revision":7,"hash":"` + digestB + `"},"warnings":[{"code":"table_scopes_cleared"},{"code":"contract_rebind"}]}`
	activatedJSON      = `{` + savedMembersJSON + `,"tokensInvalidated":true,"reportingContract":null,"warnings":[]}`
	draftJSON          = `{"draftId":"d","draftVersion":2,"draftDigest":"` + digestA + `","basePolicyRevision":13,"baseContractRevision":null,"policy":{` + policyMembersJSON + `},"reportingContract":{"disposition":"replace","contract":{"version":1,"tables":{}},"contractHash":"` + digestB + `","warnings":[{"path":"/tables/app","code":"schema_evidence_missing"}]},"valid":false,"problems":[{"path":"/policy/tableScopes/app.ledger","code":"table_scope_type_mismatch","detail":"text"}],"warnings":[{"code":"table_scopes_cleared"}],"updatedAt":"2026-01-02T00:00:00Z"}`
	keptDraftJSON      = `{"draftId":"d","draftVersion":1,"draftDigest":"` + digestA + `","basePolicyRevision":null,"baseContractRevision":null,"policy":{"mode":"","tenantColumn":null,"tenantValueType":null,"rlsSessionSetting":null,"allowedTables":[],"sharedReferenceTables":[],"tenantSchemaPrefix":null,"sharedReferenceSchemas":[],"tableScopes":{}},"reportingContract":{"disposition":"keep","warnings":[]},"valid":false,"problems":[{"path":"/policy","code":"tenant_policy_fields_invalid"}],"warnings":[],"updatedAt":"2026-01-02T00:00:00Z"}`
)

// recordedAkumaClient answers each request with the next of the replies, a status
// and a body, and keeps what was sent.
func recordedAkumaClient(t *testing.T, sent *[]string, status int, replies ...string) *AkumaClient {
	t.Helper()
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid", APIKey: "kz_owner"})
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		*sent = append(*sent, strings.TrimSuffix(r.Method+" "+r.URL.RequestURI()+" "+string(body), " "))
		if len(*sent) > len(replies) {
			t.Errorf("request %d has no reply: %s", len(*sent), (*sent)[len(*sent)-1])
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.WriteHeader(status)
		fmt.Fprint(w, replies[len(*sent)-1])
	})
	return client.Akuma
}

// Each request has expectedRevision and tableScopes exactly when its caller
// supplied them.
func TestTenantPolicyPreconditionWire(t *testing.T) {
	ctx := context.Background()
	column, text := "org_id", "text"
	revision := func(n int64) *int64 { return &n }
	const start = `{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text","allowedTables":["app.ledger"]`
	for scopesWire, scopes := range map[string]*map[string]AkumaTableScope{
		"":                  nil,
		`,"tableScopes":{}`: {},
		`,"tableScopes":{"app.ledger":{"tenantColumn":"owner_id"}}`: {"app.ledger": {TenantColumn: "owner_id"}},
	} {
		policy := &AkumaTenantPolicyInput{Mode: "column_scope", TenantColumn: &column, TenantValueType: &text, AllowedTables: []string{"app.ledger"}, TableScopes: scopes}
		for _, test := range []struct {
			opts *TenantPolicyUpsertOptions
			wire string
		}{
			{nil, ""},
			{&TenantPolicyUpsertOptions{}, ""},
			{&TenantPolicyUpsertOptions{ExpectedRevision: revision(0)}, `,"expectedRevision":0`},
			{&TenantPolicyUpsertOptions{ExpectedRevision: revision(9007199254740993)}, `,"expectedRevision":9007199254740993`},
		} {
			var sent []string
			akuma := recordedAkumaClient(t, &sent, 200, tenantPolicyJSON, tenantPolicyJSON)
			stored, err := akuma.UpsertTenantPolicyWithOptions(ctx, "s%", policy, test.opts)
			if err != nil || stored.PolicyRevision != 2 {
				t.Errorf("%+v, %v", stored, err)
			}
			if _, err := akuma.UpsertTenantPolicy(ctx, "s%", policy); err != nil {
				t.Error(err)
			}
			const put = "PUT /v1/akuma/sources/s%25/tenant-policy " + start
			if want := []string{put + scopesWire + test.wire + "}", put + scopesWire + "}"}; !reflect.DeepEqual(sent, want) {
				t.Errorf("sent %q, want %q", sent, want)
			}
		}
	}
}

// A refused precondition is never sent again without it.
func TestTenantPolicyPreconditionIsNotDropped(t *testing.T) {
	ctx := context.Background()
	revision := int64(12)
	for status, body := range map[int]string{
		409: `{"error":"tenant policy or schema changed during the request; retry","code":"tenant_policy_conflict","currentRevision":13}`,
		400: `{"error":"invalid JSON body"}`,
		500: `{"error":"internal error"}`,
	} {
		var sent []string
		_, err := recordedAkumaClient(t, &sent, status, body).UpsertTenantPolicyWithOptions(ctx, "s", &AkumaTenantPolicyInput{Mode: "schema_per_tenant"}, &TenantPolicyUpsertOptions{ExpectedRevision: &revision})
		var refused *KaizenError
		if !errors.As(err, &refused) || refused.Status != status || status == 409 && (refused.Data["code"] != "tenant_policy_conflict" || refused.Data["currentRevision"] != float64(13)) {
			t.Errorf("%d: %#v", status, err)
		}
		if want := []string{`PUT /v1/akuma/sources/s/tenant-policy {"mode":"schema_per_tenant","expectedRevision":12}`}; !reflect.DeepEqual(sent, want) {
			t.Errorf("%d: sent %q, want %q", status, sent, want)
		}
	}
}

func TestPolicyVersionRequests(t *testing.T) {
	ctx := context.Background()
	limit, before, zero, two := 2, int64(12), int64(0), int64(2)
	hash, id, column := digestB, "d", "org_id"
	reviewed := &AkumaPolicyReview{PolicyDigest: digestA, ContractHash: &hash, SchemaDigest: digestB}
	const base = "/v1/akuma/sources/s%25/tenant-policy/"
	const reviewedWire = `,"reviewed":{"policyDigest":"` + digestA + `","contractHash":"` + digestB + `","schemaDigest":"` + digestB + `"}`
	for _, test := range []struct {
		want, reply string
		call        func(*AkumaClient) (any, error)
	}{
		{"GET " + base + "versions", versionListJSON, func(c *AkumaClient) (any, error) { return c.ListTenantPolicyVersions(ctx, "s%", nil) }},
		{"GET " + base + "versions?before=12&limit=2", versionListJSON, func(c *AkumaClient) (any, error) {
			return c.ListTenantPolicyVersions(ctx, "s%", &AkumaListTenantPolicyVersionsOptions{Limit: &limit, Before: &before})
		}},
		{"GET " + base + "versions/12", versionJSON, func(c *AkumaClient) (any, error) { return c.GetTenantPolicyVersion(ctx, "s%", 12) }},
		{"GET " + base + "versions/11", deletedVersionJSON, func(c *AkumaClient) (any, error) { return c.GetTenantPolicyVersion(ctx, "s%", 11) }},
		{"GET " + base + "versions/diff?from=3&to=draft", diffJSON, func(c *AkumaClient) (any, error) { return c.DiffTenantPolicyVersions(ctx, "s%", "3", "draft") }},
		{"POST " + base + `versions/3/restore {"expectedPolicyRevision":13,"expectedContractRevision":0}`, restoredJSON, func(c *AkumaClient) (any, error) {
			return c.RestoreTenantPolicyVersion(ctx, "s%", 3, &AkumaRestoreTenantPolicyRequest{ExpectedPolicyRevision: 13})
		}},
		{"POST " + base + `versions/3/restore {"expectedPolicyRevision":0,"expectedContractRevision":7,"clearTableScopes":true` + reviewedWire + `}`, restoredJSON, func(c *AkumaClient) (any, error) {
			return c.RestoreTenantPolicyVersion(ctx, "s%", 3, &AkumaRestoreTenantPolicyRequest{ExpectedContractRevision: 7, ClearTableScopes: true, Reviewed: reviewed})
		}},
		{"GET " + base + "draft", draftJSON, func(c *AkumaClient) (any, error) { return c.GetTenantPolicyDraft(ctx, "s%") }},
		{"PUT " + base + `draft {"policy":{"mode":"column_scope"}}`, keptDraftJSON, func(c *AkumaClient) (any, error) {
			return c.SetTenantPolicyDraft(ctx, "s%", &AkumaTenantPolicyDraftInput{Policy: AkumaTenantPolicyInput{Mode: "column_scope"}})
		}},
		// Scopes without a table that could have them: the API stores the draft and
		// says what is wrong with it.
		{"PUT " + base + `draft {"policy":{"mode":"schema_per_tenant","tenantColumn":"org_id","tableScopes":{}},"reportingContract":{"disposition":"remove"},"expectedDraftVersion":0}`, keptDraftJSON, func(c *AkumaClient) (any, error) {
			return c.SetTenantPolicyDraft(ctx, "s%", &AkumaTenantPolicyDraftInput{Policy: AkumaTenantPolicyInput{Mode: "schema_per_tenant", TenantColumn: &column, TableScopes: &map[string]AkumaTableScope{}},
				ReportingContract: &AkumaDraftReportingContractInput{Disposition: "remove"}, ExpectedDraftVersion: &zero})
		}},
		{"PUT " + base + `draft {"policy":{"mode":""},"reportingContract":{"disposition":"replace","contract":{"version":1,"tables":{}}},"expectedDraftId":"d","expectedDraftVersion":2}`, draftJSON, func(c *AkumaClient) (any, error) {
			return c.SetTenantPolicyDraft(ctx, "s%", &AkumaTenantPolicyDraftInput{ReportingContract: &AkumaDraftReportingContractInput{Disposition: "replace",
				Contract: &AkumaReportingContract{Version: 1, Tables: map[string]map[string]AkumaReportingContractTable{}}}, ExpectedDraftID: &id, ExpectedDraftVersion: &two})
		}},
		{"POST " + base + `draft/activate {"draftId":"d","draftDigest":"` + digestA + `","expectedPolicyRevision":13,"expectedContractRevision":0}`, activatedJSON, func(c *AkumaClient) (any, error) {
			return c.ActivateTenantPolicyDraft(ctx, "s%", &AkumaActivateTenantPolicyDraftRequest{DraftID: "d", DraftDigest: digestA, ExpectedPolicyRevision: 13})
		}},
		{"POST " + base + `draft/activate {"draftId":"d","draftDigest":"` + digestA + `","expectedPolicyRevision":0,"expectedContractRevision":7,"reviewed":{"policyDigest":"` + digestA + `","contractHash":null,"schemaDigest":"` + digestB + `"}}`, activatedJSON, func(c *AkumaClient) (any, error) {
			return c.ActivateTenantPolicyDraft(ctx, "s%", &AkumaActivateTenantPolicyDraftRequest{DraftID: "d", DraftDigest: digestA, ExpectedContractRevision: 7,
				Reviewed: &AkumaPolicyReview{PolicyDigest: digestA, SchemaDigest: digestB}})
		}},
	} {
		var sent []string
		reply, err := test.call(recordedAkumaClient(t, &sent, 200, test.reply))
		if err != nil {
			t.Errorf("%s: %v", test.want, err)
			continue
		}
		if !reflect.DeepEqual(sent, []string{test.want}) {
			t.Errorf("sent %q, want %q", sent, test.want)
		}
		// Every member of the answer is still there. A policy input leaves out what is
		// not set.
		raw, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := withoutUnsetMembers(t, string(raw)), withoutUnsetMembers(t, test.reply); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: read %s, want %s", test.want, raw, test.reply)
		}
	}

	var sent []string
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid"})
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Method+" "+r.URL.RequestURI())
		w.WriteHeader(http.StatusNoContent)
	})
	if err := client.Akuma.DeleteTenantPolicyDraft(ctx, "s%"); err != nil || !reflect.DeepEqual(sent, []string{"DELETE " + base + "draft"}) {
		t.Errorf("sent %q, %v", sent, err)
	}
}

// withoutUnsetMembers reads JSON and drops the unset members of its "policy".
func withoutUnsetMembers(t *testing.T, raw string) (value map[string]any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	if policy, ok := value["policy"].(map[string]any); ok {
		for name, member := range policy {
			if list, isList := member.([]any); member == nil || isList && len(list) == 0 {
				delete(policy, name)
			}
		}
	}
	return value
}

func TestPolicyVersionResponses(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(*AkumaClient) (any, error){
		versionListJSON:    func(c *AkumaClient) (any, error) { return c.ListTenantPolicyVersions(ctx, "s", nil) },
		versionJSON:        func(c *AkumaClient) (any, error) { return c.GetTenantPolicyVersion(ctx, "s", 12) },
		deletedVersionJSON: func(c *AkumaClient) (any, error) { return c.GetTenantPolicyVersion(ctx, "s", 11) },
		diffJSON:           func(c *AkumaClient) (any, error) { return c.DiffTenantPolicyVersions(ctx, "s", "3", "draft") },
		restoredJSON: func(c *AkumaClient) (any, error) {
			return c.RestoreTenantPolicyVersion(ctx, "s", 3, &AkumaRestoreTenantPolicyRequest{})
		},
		draftJSON:     func(c *AkumaClient) (any, error) { return c.GetTenantPolicyDraft(ctx, "s") },
		keptDraftJSON: func(c *AkumaClient) (any, error) { return c.GetTenantPolicyDraft(ctx, "s") },
		activatedJSON: func(c *AkumaClient) (any, error) {
			return c.ActivateTenantPolicyDraft(ctx, "s", &AkumaActivateTenantPolicyDraftRequest{DraftID: "d", DraftDigest: digestA})
		},
	}
	for body, edits := range map[string][][2]string{
		versionListJSON: {{`"versions":[`, `"other":[`}, {`"nextBefore":11`, `"nextBefore":0`}, {`"nextBefore":11`, `"nextBefore":null`}, {`"nextBefore":11`, `"nextBefore":"11"`},
			{`"policyRevision":11`, `"policyRevision":0`}, {`"live":false`, `"live":null`}, {`"live":false`, `"other":1`}, {`"provenance":"migration"`, `"provenance":""`}, {deletedVersionJSON, `null`},
			{`"restoredFromRevision":null,`, ``}, {`"policyDigest":null,`, ``}, {`"revision":null,`, ``}, {`"state":"not_applicable"`, `"state":" "`}, {`"policyDigest":"` + digestA, `"policyDigest":"A` + digestA[1:]}},
		versionJSON: {{`"policyRevision":12`, `"policyRevision":13`}, {`,"policy":{`, `,"other":{`}, {`"event":"restored"`, `"event":"deleted"`}, {`"mode":"column_scope"`, `"mode":"later"`},
			{`{"tenantColumn":"owner_id"}`, `{}`}, {`"allowedTables":["app.ledger","app.orders"]`, `"allowedTables":null`}, {`"policyDigest":"` + digestA + `"`, `"policyDigest":null`}},
		deletedVersionJSON: {{`"live":false`, `"live":false,"policy":{` + policyMembersJSON + `}`}},
		diffJSON: {{`"from":"3"`, `"from":"4"`}, {`"to":"draft"`, `"to":"live"`}, {`"changes":[`, `"other":[`}, {`"op":"replace"`, `"op":"move"`}, {`"op":"add"`, `"op":"remove"`}, {`,"to":null`, ``},
			{`"path":"/tenantColumn",`, ``}},
		restoredJSON: {{`"restoredFromRevision":3`, `"restoredFromRevision":4`}, {`"tokensInvalidated":true`, `"tokensInvalidated":false`}, {`"tokensInvalidated":true,`, ``}, {`"contractKept"`, `"other"`},
			{`"revision":7`, `"revision":0`}, {`"hash":"` + digestB + `"`, `"hash":"b"`}, {`{"code":"contract_rebind"}`, `{"code":""}`}, {`"warnings"`, `"other"`}, {`"policyRevision":14`, `"policyRevision":0`}},
		draftJSON: {{`"draftId":"d"`, `"draftId":""`}, {`"draftVersion":2`, `"draftVersion":0`}, {`"draftDigest":"` + digestA, `"draftDigest":"`}, {`"basePolicyRevision":13,`, ``}, {`"baseContractRevision":null,`, ``},
			{`"mode":"column_scope",`, ``}, {`"disposition":"replace"`, `"disposition":"keep"`}, {`"disposition":"replace"`, `"disposition":"later"`}, {`"contract":{"version":1,"tables":{}},`, ``}, {`"contractHash":"` + digestB + `",`, ``},
			{`"version":1`, `"version":2`}, {`"valid":false`, `"valid":null`}, {`"problems":[`, `"other":[`}, {`"code":"table_scope_type_mismatch"`, `"code":""`}, {`"detail":"text"`, `"detail":null`}, {`"warnings":[{"code":"table_scopes_cleared"}]`, `"warnings":null`},
			{`"allowedTables":["app.ledger","app.orders"]`, `"allowedTables":null`}, {`"updatedAt":"2026-01-02T00:00:00Z"`, `"updatedAt":""`}},
		keptDraftJSON: {{`"tableScopes":{}`, `"tableScopes":null`}, {`"tableScopes":{}`, `"tableScopes":{"app.t":{}}`}},
		activatedJSON: {{`"reportingContract":null,`, ``}, {`"reportingContract":null`, `"reportingContract":[]`}, {`"tokensInvalidated":true`, `"tokensInvalidated":false`}, {`"warnings":[]`, `"warnings":null`}},
	} {
		if _, err := calls[body](akumaConfirmedDecodeBodyClient(t, 200, body).Akuma); err != nil {
			t.Fatal(err)
		}
		for _, edit := range edits {
			if !strings.Contains(body, edit[0]) {
				t.Fatalf("no %s in %s", edit[0], body)
			}
			_, err := calls[body](akumaConfirmedDecodeBodyClient(t, 200, strings.Replace(body, edit[0], edit[1], 1)).Akuma)
			requireKaizenCode(t, edit[0]+" as "+edit[1], err, "INVALID_RESPONSE")
		}
	}

	// The difference between no tableScopes and {} is there to read.
	open, err := akumaConfirmedDecodeBodyClient(t, 200, draftJSON).Akuma.GetTenantPolicyDraft(ctx, "s")
	if err != nil || open.Policy.TableScopes != nil || open.Valid || open.Problems[0].Detail != "text" || *open.BasePolicyRevision != 13 || open.BaseContractRevision != nil {
		t.Errorf("draft = %+v, %v", open, err)
	}
	cleared, err := akumaConfirmedDecodeBodyClient(t, 200, keptDraftJSON).Akuma.GetTenantPolicyDraft(ctx, "s")
	if err != nil || cleared.Policy.TableScopes == nil || len(*cleared.Policy.TableScopes) != 0 || cleared.ReportingContract.Contract != nil {
		t.Errorf("draft = %+v, %v", cleared, err)
	}
	// The shape of the scopes is checked whether or not the draft is valid.
	for _, valid := range []string{`"valid":false`, `"valid":true`} {
		read := func(scope string) (*AkumaTenantPolicyDraft, error) {
			body := strings.NewReplacer(`"tableScopes":{}`, `"tableScopes":{"app.items":`+scope+`}`, `"valid":false`, valid).Replace(keptDraftJSON)
			return akumaConfirmedDecodeBodyClient(t, 200, body).Akuma.GetTenantPolicyDraft(ctx, "s")
		}
		draft, err := read(`{"via":{"column":"invoice_id","parent":"app.invoices","parentKey":"id"}}`)
		if want := (AkumaViaScope{Column: "invoice_id", Parent: "app.invoices", ParentKey: "id"}); err != nil || *(*draft.Policy.TableScopes)["app.items"].Via != want {
			t.Errorf("%s: a sound via = %+v, %v", valid, draft, err)
		}
		if draft, err := read(`{"tenantColumn":"owner_id"}`); err != nil || (*draft.Policy.TableScopes)["app.items"].TenantColumn != "owner_id" {
			t.Errorf("%s: a sound column = %+v, %v", valid, draft, err)
		}
		for _, scope := range []string{`{"via":{"column":"invoice_id"}}`, `{"via":{"column":"invoice_id","parent":"app.invoices"}}`, `{"via":{"column":"invoice_id","parentKey":"id"}}`, `{"via":{"parent":"app.invoices","parentKey":"id"}}`,
			`{"via":{"column":null,"parent":"app.invoices","parentKey":"id"}}`, `{"via":{"column":"invoice_id","parent":null,"parentKey":"id"}}`, `{"via":{"column":"invoice_id","parent":"app.invoices","parentKey":null}}`,
			`{"via":{"column":"invoice_id","parent":"","parentKey":"id"}}`, `{"via":{}}`, `{"via":null}`, `{"tenantColumn":null}`, `{"tenantColumn":""}`, `{"tenantColumn":"owner_id","via":null}`, `null`} {
			_, err := read(scope)
			requireKaizenCode(t, valid+" with "+scope, err, "INVALID_RESPONSE")
		}
	}
	// An event, a state and members of a later server.
	later := strings.NewReplacer(`"event":"restored"`, `"event":"imported","later":null`, `"state":"recorded"`, `"state":"later","more":1`).Replace(versionJSON)
	if version, err := akumaConfirmedDecodeBodyClient(t, 200, later).Akuma.GetTenantPolicyVersion(ctx, "s", 12); err != nil || version.Event != "imported" || version.ReportingContract.State != "later" {
		t.Errorf("version = %+v, %v", version, err)
	}
	// A refusal keeps its body.
	for status, body := range map[int]string{404: `{"error":"not found"}`, 409: `{"error":"x","code":"policy_review_stale"}`, 503: `{"error":"x","code":"policy_history_unavailable"}`} {
		for _, call := range calls {
			_, err := call(akumaConfirmedDecodeBodyClient(t, status, body).Akuma)
			var refused *KaizenError
			if !errors.As(err, &refused) || refused.Status != status || refused.Code != "" || refused.Data["error"] == nil {
				t.Errorf("%d: %#v", status, err)
			}
		}
	}
	err = akumaConfirmedDecodeBodyClient(t, 200, `{}`).Akuma.DeleteTenantPolicyDraft(ctx, "s")
	requireKaizenCode(t, "a delete with a body", err, "INVALID_RESPONSE")
}

func TestPolicyVersionInvalidRequests(t *testing.T) {
	ctx := context.Background()
	client := NewClient(&ClientConfig{BaseURL: "https://example.invalid"})
	client.http.httpClient.Transport = sampleSourceTransport(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request: %s", r.URL) })
	akuma := client.Akuma
	negative, blank, none, over, zero := int64(-1), " ", 0, 101, int64(0)
	var unset map[string]AkumaTableScope
	contract := &AkumaReportingContract{Version: 1, Tables: map[string]map[string]AkumaReportingContractTable{}}
	short := "abc"
	refuse := func(name string, err error) { t.Helper(); requireKaizenCode(t, name, err, "INVALID_REQUEST") }

	_, err := akuma.UpsertTenantPolicyWithOptions(ctx, "s", &AkumaTenantPolicyInput{Mode: "schema_per_tenant"}, &TenantPolicyUpsertOptions{ExpectedRevision: &negative})
	refuse("a negative revision", err)
	_, err = akuma.UpsertTenantPolicyWithOptions(ctx, "s", nil, nil)
	refuse("no policy", err)
	for _, opts := range []AkumaListTenantPolicyVersionsOptions{{Limit: &none}, {Limit: &over}, {Before: &zero}, {Before: &negative}} {
		_, err = akuma.ListTenantPolicyVersions(ctx, "s", &opts)
		refuse("page", err)
	}
	for _, revision := range []int64{0, -1} {
		_, err = akuma.GetTenantPolicyVersion(ctx, "s", revision)
		refuse("revision", err)
		_, err = akuma.RestoreTenantPolicyVersion(ctx, "s", revision, &AkumaRestoreTenantPolicyRequest{})
		refuse("revision", err)
	}
	for _, side := range []string{"", "0", "-1", "01", "+1", "1.0", "Live", "9223372036854775808"} {
		_, err = akuma.DiffTenantPolicyVersions(ctx, "s", side, "live")
		refuse(side, err)
		_, err = akuma.DiffTenantPolicyVersions(ctx, "s", "draft", side)
		refuse(side, err)
	}
	for _, req := range []*AkumaRestoreTenantPolicyRequest{nil, {ExpectedPolicyRevision: -1}, {ExpectedContractRevision: -1}, {Reviewed: &AkumaPolicyReview{}},
		{Reviewed: &AkumaPolicyReview{PolicyDigest: digestA}}, {Reviewed: &AkumaPolicyReview{PolicyDigest: digestA, SchemaDigest: digestA, ContractHash: &short}}} {
		_, err = akuma.RestoreTenantPolicyVersion(ctx, "s", 1, req)
		refuse("restore", err)
	}
	for name, draft := range map[string]*AkumaTenantPolicyDraftInput{"no draft": nil, "a nil map": {Policy: AkumaTenantPolicyInput{TableScopes: &unset}}, "a blank id": {ExpectedDraftID: &blank}, "a negative version": {ExpectedDraftVersion: &negative},
		"no disposition": {ReportingContract: &AkumaDraftReportingContractInput{}}, "no contract": {ReportingContract: &AkumaDraftReportingContractInput{Disposition: "replace"}},
		"keep and a contract": {ReportingContract: &AkumaDraftReportingContractInput{Disposition: "keep", Contract: contract}}, "remove and a contract": {ReportingContract: &AkumaDraftReportingContractInput{Disposition: "remove", Contract: contract}}} {
		_, err = akuma.SetTenantPolicyDraft(ctx, "s", draft)
		refuse(name, err)
	}
	for _, req := range []*AkumaActivateTenantPolicyDraftRequest{nil, {DraftDigest: digestA}, {DraftID: "d"}, {DraftID: "d", DraftDigest: digestA, ExpectedPolicyRevision: -1}, {DraftID: "d", DraftDigest: digestA, ExpectedContractRevision: -1},
		{DraftID: "d", DraftDigest: digestA, Reviewed: &AkumaPolicyReview{}}} {
		_, err = akuma.ActivateTenantPolicyDraft(ctx, "s", req)
		refuse("activate", err)
	}
	_, err = akuma.ListTenantPolicyVersions(ctx, "s/1", nil)
	refuse("source", err)
	_, err = akuma.GetTenantPolicyVersion(ctx, "s/1", 1)
	refuse("source", err)
	_, err = akuma.DiffTenantPolicyVersions(ctx, "s/1", "1", "live")
	refuse("source", err)
	_, err = akuma.GetTenantPolicyDraft(ctx, "s/1")
	refuse("source", err)
	_, err = akuma.SetTenantPolicyDraft(ctx, "s/1", &AkumaTenantPolicyDraftInput{})
	refuse("source", err)
	_, err = akuma.ActivateTenantPolicyDraft(ctx, "s/1", &AkumaActivateTenantPolicyDraftRequest{DraftID: "d", DraftDigest: digestA})
	refuse("source", err)
	refuse("source", akuma.DeleteTenantPolicyDraft(ctx, "s/1"))
}
