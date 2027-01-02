package kaizen

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests hold the handle against testdata/tenant_handle_contract.json, which the
// TypeScript and Python SDKs run too. Its "about" says how to read it.

func TestTenantContractConstants(t *testing.T) {
	c := readContract()
	got := map[string]int64{
		"rowCap": handleRowCap, "maxOffset": handleMaxOffset, "maxMessage": maxHandleMessage, "maxClarificationText": maxClarificationText,
		"minSearchedSecret": minSearchedSecret, "maxPendingMints": maxPendingMints, "deadZoneMs": tokenDeadZone.Milliseconds(),
		"issueMarginMs": tokenIssueMargin.Milliseconds(), "leastRefreshMarginMs": tokenLeastRefreshMargin.Milliseconds(),
		"refreshMarginMsPerTtlSecond": 200,
	}
	if !reflect.DeepEqual(got, c.Constants) {
		t.Errorf("constants %v, want %v", got, c.Constants)
	}
	for code, err := range map[string]error{
		"CLIENT_RECONFIGURED": errReconfigured(), "TOKEN_LIFETIME": errTokenLifetime(),
	} {
		if codeOf(err) != code || err.Error() != c.Local[code] {
			t.Errorf("%s: %q, want %q", code, err, c.Local[code])
		}
	}
}

func TestTenantContractOptions(t *testing.T) {
	c := readContract()
	client, db := clientFor(newFakeAPI(t)), (&countingDB{}).open(t)
	set := map[string]func(config *KaiConfig, value int){
		"timeoutMs":       func(config *KaiConfig, value int) { config.Timeout = time.Duration(value) * time.Millisecond },
		"tokenTtlSeconds": func(config *KaiConfig, value int) { config.TokenTTLSeconds = value },
		"tokenCacheSize":  func(config *KaiConfig, value int) { config.TokenCacheSize = value },
	}
	open := func(name string, value int) (*Kai, error) {
		config := KaiConfig{SourceID: c.Values.Source, Dialect: "postgres", DB: db}
		set[name](&config, value)
		return NewKai(client, config)
	}
	if len(c.Options) != len(set) {
		t.Fatalf("options %v", c.Options)
	}
	for name, option := range c.Options {
		for _, value := range []int{option.Min, option.Max} {
			if _, err := open(name, value); err != nil {
				t.Errorf("%s %d: %v", name, value, err)
			}
		}
		for _, value := range []int{option.Min - 1, option.Max + 1, -1} {
			if _, err := open(name, value); value != 0 && codeOf(err) != "INVALID_REQUEST" {
				t.Errorf("%s %d: %v", name, value, err)
			}
		}
		// Zero is the default, and so is a member that is not there.
		given, err := open(name, option.Default)
		unset, unsetErr := open(name, 0)
		if err != nil || unsetErr != nil || given.config != unset.config {
			t.Errorf("%s: the default is not %d: %v, %v", name, option.Default, err, unsetErr)
		}
	}
}

func TestTenantContractLifetimes(t *testing.T) {
	c := readContract()
	if len(c.Lifetimes) < 3 {
		t.Fatal("no lifetimes")
	}
	for _, life := range c.Lifetimes {
		api := newFakeAPI(t)
		api.answer = func(request sentRequest, count int) answer {
			if request.route == "mint" && count > 1 {
				return answer{status: 503, body: "{}"}
			}
			return answer{}
		}
		client := clientFor(api)
		clock := useClock(client)
		kai, err := NewKai(client, KaiConfig{SourceID: c.Values.Source, Dialect: "postgres", DB: (&countingDB{}).open(t), TokenTTLSeconds: int(life.TTLSeconds)})
		if err != nil {
			t.Fatal(err)
		}
		tenant := tenantOf(t, kai, "a")
		for _, step := range []struct {
			at    int64
			mints int
		}{{0, 1}, {life.RefreshAtMs - 1, 1}, {life.RefreshAtMs, 2}, {life.DeadAtMs - 1, 3}} {
			clock.set(time.Duration(step.at) * time.Millisecond)
			result, err := tenant.Ask(context.Background(), "q")
			wantCompleted(t, fmt.Sprint(life, " at ", step.at), outcome{result, err})
			api.wantSent(t, step.mints, len(api.requests("ask")))
		}
		clock.set(time.Duration(life.DeadAtMs) * time.Millisecond)
		if _, err := tenant.Ask(context.Background(), "q"); err == nil || err.(*KaizenError).Status != 503 {
			t.Errorf("%v at its end: %v", life, err)
		}
	}
}

