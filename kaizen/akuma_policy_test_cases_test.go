package kaizen

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// everySavedMember is the "every member" check of the fixture, as a caller writes it.
func everySavedMember() *AkumaSavedPolicyTestCaseInput {
	return &AkumaSavedPolicyTestCaseInput{
		CaseKey: "paid-by-currency", Title: "Paid invoices by currency", Origin: "simulator", SQL: "SELECT i.id FROM public.invoices i WHERE i.tenant_id = 'org_test' LIMIT 100",
		Tenant: AkumaPolicyTestTenant{TenantValue: "org_test"}, TestDataAttested: true, MaxRows: 5000, RowProbe: true, ExportMaxRows: 10000, Timezone: "America/Chicago",
		Expect: AkumaPolicyTestExpectation{Outcome: "verified"}, Enabled: pointer(false),
	}
}

// savedReply is a check as a server answers a request to save it.
func savedReply(t *testing.T, input json.RawMessage, change map[string]any) string {
	t.Helper()
	members := map[string]any{"title": "", "rowProbe": false, "enabled": true, "capturedPolicyRevision": nil, "capturedEngine": nil}
	if err := json.Unmarshal(input, &members); err != nil {
		t.Fatal(err)
	}
	members["id"], members["createdAt"], members["updatedAt"] = "c1", "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"
	for name, value := range change {
		if members[name] = value; value == "absent" {
			delete(members, name)
		}
	}
	raw, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSavedPolicyTestCases(t *testing.T) {
	ctx, f := context.Background(), loadReplayFixture(t)
	every := f.SavedCases[0].Body
	reply := savedReply(t, every, map[string]any{"capturedPolicyRevision": 7, "capturedEngine": "1"})
	var sent []string
	akuma := recordedAkumaClient(t, &sent, http.StatusOK, reply, reply, reply, `{"cases":[`+reply+`]}`, `{"cases":[]}`)

	input := everySavedMember()
	if err := json.Unmarshal(every, input); err != nil { // the fixture's own values, by this SDK's names
		t.Fatal(err)
	}
	saved, err := akuma.SavePolicyTestCase(ctx, "s%", input)
	if err != nil {
		t.Fatal(err)
	}
	assertAkumaJSONRoundTrip(t, reply, saved)
	if saved.CapturedPolicyRevision == nil || *saved.CapturedPolicyRevision != 7 || saved.ID != "c1" {
		t.Errorf("%+v", saved)
	}
	if _, err := akuma.UpdatePolicyTestCase(ctx, "s%", "c%1", input); err != nil {
		t.Error(err)
	}
	if got, err := akuma.GetPolicyTestCase(ctx, "s%", "c%1"); err != nil || !reflect.DeepEqual(got, saved) {
		t.Errorf("%+v, %v", got, err)
	}
	if list, err := akuma.ListPolicyTestCases(ctx, "s%"); err != nil || len(list) != 1 || !reflect.DeepEqual(&list[0], saved) {
		t.Errorf("%+v, %v", list, err)
	}
	if list, err := akuma.ListPolicyTestCases(ctx, "s%"); err != nil || list == nil || len(list) != 0 {
		t.Errorf("%+v, %v", list, err)
	}
	const base = "/v1/akuma/sources/s%25/policy-test-cases"
	if len(sent) != 5 || !strings.HasPrefix(sent[0], "POST "+base+" {") || !strings.HasPrefix(sent[1], "PUT "+base+"/c%251 {") ||
		!reflect.DeepEqual(sent[2:], []string{"GET " + base + "/c%251", "GET " + base, "GET " + base}) {
		t.Fatalf("sent %q", sent)
	}
	for _, request := range sent[:2] {
		var got, want any
		body := request[strings.Index(request, "{"):]
		if json.Unmarshal([]byte(body), &got) != nil || json.Unmarshal(every, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("sent %s, want %s", body, every)
		}
	}

	// What is not set is not sent, but the attestation always is.
	sent = nil
	plain := &AkumaSavedPolicyTestCaseInput{CaseKey: "own", Origin: "manual", SQL: "SELECT 1 LIMIT 1", Tenant: AkumaPolicyTestTenant{TenantSchema: "org_42"}, TestDataAttested: true, Expect: AkumaPolicyTestExpectation{Outcome: "not_verified"}}
	const plainWire = `"origin":"manual","sql":"SELECT 1 LIMIT 1","tenant":{"tenantSchema":"org_42"},"testDataAttested":true,"expect":{"outcome":"not_verified"}}`
	akuma = recordedAkumaClient(t, &sent, http.StatusOK, savedReply(t, []byte(`{"caseKey":"own",`+plainWire), nil), savedReply(t, []byte(`{"caseKey":"own",`+plainWire), nil))
	if saved, err := akuma.SavePolicyTestCase(ctx, "s", plain); err != nil || !saved.Enabled || saved.CapturedPolicyRevision != nil || saved.CapturedEngine != nil {
		t.Errorf("%+v, %v", saved, err)
	}
	plain.CaseKey = ""
	if _, err := akuma.UpdatePolicyTestCase(ctx, "s", "c1", plain); err != nil {
		t.Error(err)
	}
	if want := []string{`POST /v1/akuma/sources/s/policy-test-cases {"caseKey":"own",` + plainWire, `PUT /v1/akuma/sources/s/policy-test-cases/c1 {` + plainWire}; !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %q, want %q", sent, want)
	}

	sent = nil
	akuma = recordedAkumaClient(t, &sent, http.StatusNoContent, "", "")
	if err := errors.Join(akuma.DeletePolicyTestCase(ctx, "s", "c1"), akuma.DeleteAllPolicyTestCases(ctx, "s")); err != nil {
		t.Error(err)
	}
	if want := []string{"DELETE /v1/akuma/sources/s/policy-test-cases/c1", "DELETE /v1/akuma/sources/s/policy-test-cases?confirm=all"}; !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %q, want %q", sent, want)
	}
}

