package kaizen

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

type replayFixtureRequest struct {
	Name  string
	Valid bool
	Body  json.RawMessage
}

type replayFixtureReport struct {
	Name     string
	Cases    int
	Baseline bool
	Report   json.RawMessage
}

// replayFixture is written by the server's own reader and evaluator, and shared
// with the TypeScript and Python SDKs.
type replayFixture struct {
	SourceRequests, Bundles, SavedCases []replayFixtureRequest
	Engine                              json.RawMessage
	Reports                             []replayFixtureReport
	InvalidReports                      []reportingCase
}

func loadReplayFixture(t *testing.T) (f replayFixture) {
	t.Helper()
	raw, err := os.ReadFile("testdata/policy_replay_contract.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.SourceRequests[0].Name != "every member" || f.Bundles[0].Name != "every member" ||
		f.SavedCases[0].Name != "every member" || len(f.Reports) < 11 || len(f.InvalidReports) < 19 {
		t.Fatalf("fixture: %v", err)
	}
	return f
}

func (f replayFixture) report(t *testing.T, name string) json.RawMessage {
	t.Helper()
	for _, entry := range f.Reports {
		if entry.Name == name {
			return entry.Report
		}
	}
	t.Fatalf("no report %q", name)
	return nil
}

// edited returns the first report after an edit. Remove runs first.
func (f replayFixture) edited(t *testing.T, tc reportingCase) []byte {
	t.Helper()
	var root any
	if err := json.Unmarshal(f.Reports[0].Report, &root); err != nil {
		t.Fatal(err)
	}
	// change returns node with value at the end of keys, or without that member.
	var change func(node any, keys []string, value any, remove bool) any
	change = func(node any, keys []string, value any, remove bool) any {
		if len(keys) == 0 {
			return value
		}
		switch node := node.(type) {
		case map[string]any:
			if remove && len(keys) == 1 {
				delete(node, keys[0])
			} else {
				node[keys[0]] = change(node[keys[0]], keys[1:], value, remove)
			}
			return node
		case []any:
			i, err := strconv.Atoi(keys[0])
			if err != nil {
				t.Fatal(err)
			}
			if remove && len(keys) == 1 {
				return append(node[:i], node[i+1:]...)
			}
			node[i] = change(node[i], keys[1:], value, remove)
			return node
		}
		t.Fatalf("%s: nothing at %q", tc.Name, keys)
		return nil
	}
	for _, path := range tc.Remove {
		root = change(root, strings.Split(path[1:], "/"), nil, true)
	}
	for path, value := range tc.Set {
		root = change(root, strings.Split(path[1:], "/"), value, false)
	}
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// replayServer answers every request with one reply and keeps what was sent.
func replayServer(t *testing.T, status int, reply string) (*AkumaClient, *[]string) {
	t.Helper()
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+string(body))
		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "5")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(server.Close)
	return NewClient(&ClientConfig{APIKey: "test-key", BaseURL: server.URL}).Akuma, &sent
}

func pointer[T any](value T) *T { return &value }

func replayPolicy() *AkumaTenantPolicyInput {
	return &AkumaTenantPolicyInput{Mode: "column_scope", TenantColumn: pointer("tenant_id"), TenantValueType: pointer("text")}
}

func replayContract() *AkumaReportingContract {
	return &AkumaReportingContract{
		Version: 1,
		Tables: map[string]map[string]AkumaReportingContractTable{"public": {"invoices": {
			RequiredFilters: []string{"deleted_at IS NULL"},
			Columns: map[string]AkumaReportingContractColumn{
				"status":       {Enum: &AkumaColumnEnum{Type: "integer", Values: map[string]string{"1": "open", "2": "paid"}}},
				"amount_cents": {Unit: &AkumaReportingContractUnit{Unit: "minor", Scale: 2, CurrencyColumn: "currency"}},
			},
		}}},
		Measures: map[string]AkumaReportingContractMeasure{"total": {Table: "public.invoices", Expression: "SUM(amount_cents)", Unit: "amount_cents"}},
	}
}

func ownInvoices() AkumaPolicyTestCaseInput {
	return AkumaPolicyTestCaseInput{ID: "own-invoices", SQL: "SELECT i.id FROM public.invoices i WHERE i.tenant_id = 'org_test' LIMIT 5",
		Tenant: AkumaPolicyTestTenant{TenantValue: "org_test"}, Expect: AkumaPolicyTestExpectation{Outcome: "verified"}}
}