func TestTenantContractTexts(t *testing.T) {
	c := readContract()
	refuse := func(route string) *fakeAPI {
		api := newFakeAPI(t)
		api.answer = func(request sentRequest, _ int) answer {
			if request.route == route {
				return answer{status: 400, body: "{}"} // as the API does
			}
			return answer{}
		}
		return api
	}
	for _, text := range c.GuardTexts {
		api := refuse("guard")
		_, tenant := handleFor(t, api, &countingDB{})
		result, err := tenant.Guard(context.Background(), *text.Given)
		sent := api.requests("guard")
		if text.Sent == nil {
			if codeOf(err) != "INVALID_REQUEST" || len(sent) != 0 {
				t.Errorf("%q: %v, %v", *text.Given, err, sent)
			}
		} else if err != nil || result.Status != KaiStatusRejected || len(sent) != 1 || sent[0].body["sql"] != *text.Sent {
			t.Errorf("%q: %v, %v, %v", *text.Given, result, err, sent)
		}
	}
	for _, id := range c.BlankTenants {
		api := refuse("mint")
		_, err := tenantOf(t, kaiFor(t, clientFor(api), &countingDB{}, "postgres"), id).Ask(context.Background(), "q")
		if sent := api.requests("mint"); err == nil || err.(*KaizenError).Status != 400 || len(sent) != 1 || sent[0].body["tenantValue"] != id {
			t.Errorf("tenant %q: %v, %v", id, err, sent)
		}
	}
}

func TestTenantContractScenarios(t *testing.T) {
	type run struct {
		contractScenario
		method, cut string
	}
	var runs []run
	methods := map[string]int{}
	for _, scenario := range readContract().Scenarios {
		cuts := scenario.Cuts
		if cuts == nil {
			cuts = []string{"whole"}
		}
		for _, method := range scenario.Methods {
			methods[method]++
			for _, cut := range cuts {
				runs = append(runs, run{scenario, method, cut})
			}
		}
	}
	if methods["ask"] < 100 || methods["guard"] < 100 {
		t.Fatalf("scenarios %v", methods)
	}
	// Most of the time of a run with a stalled answer is the wait for its timeout.
	inParallel(len(runs), 64, func(i int) {
		t.Run(fmt.Sprintf("%s (%s, %s)", runs[i].Name, runs[i].method, runs[i].cut), func(t *testing.T) {
			runScenario(t, runs[i].contractScenario, runs[i].method, runs[i].cut)
		})
	})
}

