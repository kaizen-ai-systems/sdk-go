package kaizen

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

// clarificationContract is shared byte for byte with the server and the other SDKs.
type clarificationContract struct {
	Reply   json.RawMessage
	Replies []struct {
		Name    string
		Replace []string
		Valid   bool
	}
	Refs []struct {
		Name  string
		Ref   json.RawMessage
		Valid bool
	}
	Answers []struct {
		Name     string
		Request  AkumaInteractiveQueryRequest
		OptionID string
		Body     json.RawMessage
	}
}

const storedToken = "77777777-7777-4777-8777-000000000001"

func loadClarificationContract(t *testing.T) (c clarificationContract, plain string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/clarification_contract.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &c); err != nil || len(c.Replies) == 0 || len(c.Refs) == 0 || len(c.Answers) == 0 {
		t.Fatalf("contract fixture: %v", err)
	}
	return c, string(compactJSON(t, c.Reply))
}

func compactJSON(t *testing.T, raw []byte) json.RawMessage {
	t.Helper()
	var value json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	compact, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return compact
}

func replaceOnce(t *testing.T, text, before, after string) string {
	t.Helper()
	if strings.Count(text, before) != 1 {
		t.Fatalf("%q is not in the reply once", before)
	}
	return strings.Replace(text, before, after, 1)
}

func mustClarification(t *testing.T, text string) *AkumaInteractiveQueryResponse {
	t.Helper()
	reply, err := parseAkumaInteractiveResponse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

// turnServer records the path and body of every request.
func turnServer(t *testing.T, reply string) (*Client, *[]string) {
	t.Helper()
	calls := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, r.URL.Path+" "+string(body))
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(server.Close)
	return NewClient(&ClientConfig{BaseURL: server.URL}), &calls
}