func liveReplay(cases int) *AkumaPolicyReplayRequest {
	items := make([]AkumaPolicyTestCaseInput, cases)
	for i := range items {
		items[i] = ownInvoices()
	}
	return &AkumaPolicyReplayRequest{Target: AkumaPolicyReplayRequestTarget{Kind: "live"}, Cases: AkumaPolicyReplayCases{Kind: "inline", Items: items}}
}

func (entry replayFixtureReport) request(t *testing.T) *AkumaPolicyReplayRequest {
	t.Helper()
	var report struct{ Detail string }
	if err := json.Unmarshal(entry.Report, &report); err != nil {
		t.Fatal(err)
	}
	req := liveReplay(entry.Cases)
	if entry.Cases == 0 { // only a suite can be empty
		req.Cases = AkumaPolicyReplayCases{Kind: "saved"}
	}
	req.Detail = report.Detail
	if entry.Baseline {
		req.Baseline = "live"
	}
	return req
}

func replayBundle() *AkumaPolicyReplayBundle {
	base := func(collation string) *AkumaColumnFacts {
		facts := &AkumaColumnFacts{NotNull: true, TypeKind: "base", Collation: collation}
		if collation != "" {
			facts.CollationDeterministic = pointer(true)
		}
		return facts
	}
	return &AkumaPolicyReplayBundle{
		Dialect: DialectPostgres,
		Schema: AkumaPolicyReplaySchema{KeyEvidence: 1, Tables: []AkumaTable{
			{
				Name: "public.invoices",
				Columns: []AkumaColumn{{Name: "id", Type: "bigint", Facts: base("")}, {Name: "tenant_id", Type: "text", Facts: base("C")},
					{Name: "deleted_at", Type: "timestamptz", Nullable: true}},
				PrimaryKey: []string{"id"}, UniqueKeys: [][]string{{"tenant_id", "id"}},
				ForeignKeys: []AkumaForeignKey{{Columns: []string{"tenant_id"}, RefTable: "public.tenants", RefColumns: []string{"id"}}},
				Facts: &AkumaTableFacts{Ancestors: []string{}, OrdinaryChildren: pointer(false), PartitionDescendants: []string{},
					PartitionDescendantsComplete: pointer(true)},
			},
			{
				Name: "public.tenants", Columns: []AkumaColumn{{Name: "id", Type: "text"}},
				Facts: &AkumaTableFacts{Ancestors: []string{"public.accounts"}, OrdinaryChildren: pointer(true), PartitionDescendants: []string{"public.tenants_eu"},
					PartitionDescendantsComplete: pointer(false), KeyGaps: []string{"column_grants"}},
			},
		}},
		Policy: replayPolicy(), ReportingContract: replayContract(), Cases: []AkumaPolicyTestCaseInput{ownInvoices()},
	}
}