func runScenario(t *testing.T, scenario contractScenario, method, cut string) {
	c := readContract()
	ended := make([]chan struct{}, len(scenario.Calls))
	for i := range ended {
		ended[i] = make(chan struct{})
	}
	waits, waiting := make(chan struct{}), sync.Once{}

	var clock *testClock
	var joined atomic.Int64 // the reading of the clock at which every caller of a call has joined
	api := newFakeAPI(t)
	api.answer = func(request sentRequest, count int) answer {
		if request.route == "mint" {
			eventually(t, "the last caller", func() bool { return clock.reads.Load() >= joined.Load() })
		}
		replies, good := scenario.Operation, map[string]any{}
		if request.route == "mint" {
			replies = scenario.Mint
		}
		_ = json.Unmarshal([]byte(goodReply(request, count, "postgres")), &good)
		var reply contractReply
		if count <= len(replies) {
			reply = replies[count-1]
		}
		if request.route == "mint" && scenario.MintAlways != nil {
			reply = *scenario.MintAlways
		}
		sent := answer{status: reply.Status, headers: reply.Headers, body: asJSON(changed(good, reply.Set, reply.Remove)), cut: reply.Cut}
		switch {
		case reply.Raw != nil:
			sent.body = *reply.Raw
		case reply.Body != nil:
			sent.body = string(*reply.Body)
		}
		if sent.cut == "each" {
			sent.cut = cut
		}
		if sent.cut == "whole" {
			sent.cut = ""
		}
		if sent.status == 0 {
			sent.status = 200
		}
		if reply.AfterCall != nil {
			waiting.Do(func() { close(waits) })
			sent.after = ended[*reply.AfterCall]
		}
		return sent
	}

	db := &countingDB{}
	client, tenant := handleFor(t, api, db)
	if cut == "stalled" || slices.ContainsFunc(append(slices.Clone(scenario.Mint), scenario.Operation...), func(reply contractReply) bool { return reply.Cut == "stalled" }) {
		client.http.httpClient.Timeout = time.Second
	}
	clock = useClock(client)

	var asked *KaiNeedsClarification
	outcomes := make([][]outcome, len(scenario.Calls))
	for n, call := range scenario.Calls {
		clock.set(time.Duration(call.AtMs) * time.Millisecond)
		answered := asked
		send := func() (*KaiResult, error) {
			switch {
			case call.Answers != nil:
				return answered.Answer(context.Background(), *call.Answers)
			case method == "guard":
				return tenant.Guard(context.Background(), c.Values.SQL)
			case call.Clarifications != "":
				return tenant.Ask(context.Background(), c.Values.Question, KaiAskOptions{Clarifications: call.Clarifications})
			}
			return tenant.Ask(context.Background(), c.Values.Question)
		}
		outcomes[n] = make([]outcome, max(1, call.Count))
		joined.Store(clock.reads.Load() + int64(len(outcomes[n])) + 1)
		go func(n int) {
			defer close(ended[n])
			inParallel(len(outcomes[n]), len(outcomes[n]), func(i int) {
				result, err := send()
				outcomes[n][i] = outcome{result, err}
			})
		}(n)
		select {
		case <-ended[n]:
			if last := outcomes[n][len(outcomes[n])-1].result; last != nil && last.NeedsClarification != nil {
				asked = last.NeedsClarification
			}
		case <-waits:
		case <-time.After(testPatience):
			t.Fatalf("call %d has not ended", n)
		}
	}

	completed := 0
	for n, call := range scenario.Calls {
		await(t, "the end of a call", ended[n])
		for _, got := range outcomes[n] {
			what := fmt.Sprintf("call %d", n)
			wantOutcome(t, what, got, call)
			wantClean(t, what, got, scenario.Secrets...)
			if call.Want.Completed != nil {
				completed++
			}
		}
	}
	db.wantTaken(t, completed)
	if scenario.Mints != nil && len(api.requests("mint")) != *scenario.Mints {
		t.Errorf("%d mint requests, want %d", len(api.requests("mint")), *scenario.Mints)
	}
	if scenario.Bearers != nil && !reflect.DeepEqual(api.bearers(method), scenario.Bearers) {
		t.Errorf("bearers %q, want %q", api.bearers(method), scenario.Bearers)
	}
	if scenario.Sent != nil {
		bodies := []map[string]any{}
		for _, request := range api.requests(method) {
			bodies = append(bodies, request.body)
		}
		if !reflect.DeepEqual(bodies, scenario.Sent) {
			t.Errorf("sent %v, want %v", bodies, scenario.Sent)
		}
	}
}

func wantOutcome(t testing.TB, what string, got outcome, call contractCall) {
	t.Helper()
	want := call.Want
	switch {
	case want.Completed != nil:
		wantCompleted(t, what, got)
		if got.result != nil && got.result.Completed != nil {
			if done := got.result.Completed; done.SQL != *want.Completed || !reflect.DeepEqual(done.Rows, []map[string]any{{"id": int64(1)}}) {
				t.Errorf("%s: SQL %q, rows %v", what, done.SQL, done.Rows)
			}
		}
	case want.Result != nil:
		if shown := membersOf(got.result); got.err != nil || !reflect.DeepEqual(shown, want.Result) {
			t.Errorf("%s: %v, %v, want %v", what, shown, got.err, want.Result)
		}
	default:
		members, message := errorMembers(got.err)
		if _, listed := want.Error["message"]; listed {
			members["message"] = message
		} else if message == "" {
			t.Errorf("%s: an error without a message", what)
		}
		if got.result != nil || !reflect.DeepEqual(members, want.Error) {
			t.Errorf("%s: %v, %v, want %v", what, got.result, members, want.Error)
		}
	}
}