func TestSavedPolicyTestCasesRefuse(t *testing.T) {
	ctx, f := context.Background(), loadReplayFixture(t)
	var sent []string
	akuma := recordedAkumaClient(t, &sent, http.StatusOK)
	refuse := func(name string, err error) { t.Helper(); requireKaizenCode(t, name, err, "INVALID_REQUEST") }
	for name, change := range map[string]func(*AkumaSavedPolicyTestCaseInput){
		"nobody attested it": func(c *AkumaSavedPolicyTestCaseInput) { c.TestDataAttested = false }, "no origin": func(c *AkumaSavedPolicyTestCaseInput) { c.Origin = "" }, "no SQL": func(c *AkumaSavedPolicyTestCaseInput) { c.SQL = " " },
		"no tenant": func(c *AkumaSavedPolicyTestCaseInput) { c.Tenant = AkumaPolicyTestTenant{} }, "two tenants": func(c *AkumaSavedPolicyTestCaseInput) { c.Tenant.TenantSchema = "b" }, "no expectation": func(c *AkumaSavedPolicyTestCaseInput) { c.Expect.Outcome = "" },
	} {
		input := everySavedMember()
		change(input)
		_, err := akuma.SavePolicyTestCase(ctx, "s", input)
		refuse(name, err)
		_, err = akuma.UpdatePolicyTestCase(ctx, "s", "c1", input)
		refuse(name, err)
	}
	unnamed := everySavedMember()
	unnamed.CaseKey = ""
	_, err := akuma.SavePolicyTestCase(ctx, "s", unnamed)
	refuse("a new check without a key", err)
	_, err = akuma.SavePolicyTestCase(ctx, "s", nil)
	refuse("nothing", err)
	_, err = akuma.UpdatePolicyTestCase(ctx, "s", "c1", nil)
	refuse("nothing", err)
	for _, id := range []string{"", " ", ".", "..", "a/b", "a?b", "a#b"} {
		_, err := akuma.GetPolicyTestCase(ctx, "s", id)
		refuse("case "+id, err)
		_, err = akuma.UpdatePolicyTestCase(ctx, "s", id, everySavedMember())
		refuse("case "+id, err)
		// An empty id must not become the route that deletes them all.
		refuse("case "+id, akuma.DeletePolicyTestCase(ctx, "s", id))
		_, err = akuma.ListPolicyTestCases(ctx, id)
		refuse("source "+id, err)
		_, err = akuma.SavePolicyTestCase(ctx, id, everySavedMember())
		refuse("source "+id, err)
		_, err = akuma.GetPolicyTestCase(ctx, id, "c1")
		refuse("source "+id, err)
		_, err = akuma.UpdatePolicyTestCase(ctx, id, "c1", everySavedMember())
		refuse("source "+id, err)
		refuse("source "+id, akuma.DeletePolicyTestCase(ctx, id, "c1"))
		refuse("source "+id, akuma.DeleteAllPolicyTestCases(ctx, id))
	}
	if len(sent) != 0 {
		t.Errorf("sent %q", sent)
	}

	every := f.SavedCases[0].Body
	replies := map[string]string{"null": "null", "a list": "[]", "nothing": "{}"}
	for _, name := range []string{"id", "caseKey", "title", "origin", "sql", "tenant", "testDataAttested", "rowProbe", "expect", "enabled", "capturedPolicyRevision", "capturedEngine", "createdAt", "updatedAt"} {
		replies["no "+name] = savedReply(t, every, map[string]any{name: "absent"})
	}
	for name, change := range map[string]map[string]any{"not attested": {"testDataAttested": false}, "two tenants": {"tenant": map[string]string{"tenantValue": "a", "tenantSchema": "b"}}, "a null title": {"title": nil}, "a key in another case": {"CaseKey": "x"},
		"enabled as text": {"enabled": "true"}} {
		replies[name] = savedReply(t, every, change)
	}
	for name, reply := range replies {
		var ignored []string
		_, err := recordedAkumaClient(t, &ignored, http.StatusOK, reply).GetPolicyTestCase(ctx, "s", "c1")
		requireKaizenCode(t, name, err, "INVALID_RESPONSE")
		_, err = recordedAkumaClient(t, &ignored, http.StatusOK, "", `{"cases":[`+reply+`]}`).ListPolicyTestCases(ctx, "s")
		requireKaizenCode(t, name+" in a list", err, "INVALID_RESPONSE")
	}
	for _, reply := range []string{"null", "[]", "{}", `{"cases":null}`, `{"cases":{}}`} {
		var ignored []string
		_, err := recordedAkumaClient(t, &ignored, http.StatusOK, reply).ListPolicyTestCases(ctx, "s")
		requireKaizenCode(t, reply, err, "INVALID_RESPONSE")
	}
	// A refusal is not tried again, and keeps what the server said.
	for status, reply := range map[int]string{409: `{"error":"full","code":"policy_test_suite_full"}`, 400: `{"error":"invalid","code":"policy_test_case_invalid","problems":[{"path":"/sql","code":"too_long"}]}`} {
		sent = nil
		_, err := recordedAkumaClient(t, &sent, status, reply).SavePolicyTestCase(ctx, "s", everySavedMember())
		var refused *KaizenError
		if !errors.As(err, &refused) || refused.Status != status || !strings.Contains(reply, refused.Data["code"].(string)) || len(sent) != 1 {
			t.Errorf("%d: %+v after %q", status, err, sent)
		}
	}
}