// everyReplayMember is every member of a request, as a caller writes it.
func everyReplayMember() *AkumaPolicyReplayRequest {
	policy := replayPolicy()
	policy.AllowedTables = []string{"public.invoices", "public.notes", "public.rates"}
	policy.SharedReferenceTables = []string{"public.rates"}
	policy.TableScopes = &map[string]AkumaTableScope{"public.notes": {TenantColumn: "owner_id"}}
	tenant := AkumaPolicyTestTenant{TenantValue: "org_test"}
	return &AkumaPolicyReplayRequest{
		Target: AkumaPolicyReplayRequestTarget{Kind: "candidate", Policy: policy, ReportingContract: replayContract()},
		Cases: AkumaPolicyReplayCases{Kind: "inline", Items: []AkumaPolicyTestCaseInput{
			{
				ID: "paid-by-currency", Title: "Paid invoices by currency", Tenant: tenant,
				SQL: "SELECT i.currency, SUM(i.amount_cents) AS total FROM public.invoices i WHERE i.tenant_id = 'org_test' AND i.deleted_at IS NULL AND i.status = 2 GROUP BY i.currency LIMIT 100",
				Expect: AkumaPolicyTestExpectation{
					Outcome: "verified",
					TenantScope: &AkumaPolicyTestTenantScope{Mode: "column_ast", ScopedTables: pointer(1), SharedReferenceTables: pointer(0),
						RLSArmed: pointer(false), Checker: "sql_parser_pg"},
					Reporting: &AkumaPolicyTestReporting{Checker: "reporting_ast_pg", Rules: &AkumaPolicyTestReportingRules{
						RequiredFilters: pointer(1), EnumColumns: pointer(1), UnitColumns: pointer(1), Measures: &[]string{}}},
					ColumnMetadata: []AkumaPolicyTestColumn{{Name: "total", Table: "public.invoices", Column: "amount_cents", Aggregate: "sum",
						Unit: &AkumaPolicyTestAmount{Unit: "minor", Scale: pointer(2), CurrencyOutput: "currency"}}},
					RowBound: &AkumaPolicyTestRowBound{Cap: pointer(int64(1000)), SQLLimit: pointer(int64(100)), Source: "saved", Probe: pointer(false), ProbeRequested: pointer(false)},
					ScopeSummary: &AkumaPolicyTestScopeSummary{
						Detail: "full", Complete: pointer(true), Tenant: &AkumaPolicyTestSummaryTenant{State: "all_scoped", RLS: pointer(false)},
						Reads: &[]AkumaPolicyTestSummaryRead{{Table: "public.invoices", Role: "tenant_column", Instances: pointer(1)}},
						Filters: []AkumaPolicyTestSummaryFilter{{Kind: "enum", Polarity: "include", AppliesTo: "all_rows", Table: "public.invoices", Column: "status",
							Values: []AkumaPolicyTestSummaryLiteral{{Code: "2", Label: "paid"}}}},
						Grouping: &[]AkumaPolicyTestSummaryGroup{{Table: "public.invoices", Column: "currency"}},
						Units:    &[]AkumaPolicyTestSummaryUnit{{Position: pointer(2), Unit: "minor", Aggregate: "sum", CurrencyPosition: pointer(1)}},
						Limit: &AkumaPolicyTestSummaryLimit{Rows: pointer(int64(100)), SQLLimit: pointer(int64(100)), Source: "saved", Probe: pointer(false),
							Offset: pointer(int64(0))},
					},
				},
			},
			{
				ID: "every-other-member", Tenant: tenant, MaxRows: 5000, RowProbe: true, ExportMaxRows: 10000, Timezone: "America/Chicago",
				SQL: "SELECT i.id FROM public.invoices i WHERE i.tenant_id = 'org_test' AND i.deleted_at IS NULL LIMIT 5001",
				Expect: AkumaPolicyTestExpectation{
					Outcome:   "verified",
					Reporting: &AkumaPolicyTestReporting{Timezone: "America/Chicago", ContractHash: strings.Repeat("a", 64), Rules: &AkumaPolicyTestReportingRules{Measures: &[]string{"total"}}},
					ColumnMetadata: []AkumaPolicyTestColumn{{Index: pointer(0), Measure: "total", Enum: &AkumaPolicyTestEnum{Type: "integer", Values: map[string]string{"2": "paid"}},
						Unit: &AkumaPolicyTestAmount{CurrencyColumn: "currency", Currency: "USD"}}},
					RowBound: &AkumaPolicyTestRowBound{Offset: pointer(int64(10))},
					ScopeSummary: &AkumaPolicyTestScopeSummary{
						Timezone: "America/Chicago", Reads: &[]AkumaPolicyTestSummaryRead{},
						Grouping: &[]AkumaPolicyTestSummaryGroup{{TenantSchema: pointer(true), Bucket: "month", Calculated: pointer(true)}},
						Units:    &[]AkumaPolicyTestSummaryUnit{{Position: pointer(1), Currency: "USD"}},
						Filters: []AkumaPolicyTestSummaryFilter{
							{TenantSchema: pointer(true), Operator: "=", Values: []AkumaPolicyTestSummaryLiteral{{Type: "text", Literal: pointer("x"), Suppressed: pointer(false)}}},
							{Kind: "period", Period: &AkumaPolicyTestSummaryPeriod{Name: "last", Count: pointer(int64(3)), Unit: "month", AndLater: pointer(false)}},
							{Kind: "required", Test: "is_null", Expression: "status <> 3", ExcludesEmpty: pointer(false)},
						},
					},
				},
			},
			{ID: "no-tenant-filter", SQL: "SELECT i.id FROM public.invoices i LIMIT 5", Tenant: tenant,
				Expect: AkumaPolicyTestExpectation{Outcome: "abstained", Code: "tenant_scope_unproven", Reason: "missing_tenant_filter"}},
			{ID: "another-tenant", SQL: "SELECT i.id FROM public.invoices i WHERE i.tenant_id = 'org_other' LIMIT 5", Tenant: tenant,
				Expect: AkumaPolicyTestExpectation{Outcome: "not_verified"}},
		}},
		Baseline: "live", Detail: "full",
	}
}