// membersOf returns the members that are set, by their names in the contract. Exactly
// the pointer that the status names may be set.
func membersOf(result *KaiResult) map[string]any {
	if result == nil {
		return nil
	}
	members := map[string]any{"status": string(result.Status)}
	set := map[KaiStatus]bool{
		KaiStatusCompleted: result.Completed != nil, KaiStatusNeedsClarification: result.NeedsClarification != nil,
		KaiStatusAbstained: result.Abstained != nil, KaiStatusRejected: result.Rejected != nil,
	}
	for status, isSet := range set {
		if isSet != (status == result.Status) {
			members["also set"] = string(status)
		}
	}
	put := func(name string, value any) {
		if !reflect.ValueOf(value).IsZero() {
			members[name] = value
		}
	}
	if r := result.Rejected; r != nil {
		members["message"] = r.Message
		put("httpStatus", float64(r.HTTPStatus))
		put("code", r.Code)
		put("requestId", r.RequestID)
	}
	if a := result.Abstained; a != nil {
		members["code"], members["hint"] = a.Code, a.Hint
	}
	if n := result.NeedsClarification; n != nil {
		options := []any{}
		for _, option := range n.Options {
			options = append(options, map[string]any{"id": option.ID, "label": option.Label})
		}
		members["question"], members["options"], members["expiresAt"] = n.Question, options, n.ExpiresAt
	}
	return members
}

func errorMembers(err error) (members map[string]any, message string) {
	members = map[string]any{}
	var shown KaizenError
	switch err := err.(type) {
	case *KaizenError:
		shown = *err
		if shown.Code == "AUTH_ERROR" || shown.Code == "RATE_LIMIT" {
			members["class"] = "KaizenError"
		}
	case *AuthError:
		shown = err.KaizenError
	case *RateLimitError:
		shown = err.KaizenError
		if err.RetryAfter != 0 {
			members["retryAfter"] = float64(err.RetryAfter)
		}
	default:
		members["class"] = fmt.Sprintf("%T", err)
		return members, ""
	}
	for name, value := range map[string]any{"status": float64(shown.Status), "code": shown.Code, "requestId": shown.RequestID} {
		if !reflect.ValueOf(value).IsZero() {
			members[name] = value
		}
	}
	if len(shown.Data) > 0 {
		members["data"] = shown.Data
	}
	return members, shown.Message
}