func TestStatelessClarificationContract(t *testing.T) {
	c, plain := loadClarificationContract(t)
	for _, tc := range c.Replies {
		text := plain
		if tc.Replace != nil {
			text = replaceOnce(t, plain, tc.Replace[0], tc.Replace[1])
		}
		reply, err := parseAkumaInteractiveResponse([]byte(text))
		if tc.Valid && (err != nil || reply.Clarification.Options[0].Ref.Kind != "time_column") || !tc.Valid && !hasCode(err, "INVALID_RESPONSE") {
			t.Errorf("reply %s: %+v, %v", tc.Name, reply, err)
		}
	}
	const first = `{"kind":"time_column","table":"public.invoices","column":"issued_at"}`
	for _, tc := range c.Refs {
		ref := string(compactJSON(t, tc.Ref))
		reply, err := parseAkumaInteractiveResponse([]byte(replaceOnce(t, plain, first, ref)))
		if !tc.Valid {
			if !hasCode(err, "INVALID_RESPONSE") {
				t.Errorf("reference %s: %v", tc.Name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("reference %s: %v", tc.Name, err)
			continue
		}
		// Every member has a field, and encodes back.
		var want, got map[string]any
		encoded, _ := json.Marshal(reply.Clarification.Options[0].Ref)
		if json.Unmarshal(tc.Ref, &want) != nil || json.Unmarshal(encoded, &got) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("reference %s: got %s", tc.Name, encoded)
		}
	}
	mustClarification(t, replaceOnce(t, plain, `"column":"issued_at"`, `"column":"issued_at","code":null,"name":"","tenantSchema":false`))
	// Any other clarification needs no reference and can have four options.
	mustClarification(t, `{"status":"needs_clarification","clarification":{"kind":"llm","clarificationToken":"`+storedToken+
		`","question":"Q","expiresAt":"t","options":[{"id":"a","label":"a"},{"id":"b","label":"b"},{"id":"c","label":"c"},{"id":"d","label":"d"}]}}`)
}

func TestAnswerClarification(t *testing.T) {
	c, plain := loadClarificationContract(t)
	reply := mustClarification(t, plain)
	for _, tc := range c.Answers {
		before := tc.Request
		answer, err := AnswerClarification(&tc.Request, reply, tc.OptionID)
		if err != nil {
			t.Fatalf("%s: %v", tc.Name, err)
		}
		client, calls := turnServer(t, `{"status":"abstained"}`)
		if _, err := client.Akuma.QueryInteractive(context.Background(), answer); err != nil {
			t.Fatal(err)
		}
		var want, got map[string]any
		body, ok := strings.CutPrefix((*calls)[0], "/v1/akuma/queries/interactive ")
		if !ok || json.Unmarshal([]byte(body), &got) != nil || json.Unmarshal(tc.Body, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: sent %q", tc.Name, *calls)
		}
		if !reflect.DeepEqual(tc.Request, before) {
			t.Errorf("%s: the original request changed", tc.Name)
		}
		if again, err := AnswerClarification(answer, reply, "o2"); err != nil || again.ClarificationReply.OptionID != "o2" || answer.ClarificationReply.OptionID != tc.OptionID {
			t.Errorf("%s: a second choice gave %+v, %v", tc.Name, again, err)
		}
	}

	ask := AkumaInteractiveQueryRequest{Dialect: "postgres", Prompt: "Rows?"}
	stored := mustClarification(t, plain)
	stored.Clarification.ClarificationToken = storedToken
	completed := mustClarification(t, plain)
	completed.Status = AkumaInteractiveQueryStatusCompleted
	for name, tc := range map[string]struct {
		req      *AkumaInteractiveQueryRequest
		reply    *AkumaInteractiveQueryResponse
		option   string
		contains string
	}{
		"no request":       {nil, reply, "o1", "request"},
		"no prompt":        {&AkumaInteractiveQueryRequest{Prompt: " "}, reply, "o1", "request"},
		"no reply":         {&ask, nil, "o1", "needs a clarification"},
		"no clarification": {&ask, &AkumaInteractiveQueryResponse{Status: AkumaInteractiveQueryStatusNeedsClarification}, "o1", "needs a clarification"},
		"another status":   {&ask, completed, "o1", "needs a clarification"},
		"stored":           {&ask, stored, "o1", "ConsumeClarification"},
		"unknown option":   {&ask, reply, "o3", "optionID"},
		"no option":        {&ask, reply, "", "optionID"},
	} {
		if answer, err := AnswerClarification(tc.req, tc.reply, tc.option); answer != nil || !hasCode(err, "INVALID_REQUEST") || !strings.Contains(err.Error(), tc.contains) {
			t.Errorf("%s: %+v, %v", name, answer, err)
		}
	}
}

func TestConsumeClarificationRefusesStatelessToken(t *testing.T) {
	client, calls := turnServer(t, `{"status":"abstained"}`)
	for _, token := range []string{"kzc_v1.test.test", " kzc_v1.test.test", "kzc_v1."} {
		_, err := client.Akuma.ConsumeClarification(context.Background(), &AkumaInteractiveConsumeRequest{ClarificationToken: token, OptionID: "o1", IdempotencyKey: "k"})
		if !hasCode(err, "INVALID_REQUEST") || !strings.Contains(err.Error(), "AnswerClarification") {
			t.Errorf("%q: %v", token, err)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("sent %q", *calls)
	}
}

func TestFollowUpFrom(t *testing.T) {
	completed := func(change func(*AkumaInteractiveQueryResponse)) *AkumaInteractiveQueryResponse {
		reply := &AkumaInteractiveQueryResponse{Status: AkumaInteractiveQueryStatusCompleted, Receipt: "kzr_v1.test.test", Result: &AkumaQueryResponse{SQL: " SELECT 1\n"}}
		change(reply)
		return reply
	}
	same := func(*AkumaInteractiveQueryResponse) {}
	followUp, err := FollowUpFrom(completed(same), " Revenue? ")
	if err != nil || *followUp != (AkumaFollowUp{PriorQuestion: " Revenue? ", PriorSQL: " SELECT 1\n", Receipt: "kzr_v1.test.test"}) {
		t.Fatalf("%+v, %v", followUp, err)
	}
	for name, tc := range map[string]struct {
		reply              *AkumaInteractiveQueryResponse
		question, contains string
	}{
		"no reply":       {nil, "Q", "completed"},
		"another status": {completed(func(r *AkumaInteractiveQueryResponse) { r.Status = AkumaInteractiveQueryStatusRejected }), "Q", "completed"},
		"no result":      {completed(func(r *AkumaInteractiveQueryResponse) { r.Result = nil }), "Q", "completed"},
		"no SQL":         {completed(func(r *AkumaInteractiveQueryResponse) { r.Result.SQL = " " }), "Q", "completed"},
		"no receipt":     {completed(func(r *AkumaInteractiveQueryResponse) { r.Receipt = "" }), "Q", "AkumaReceiptsSigned"},
		"no question":    {completed(same), " ", "question"},
	} {
		if followUp, err := FollowUpFrom(tc.reply, tc.question); followUp != nil || !hasCode(err, "INVALID_REQUEST") || !strings.Contains(err.Error(), tc.contains) {
			t.Errorf("%s: %+v, %v", name, followUp, err)
		}
	}
}

func TestTurnMembersOnTheWire(t *testing.T) {
	const base = `{"dialect":"postgres","prompt":"Rows?"`
	plain := AkumaInteractiveQueryRequest{Dialect: "postgres", Prompt: "Rows?"}
	full := plain
	full.Clarifications = AkumaClarificationsStateless
	full.ClarificationReply = &AkumaClarificationReply{Token: "kzc_v1.test.test", OptionID: "o1"}
	full.FollowUp = &AkumaFollowUp{PriorQuestion: "Q", PriorSQL: "SELECT 1", Receipt: "kzr_v1.test.test"}
	before := full

	client, calls := turnServer(t, `{"status":"abstained"}`)
	for _, req := range []*AkumaInteractiveQueryRequest{&plain, &full} {
		if _, err := client.Akuma.QueryInteractive(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	// The legacy route takes none of them.
	if _, err := client.Akuma.Query(context.Background(), &full); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/v1/akuma/queries/interactive " + base + "}",
		"/v1/akuma/queries/interactive " + base + `,"clarifications":"stateless","clarificationReply":{"token":"kzc_v1.test.test","optionId":"o1"},"followUp":{"priorQuestion":"Q","priorSql":"SELECT 1","receipt":"kzr_v1.test.test"}}`,
		"/v1/akuma/query " + base + "}",
	}
	if !reflect.DeepEqual(*calls, want) || full != before {
		t.Errorf("sent %q", *calls)
	}
}