func TestPolicyReplaySendsEveryMember(t *testing.T) {
	f := loadReplayFixture(t)
	check := func(sent []string, route string, want json.RawMessage) {
		t.Helper()
		if len(sent) != 1 || !strings.HasPrefix(sent[0], route+" ") {
			t.Fatalf("sent %q", sent)
		}
		body := strings.TrimPrefix(sent[0], route+" ")
		// An empty list of key gaps is the same as none, and this SDK leaves it out.
		want = []byte(strings.Replace(string(want), `,"keyGaps":[]`, "", 1))
		var got, wanted any
		if json.Unmarshal([]byte(body), &got) != nil || json.Unmarshal(want, &wanted) != nil || !reflect.DeepEqual(got, wanted) {
			t.Errorf("%s\ngot  %s\nwant %s", route, body, want)
		}
		if strings.Contains(body, `\u00`) {
			t.Errorf("%s: escaped for HTML: %s", route, body)
		}
	}
	client, sent := replayServer(t, http.StatusOK, string(f.report(t, "regressed, in full")))
	if _, err := client.ReplayPolicy(context.Background(), "source-1", everyReplayMember()); err != nil {
		t.Error(err)
	}
	check(*sent, "POST /v1/akuma/sources/source-1/policy-replay", f.SourceRequests[0].Body)

	client, sent = replayServer(t, http.StatusOK, string(f.report(t, "failed, in full")))
	bundle, digest := replayBundle(), strings.Repeat("a", 64)
	bundle.Pin, bundle.Detail = &AkumaPolicyReplayPin{SchemaDigest: digest, PolicyDigest: digest, ContractHash: digest}, "full"
	table := &bundle.Schema.Tables[0]
	table.Description, table.Columns[0].Description, table.Columns[0].Examples = "PRIVATE", "PRIVATE", []string{"PRIVATE"}
	if _, err := client.EvaluatePolicyReplay(context.Background(), bundle); err != nil {
		t.Error(err)
	}
	check(*sent, "POST /v1/akuma/policy-replay/evaluate", f.Bundles[0].Body)
	if table.Description != "PRIVATE" || table.Columns[0].Description != "PRIVATE" || len(table.Columns[0].Examples) != 1 {
		t.Errorf("the caller's schema changed: %+v", table)
	}
}

// replayTargets has each target with all of its own members.
func replayTargets() map[string]AkumaPolicyReplayRequestTarget {
	const draft = "11111111-1111-4111-8111-111111111111"
	return map[string]AkumaPolicyReplayRequestTarget{
		"live": {Kind: "live"}, "candidate": {Kind: "candidate", Policy: replayPolicy()}, "draft": {Kind: "draft", DraftID: draft, DraftVersion: 3},
		"revision": {Kind: "revision", PolicyRevision: 7}, "restore_preview": {Kind: "restore_preview", PolicyRevision: 7, ClearTableScopes: pointer(true)},
	}
}