func TestTenantContractProof(t *testing.T) {
	c := readContract()
	layers := map[string]int{}
	for _, row := range c.Proof {
		layers[row.Layer]++
		t.Run(fmt.Sprintf("%s (%s)", row.Name, row.Layer), func(t *testing.T) {
			wire := "mysql"
			if row.Dialect == "postgres" {
				wire = "postgres"
			}
			good := c.Replies.Ask[wire]
			if row.Method == "guard" {
				good = c.Replies.Guard[wire]
			}
			body := asJSON(changed(good, row.Set, row.Remove))
			api, db := newFakeAPI(t), &countingDB{}
			api.answer = func(request sentRequest, _ int) answer {
				if request.route == "mint" {
					return answer{}
				}
				return answer{body: body}
			}
			client := clientFor(api)
			tenant := tenantOf(t, kaiFor(t, client, db, row.Dialect), c.Values.Tenant)
			ctx := context.Background()

			// Which layer refuses the reply, each asked on its own.
			statement := &AkumaVerifyTenantSQLRequest{SQL: c.Values.SQL, Dialect: SQLDialect(wire)}
			parsed, parserErr := parseAkumaInteractiveResponse([]byte(body))
			generic := func() (*AkumaInteractiveQueryResponse, error) {
				return client.Akuma.QueryInteractive(ctx, &AkumaInteractiveQueryRequest{Dialect: SQLDialect(wire), Mode: ModeSQLOnly, Prompt: "q"})
			}
			ask := func() (*KaiResult, error) { return tenant.Ask(ctx, c.Values.Question) }
			terms := proofTerms{mysql: wire == "mysql", secrets: newSecrets(c.Values.Key)}
			if row.Method == "guard" {
				ask = func() (*KaiResult, error) { return tenant.Guard(ctx, c.Values.SQL) }
				generic = func() (*AkumaInteractiveQueryResponse, error) { return client.Akuma.VerifyTenantSQL(ctx, statement) }
				terms.statement = statement
			}
			reply, genericErr := generic()
			result, err := ask()

			if got := parserErr != nil; got != (row.Layer == "parser") {
				t.Fatalf("the parser: %v", parserErr)
			}
			if got := genericErr != nil; got != (row.Layer == "parser" || row.Layer == "verify") {
				t.Fatalf("the generic method: %v", genericErr)
			}
			if row.Layer == "verify" && statement.provenBy(parsed) {
				t.Fatal("the verify binding accepts the reply")
			}
			if genericErr == nil {
				if proof := requireProof(reply, terms); (proof != nil) != (row.Layer == "proof") {
					t.Fatalf("the proof: %v", proof)
				}
			}
			if row.Layer == "accepted" {
				wantCompleted(t, "an accepted reply", outcome{result, err})
				if err == nil && result.Completed.SQL != c.Values.SQL {
					t.Errorf("SQL %q", result.Completed.SQL)
				}
				db.wantTaken(t, 1)
				return
			}
			db.wantTaken(t, 0)
			message := "The completed reply does not match this request: " + row.Term
			if genericErr != nil {
				message = genericErr.Error()
			}
			failed, ok := err.(*KaizenError)
			if !ok || !reflect.DeepEqual(*failed, KaizenError{Code: "INVALID_RESPONSE", Message: message}) {
				t.Errorf("%#v, want %q", err, message)
			}
		})
	}
	if len(layers) != 4 || layers["proof"] < 30 {
		t.Errorf("layers %v", layers)
	}
}

func TestTenantContractProjection(t *testing.T) {
	p := readContract().Projection
	registry := func(key string, known []string) *secrets {
		s := newSecrets(key)
		for _, token := range known {
			s.add(token)
		}
		return s
	}
	for _, entry := range p.SafeText {
		want := "fallback"
		if out, ok := entry.Out.(string); ok {
			want = out
		}
		if got := safeJSONText(entry.In, entry.Max, registry(entry.Key, entry.Known), "fallback"); got != want {
			t.Errorf("safeText of %s: %q, want %q", entry.In, got, want)
		}
	}
	for _, entry := range p.SafeExpiry {
		want, _ := entry.Out.(string)
		text, _ := jsonText(entry.In)
		if got := safeExpiry(text, registry(entry.Key, entry.Known)); got != want {
			t.Errorf("safeExpiry of %s: %q, want %q", entry.In, got, want)
		}
	}
	for _, entry := range p.SafeData {
		want, _ := entry.Out.(map[string]any)
		if got := safeData(entry.In, registry(entry.Key, entry.Known)); len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("safeData of %s: %v, want %v", entry.In, got, want)
		}
	}
	for name, project := range map[string]struct {
		contractValues
		safe func(value string, s *secrets) string
	}{"safeRequestId": {p.SafeRequestID, safeRequestID}, "safeCode": {p.SafeCode, safeCode}, "safeOptionId": {p.SafeOptionID, safeOptionID}} {
		if len(project.Accepted) == 0 || len(project.Refused) == 0 {
			t.Fatalf("%s has no cases", name)
		}
		for _, value := range project.Accepted {
			if got := project.safe(value.(string), registry("", project.Known)); got != value {
				t.Errorf("%s of %q: %q", name, value, got)
			}
		}
		for _, value := range project.Refused {
			text, _ := jsonText(json.RawMessage(asJSON(value)))
			if got := project.safe(text, registry("", project.Known)); got != "" {
				t.Errorf("%s of %v: %q", name, value, got)
			}
		}
	}
	if len(p.SafeText) == 0 || len(p.SafeExpiry) == 0 || len(p.SafeData) == 0 {
		t.Error("a projection has no cases")
	}
}