func TestPolicyReplayStoredSelectors(t *testing.T) {
	f := loadReplayFixture(t)
	const draft = "11111111-1111-4111-8111-111111111111"
	without := func(target AkumaPolicyReplayRequestTarget, change func(*AkumaPolicyReplayRequestTarget)) AkumaPolicyReplayRequestTarget {
		change(&target)
		return target
	}
	targets := replayTargets()
	for want, target := range map[string]AkumaPolicyReplayRequestTarget{
		`{"kind":"live"}`: targets["live"],
		`{"kind":"draft","draftId":"` + draft + `","draftVersion":3}`:            targets["draft"],
		`{"kind":"draft","draftId":"` + draft + `"}`:                             without(targets["draft"], func(target *AkumaPolicyReplayRequestTarget) { target.DraftVersion = 0 }),
		`{"kind":"revision","policyRevision":7}`:                                 targets["revision"],
		`{"kind":"restore_preview","policyRevision":7,"clearTableScopes":true}`:  targets["restore_preview"],
		`{"kind":"restore_preview","policyRevision":7,"clearTableScopes":false}`: without(targets["restore_preview"], func(target *AkumaPolicyReplayRequestTarget) { target.ClearTableScopes = pointer(false) }),
		`{"kind":"restore_preview","policyRevision":7}`:                          without(targets["restore_preview"], func(target *AkumaPolicyReplayRequestTarget) { target.ClearTableScopes = nil }),
	} {
		client, sent := replayServer(t, http.StatusOK, string(f.report(t, "empty")))
		report, err := client.ReplayPolicy(context.Background(), "s", &AkumaPolicyReplayRequest{Target: target, Cases: AkumaPolicyReplayCases{Kind: "saved"}})
		if err != nil || report.Summary.State != "empty" || report.Cases == nil || len(report.Cases) != 0 {
			t.Errorf("%s: %+v, %v", want, report, err)
		}
		if got := `POST /v1/akuma/sources/s/policy-replay {"target":` + want + `,"cases":{"kind":"saved"}}`; !reflect.DeepEqual(*sent, []string{got}) {
			t.Errorf("sent %q, want %q", *sent, got)
		}
	}

	// Only the server knows how many checks are saved, so a report of any number is one.
	// It still has to list them, and none that ran is not a pass.
	saved := &AkumaPolicyReplayRequest{Target: targets["live"], Cases: AkumaPolicyReplayCases{Kind: "saved"}, Baseline: "live"}
	client, _ := replayServer(t, http.StatusOK, string(f.report(t, "passed with a baseline")))
	if report, err := client.ReplayPolicy(context.Background(), "s", saved); err != nil || len(report.Cases) == 0 {
		t.Errorf("%+v, %v", report, err)
	}
	saved.Baseline = ""
	empty := string(f.report(t, "empty"))
	for name, reply := range map[string]string{"no list": strings.Replace(empty, `"cases":`, `"checks":`, 1), "a null list": strings.Replace(empty, `"cases":[]`, `"cases":null`, 1),
		"an empty pass": strings.Replace(empty, `"state":"empty"`, `"state":"passed"`, 1), "another total": strings.Replace(empty, `"total":0`, `"total":1`, 1)} {
		if reply == empty {
			t.Fatal("no edit of", name)
		}
		client, _ := replayServer(t, http.StatusOK, reply)
		_, err := client.ReplayPolicy(context.Background(), "s", saved)
		requireKaizenCode(t, name, err, "INVALID_RESPONSE")
	}
	client, _ = replayServer(t, http.StatusConflict, `{"error":"damaged","code":"policy_test_case_unreadable","caseId":"c1"}`)
	var refused *KaizenError
	if _, err := client.ReplayPolicy(context.Background(), "s", saved); !errors.As(err, &refused) || refused.Status != http.StatusConflict || refused.Data["code"] != "policy_test_case_unreadable" || refused.Data["caseId"] != "c1" {
		t.Errorf("409: %+v", err)
	}
}

func TestPolicyReplayContractMember(t *testing.T) {
	f := loadReplayFixture(t)
	for name, tc := range map[string]struct {
		contract *AkumaReportingContract
		none     bool
		want     string
	}{
		"omitted": {want: ""}, "none": {none: true, want: "null"},
		"given": {contract: &AkumaReportingContract{Version: 1, Tables: map[string]map[string]AkumaReportingContractTable{}}, want: `{"version":1,"tables":{}}`},
	} {
		client, sent := replayServer(t, http.StatusOK, string(f.report(t, "failed, in full")))
		req := liveReplay(1)
		req.Detail = "full"
		req.Target = AkumaPolicyReplayRequestTarget{Kind: "candidate", Policy: replayPolicy(), ReportingContract: tc.contract, WithoutReportingContract: tc.none}
		if _, err := client.ReplayPolicy(context.Background(), "s", req); err != nil {
			t.Fatal(name, err)
		}
		var body struct{ Target map[string]json.RawMessage }
		if err := json.Unmarshal([]byte((*sent)[0][strings.Index((*sent)[0], "{"):]), &body); err != nil {
			t.Fatal(name, err)
		}
		if got, present := body.Target["reportingContract"]; string(got) != tc.want || present != (tc.want != "") {
			t.Errorf("%s: %q, %t", name, got, present)
		}
	}
}

func TestPolicyReplayReports(t *testing.T) {
	f := loadReplayFixture(t)
	parse := func(raw []byte, req *AkumaPolicyReplayRequest) (*AkumaPolicyReplayReport, error) {
		client, _ := replayServer(t, http.StatusOK, string(raw))
		return client.ReplayPolicy(context.Background(), "s", req)
	}
	for _, entry := range f.Reports {
		report, err := parse(entry.Report, entry.request(t))
		if err != nil {
			t.Errorf("%s: %v", entry.Name, err)
			continue
		}
		assertAkumaJSONRoundTrip(t, string(entry.Report), report)
	}
	for _, tc := range f.InvalidReports {
		_, err := parse(f.edited(t, tc), f.Reports[0].request(t))
		requireKaizenCode(t, tc.Name, err, "INVALID_RESPONSE")
	}
	for _, raw := range []string{"null", "[]", `"passed"`, "{}"} {
		_, err := parse([]byte(raw), f.Reports[0].request(t))
		requireKaizenCode(t, raw, err, "INVALID_RESPONSE")
	}
	// A null baseline is no baseline, and it is a member that nobody asked for.
	for _, asked := range []string{"", "live"} {
		req := f.Reports[0].request(t)
		req.Baseline = asked
		_, err := parse(f.edited(t, reportingCase{Set: map[string]any{"/baseline": nil}}), req)
		requireKaizenCode(t, "baseline: null, asked for "+asked, err, "INVALID_RESPONSE")
	}
	later := f.edited(t, reportingCase{Set: map[string]any{"/summary/state": "paused", "/cases/0/verdict": "skipped", "/cases/0/classification": "new", "/later": 1}})
	if report, err := parse(later, f.Reports[0].request(t)); err != nil || report.Summary.State != "paused" {
		t.Errorf("a later server: %+v, %v", report, err)
	}

	// A report of another request.
	for name, change := range map[string]func(*AkumaPolicyReplayRequest){
		"a baseline": func(req *AkumaPolicyReplayRequest) { req.Baseline = "live" },
		"all detail": func(req *AkumaPolicyReplayRequest) { req.Detail = "full" },
		"one check":  func(req *AkumaPolicyReplayRequest) { req.Cases.Items = req.Cases.Items[:1] },
	} {
		req := f.Reports[0].request(t)
		change(req)
		_, err := parse(f.Reports[0].Report, req)
		requireKaizenCode(t, name, err, "INVALID_RESPONSE")
	}
	client, _ := replayServer(t, http.StatusOK, string(f.report(t, "passed with a baseline")))
	bundle := replayBundle()
	bundle.Cases = append(bundle.Cases, ownInvoices())
	_, err := client.EvaluatePolicyReplay(context.Background(), bundle)
	requireKaizenCode(t, "a baseline without a source", err, "INVALID_RESPONSE")
}

func TestPolicyReplayRefusesRequest(t *testing.T) {
	client, sent := replayServer(t, http.StatusOK, "{}")
	for name, change := range map[string]func(*AkumaPolicyReplayRequest){
		"no target":              func(req *AkumaPolicyReplayRequest) { req.Target.Kind = "" },
		"another target":         func(req *AkumaPolicyReplayRequest) { req.Target.Kind = "history" },
		"a live policy":          func(req *AkumaPolicyReplayRequest) { req.Target.Policy = replayPolicy() },
		"a live contract":        func(req *AkumaPolicyReplayRequest) { req.Target.ReportingContract = replayContract() },
		"a live run without one": func(req *AkumaPolicyReplayRequest) { req.Target.WithoutReportingContract = true },
		"a candidate of nothing": func(req *AkumaPolicyReplayRequest) { req.Target.Kind = "candidate" },
		"a policy without a mode": func(req *AkumaPolicyReplayRequest) {
			req.Target.Kind, req.Target.Policy = "candidate", &AkumaTenantPolicyInput{}
		},
		"a contract and none": func(req *AkumaPolicyReplayRequest) {
			req.Target = AkumaPolicyReplayRequestTarget{Kind: "candidate", Policy: replayPolicy(), ReportingContract: replayContract(), WithoutReportingContract: true}
		},
		"saved cases that are sent": func(req *AkumaPolicyReplayRequest) { req.Cases.Kind = "saved" },
		"saved and an empty list": func(req *AkumaPolicyReplayRequest) {
			req.Cases = AkumaPolicyReplayCases{Kind: "saved", Items: []AkumaPolicyTestCaseInput{}}
		},
		"other cases":      func(req *AkumaPolicyReplayRequest) { req.Cases.Kind = "all" },
		"no case":          func(req *AkumaPolicyReplayRequest) { req.Cases.Items = nil },
		"too many cases":   func(req *AkumaPolicyReplayRequest) { req.Cases.Items = make([]AkumaPolicyTestCaseInput, 201) },
		"another baseline": func(req *AkumaPolicyReplayRequest) { req.Baseline = "none" },
		"another detail":   func(req *AkumaPolicyReplayRequest) { req.Detail = "everything" },
	} {
		req := liveReplay(1)
		change(req)
		_, err := client.ReplayPolicy(context.Background(), "s", req)
		requireKaizenCode(t, name, err, "INVALID_REQUEST")
	}
	// Every member that a kind does not use, and each that it needs.
	for kind, own := range map[string]string{"live": "", "candidate": "policy contract none", "draft": "draft version", "revision": "revision", "restore_preview": "revision clear"} {
		for member, set := range map[string]func(*AkumaPolicyReplayRequestTarget){
			"policy": func(target *AkumaPolicyReplayRequestTarget) { target.Policy = replayPolicy() }, "contract": func(target *AkumaPolicyReplayRequestTarget) { target.ReportingContract = replayContract() },
			"none": func(target *AkumaPolicyReplayRequestTarget) { target.WithoutReportingContract = true }, "draft": func(target *AkumaPolicyReplayRequestTarget) { target.DraftID = "d" },
			"version": func(target *AkumaPolicyReplayRequestTarget) { target.DraftVersion = 1 }, "revision": func(target *AkumaPolicyReplayRequestTarget) { target.PolicyRevision = 1 },
			"clear": func(target *AkumaPolicyReplayRequestTarget) { target.ClearTableScopes = pointer(false) },
		} {
			if strings.Contains(" "+own+" ", " "+member+" ") {
				continue
			}
			req := liveReplay(1)
			req.Target = replayTargets()[kind]
			set(&req.Target)
			_, err := client.ReplayPolicy(context.Background(), "s", req)
			requireKaizenCode(t, kind+" with "+member, err, "INVALID_REQUEST")
		}
		req := liveReplay(1)
		if req.Target = (AkumaPolicyReplayRequestTarget{Kind: kind}); own != "" {
			_, err := client.ReplayPolicy(context.Background(), "s", req)
			requireKaizenCode(t, kind+" alone", err, "INVALID_REQUEST")
		}
	}
	for name, target := range map[string]AkumaPolicyReplayRequestTarget{"a negative version": {Kind: "draft", DraftID: "d", DraftVersion: -1}, "a blank draft": {Kind: "draft", DraftID: " "},
		"a negative revision": {Kind: "revision", PolicyRevision: -1}} {
		req := liveReplay(1)
		req.Target = target
		_, err := client.ReplayPolicy(context.Background(), "s", req)
		requireKaizenCode(t, name, err, "INVALID_REQUEST")
	}
	for name, change := range map[string]func(*AkumaPolicyReplayBundle){
		"no dialect":     func(bundle *AkumaPolicyReplayBundle) { bundle.Dialect = "" },
		"no policy":      func(bundle *AkumaPolicyReplayBundle) { bundle.Policy = nil },
		"no mode":        func(bundle *AkumaPolicyReplayBundle) { bundle.Policy = &AkumaTenantPolicyInput{} },
		"no case":        func(bundle *AkumaPolicyReplayBundle) { bundle.Cases = nil },
		"too many cases": func(bundle *AkumaPolicyReplayBundle) { bundle.Cases = make([]AkumaPolicyTestCaseInput, 201) },
		"another detail": func(bundle *AkumaPolicyReplayBundle) { bundle.Detail = "everything" },
	} {
		bundle := replayBundle()
		change(bundle)
		_, err := client.EvaluatePolicyReplay(context.Background(), bundle)
		requireKaizenCode(t, name, err, "INVALID_REQUEST")
	}
	_, err := client.ReplayPolicy(context.Background(), "s", nil)
	requireKaizenCode(t, "no request", err, "INVALID_REQUEST")
	_, err = client.EvaluatePolicyReplay(context.Background(), nil)
	requireKaizenCode(t, "no bundle", err, "INVALID_REQUEST")
	for _, id := range []string{"", " ", ".", "..", "a/b", "a?b"} {
		_, err := client.ReplayPolicy(context.Background(), id, liveReplay(1))
		requireKaizenCode(t, strconv.Quote(id), err, "INVALID_REQUEST")
	}
	if len(*sent) != 0 {
		t.Errorf("sent %q", *sent)
	}
}

func TestPolicyReplayEngineReply(t *testing.T) {
	f := loadReplayFixture(t)
	client, sent := replayServer(t, http.StatusOK, string(f.Engine))
	engine, err := client.GetPolicyReplayEngine(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertAkumaJSONRoundTrip(t, string(f.Engine), engine)
	if !reflect.DeepEqual(*sent, []string{"GET /v1/akuma/policy-replay/engine "}) {
		t.Errorf("sent %q", *sent)
	}
	for _, reply := range []string{"null", "{}", `{"version":"","conformanceDigest":"` + engine.ConformanceDigest + `"}`, `{"version":"1","conformanceDigest":"b6b8"}`} {
		client, _ := replayServer(t, http.StatusOK, reply)
		_, err := client.GetPolicyReplayEngine(context.Background())
		requireKaizenCode(t, reply, err, "INVALID_RESPONSE")
	}
}

func TestPolicyReplayRefusals(t *testing.T) {
	client, _ := replayServer(t, http.StatusBadRequest, `{"error":"invalid","code":"policy_test_case_invalid","problems":[{"path":"/cases/items/0/sql","code":"invalid_value"}]}`)
	_, err := client.ReplayPolicy(context.Background(), "s", liveReplay(1))
	var refused *KaizenError
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest || refused.Data["code"] != "policy_test_case_invalid" ||
		!reflect.DeepEqual(refused.Data["problems"], []any{map[string]any{"path": "/cases/items/0/sql", "code": "invalid_value"}}) {
		t.Errorf("400: %+v", err)
	}
	client, _ = replayServer(t, http.StatusTooManyRequests, `{"error":"running","code":"replay_already_running"}`)
	_, err = client.EvaluatePolicyReplay(context.Background(), replayBundle())
	var limited *RateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter != 5 || limited.Data["code"] != "replay_already_running" {
		t.Errorf("429: %+v", err)
	}
	client, _ = replayServer(t, http.StatusServiceUnavailable, `{"error":"busy","code":"replay_overloaded"}`)
	if _, err = client.ReplayPolicy(context.Background(), "s", liveReplay(1)); !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable || refused.Data["code"] != "replay_overloaded" {
		t.Errorf("503: %+v", err)
	}
}

// A report is no reply of a verification: nothing runs with one.
func TestPolicyReplayReportIsNoReply(t *testing.T) {
	useZonedDriver(t, false)
	d := &zonedDB{}
	db := sql.OpenDB(d)
	defer db.Close()
	for _, entry := range loadReplayFixture(t).Reports {
		client, _ := replayServer(t, http.StatusOK, string(entry.Report))
		_, err := client.VerifyTenantSQL(context.Background(), &AkumaVerifyTenantSQLRequest{SQL: "SELECT 1", Dialect: DialectPostgres})
		requireKaizenCode(t, entry.Name, err, "INVALID_RESPONSE")
		var reply AkumaInteractiveQueryResponse
		if err := json.Unmarshal(entry.Report, &reply); err != nil {
			t.Fatal(entry.Name, err)
		}
		_, err = client.ExecuteVerified(context.Background(), db, &reply, ExecuteVerifiedOptions{TenantID: "org_test"})
		requireKaizenCode(t, entry.Name, err, "INVALID_REQUEST")
		_, err = client.ExecuteVerifiedResult(context.Background(), db, &reply, VerifiedRunOptions{TenantID: "org_test"})
		requireKaizenCode(t, entry.Name, err, "INVALID_REQUEST")
		_, err = FollowUpFrom(&reply, "And last month?")
		requireKaizenCode(t, entry.Name, err, "INVALID_REQUEST")
	}
	if len(d.calls) != 0 {
		t.Errorf("database calls %q", d.calls)
	}
}
