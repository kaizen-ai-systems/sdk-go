package kaizen

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var background = context.Background()

// The gate of the handle is no member of these structs: a function would end both the
// conversion, which ExecuteVerified uses, and the comparison.
var (
	_ = VerifiedRunOptions(ExecuteVerifiedOptions{})
	_ = ExecuteVerifiedOptions{} == ExecuteVerifiedOptions{}
	_ = VerifiedRunOptions{} == VerifiedRunOptions{}
)

// methods are the two calls of a handle, by their routes.
var methods = map[string]func(ctx context.Context, tenant *KaiTenant) (*KaiResult, error){
	"ask": func(ctx context.Context, tenant *KaiTenant) (*KaiResult, error) { return tenant.Ask(ctx, "q") },
	"guard": func(ctx context.Context, tenant *KaiTenant) (*KaiResult, error) {
		return tenant.Guard(ctx, readContract().Values.SQL)
	},
}

func eachMethod(t *testing.T, test func(t *testing.T, route string, call func(tenant *KaiTenant) (*KaiResult, error))) {
	for route, call := range methods {
		t.Run(route, func(t *testing.T) {
			test(t, route, func(tenant *KaiTenant) (*KaiResult, error) { return call(background, tenant) })
		})
	}
}

func ask(tenant *KaiTenant) <-chan outcome {
	return started(func() (*KaiResult, error) { return tenant.Ask(background, "q") })
}

// The configuration.

func TestNewKaiRefusals(t *testing.T) {
	client, db := NewClient(nil), (&countingDB{}).open(t)
	good := KaiConfig{SourceID: "src", Dialect: "postgres", DB: db}
	if _, err := NewKai(client, good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(c *KaiConfig){
		"no source": func(c *KaiConfig) { c.SourceID = "" }, "a path as the source": func(c *KaiConfig) { c.SourceID = "a/b" },
		"no dialect": func(c *KaiConfig) { c.Dialect = "" }, "another dialect": func(c *KaiConfig) { c.Dialect = DialectSnowflake },
		"no database": func(c *KaiConfig) { c.DB = nil }, "half a millisecond": func(c *KaiConfig) { c.Timeout = 1500 * time.Microsecond },
		"RLS on MySQL":   func(c *KaiConfig) { c.Dialect, c.RLSSetting = "mysql", "app.t" },
		"RLS on MariaDB": func(c *KaiConfig) { c.Dialect, c.RLSSetting = "mariadb", "app.t" },
	} {
		config := good
		change(&config)
		if kai, err := NewKai(client, config); kai != nil || codeOf(err) != "INVALID_REQUEST" {
			t.Errorf("%s: %v, %v", name, kai, err)
		}
	}
	for _, client := range []*Client{nil, {}} {
		if kai, err := NewKai(client, good); kai != nil || codeOf(err) != "INVALID_REQUEST" {
			t.Errorf("client %v: %v, %v", client, kai, err)
		}
	}
}

func TestKaiRefusesBeforeAnyRequest(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, tenant := handleFor(t, api, db)
	kai := kaiFor(t, client, db, "postgres")
	for _, id := range []string{"", "a\x00b", "a\xffb"} {
		if handle, err := kai.Tenant(id); handle != nil || codeOf(err) != "INVALID_REQUEST" {
			t.Errorf("tenant %q: %v, %v", id, handle, err)
		}
	}
	two, err := tenant.Ask(background, "q", KaiAskOptions{}, KaiAskOptions{})
	wantCode(t, "two options", outcome{two, err}, "INVALID_REQUEST")
	none, err := tenant.Ask(nil, "q") //nolint:staticcheck // what a caller can do
	wantCode(t, "no context", outcome{none, err}, "INVALID_REQUEST")
	zero, err := KaiNeedsClarification{}.Answer(background, "o1")
	wantCode(t, "a clarification that Ask did not return", outcome{zero, err}, "INVALID_REQUEST")
	ended, cancel := context.WithCancel(background)
	cancel()
	for route, call := range methods {
		if _, err := call(ended, tenant); err != context.Canceled {
			t.Errorf("%s with an ended context: %v", route, err)
		}
	}
	client.SetBaseURL("http://kz_mint_0000000000000000:\x7f@host")
	_, err = tenant.Ask(background, "q")
	wantCode(t, "a base URL that is none", outcome{nil, err}, "INVALID_REQUEST")
	wantClean(t, "a base URL that is none", outcome{nil, err})
	if tenant.TenantID() != "org_acme" || len(api.sent) != 0 || unresolved(client) != 0 {
		t.Errorf("tenant %q, requests %v", tenant.TenantID(), api.sent)
	}
	db.wantTaken(t, 0)
}

// The result and the run.

func TestKaiCompleted(t *testing.T) {
	for _, dialect := range []string{"postgres", "mysql", "mariadb"} {
		wire := "mysql"
		if dialect == "postgres" {
			wire = "postgres"
		}
		eachMethod(t, func(t *testing.T, route string, call func(tenant *KaiTenant) (*KaiResult, error)) {
			api, db := newFakeAPI(t), &countingDB{}
			summary := `{"version":2,"detail":"full","complete":true,"text":"Reads a < b & \u00e9.","reads":[{"table":"app.orders","role":"scoped"}],` +
				`"filters":[],"grouping":[],"units":[],"sort":[],"structure":{"repeatedTables":[]},"unlisted":{"kinds":[]}}`
			api.answer = func(request sentRequest, count int) answer {
				body := goodReply(request, count, wire)
				if request.route != "mint" {
					body = strings.Replace(body, asJSON(readContract().Replies.Ask[wire]["scopeSummary"]), summary, 1)
				}
				return answer{body: body}
			}
			setting := ""
			if dialect == "postgres" {
				setting = "app.tenant"
			}
			kai, err := NewKai(clientFor(api), KaiConfig{SourceID: readContract().Values.Source, Dialect: SQLDialect(dialect), DB: db.open(t), RLSSetting: setting, Timeout: 1234 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			result, err := call(tenantOf(t, kai, "org_acme"))
			wantCompleted(t, dialect, outcome{result, err})
			if err != nil {
				return
			}
			got := result.Completed
			want, ok := akumaDecodeScopeSummary([]byte(summary))
			if !ok || got.SQL != readContract().Values.SQL || !reflect.DeepEqual(got.ScopeSummary, want) || got.ScopeSummary.Text != "Reads a < b & \u00e9." {
				t.Errorf("SQL %q, summary %+v", got.SQL, got.ScopeSummary)
			}
			if got.RowCount != 1 || got.RowCap != 1000 || got.Truncation != AkumaTruncationNone || got.Truncated || got.Rows[0]["id"] != int64(1) {
				t.Errorf("result %+v", got.VerifiedResult)
			}
			if sent := api.requests(route)[0].body; sent["dialect"] != wire {
				t.Errorf("sent %v", sent)
			}
			calls := fmt.Sprint(db.conns[0].calls)
			begin, limit := "START TRANSACTION READ ONLY", "max_execution_time = 1234"
			if dialect == "postgres" {
				begin, limit = "begin", settingQuery
			}
			if !strings.Contains(calls, begin) || !strings.Contains(calls, limit) || !db.conns[0].closed.Load() {
				t.Errorf("the run: %s", calls)
			}
			db.wantTaken(t, 1)
		})
	}
}

func TestKaiDriverErrorsPassByIdentity(t *testing.T) {
	failed, sqlText := errors.New("relation kz_mint_0000000000000000 does not exist"), readContract().Values.SQL
	for name, db := range map[string]*countingDB{
		"the statement":  {failures: map[string]error{sqlText: failed}},
		"the connection": {onConnect: func() error { return failed }},
		"the begin":      {onBegin: func(*countedConn) error { return failed }},
	} {
		eachMethod(t, func(t *testing.T, _ string, call func(tenant *KaiTenant) (*KaiResult, error)) {
			_, tenant := handleFor(t, newFakeAPI(t), db)
			if result, err := call(tenant); result != nil || err != failed {
				t.Errorf("%s: %v, %v", name, result, err)
			}
		})
	}
}

// The token cache.

func TestKaiMintsOnceForAHundredCallers(t *testing.T) {
	eachMethod(t, func(t *testing.T, route string, call func(tenant *KaiTenant) (*KaiResult, error)) {
		api, db := newFakeAPI(t), &countingDB{}
		client, tenant := handleFor(t, api, db)
		clock := useClock(client)
		api.answer = func(request sentRequest, _ int) answer {
			if request.route == "mint" {
				eventually(t, "the last caller", func() bool { return clock.reads.Load() == 101 })
			}
			return answer{}
		}
		inParallel(100, 100, func(int) {
			result, err := call(tenant)
			wantCompleted(t, route, outcome{result, err})
		})
		if mints := api.requests("mint"); len(mints) != 1 || (mints[0].body["allowSqlVerify"] == true) != (route == "guard") {
			t.Errorf("mints %v", mints)
		}
		db.wantTaken(t, 100)
	})
}

func TestKaiValuesOfOneClientShareItsCache(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, first := handleFor(t, api, db)
	second := tenantOf(t, kaiFor(t, client, db, "postgres"), first.TenantID())
	for _, tenant := range []*KaiTenant{first, second, first} {
		wantCompleted(t, "a question", await(t, "an answer", ask(tenant)))
	}
	api.wantSent(t, 1, 3)
	// Another source, and another lifetime, need tokens of their own.
	for _, change := range []func(c *KaiConfig){func(c *KaiConfig) { c.SourceID = "other" }, func(c *KaiConfig) { c.TokenTTLSeconds = 600 }} {
		config := KaiConfig{SourceID: readContract().Values.Source, Dialect: "postgres", DB: db.open(t)}
		change(&config)
		kai, err := NewKai(client, config)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tenantOf(t, kai, first.TenantID()).Ask(background, "q")
	}
	if mints := api.requests("mint"); len(mints) != 3 || mints[2].body["ttlSeconds"] != float64(600) {
		t.Errorf("mints %v", mints)
	}
}

func TestKaiCacheKeepsTheMostRecentlyUsed(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	kai, err := NewKai(clientFor(api), KaiConfig{SourceID: readContract().Values.Source, Dialect: "postgres", DB: db.open(t), TokenCacheSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		tenant string
		mints  int
	}{{"a", 1}, {"b", 2}, {"a", 2}, {"c", 3}, {"a", 3}, {"b", 4}, {"c", 5}} {
		wantCompleted(t, step.tenant, await(t, "an answer", ask(tenantOf(t, kai, step.tenant))))
		if mints := len(api.requests("mint")); mints != step.mints {
			t.Errorf("%d mints after %s, want %d", mints, step.tenant, step.mints)
		}
	}
}

func TestKaiNeverMixesTenants(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, _ := handleFor(t, api, db)
	kai := kaiFor(t, client, db, "postgres")
	api.answer = func(request sentRequest, _ int) answer {
		if request.route == "mint" {
			return answer{body: goodMint(fmt.Sprintf("kzt_v1.%s.%v", request.body["tenantValue"], request.body["allowSqlVerify"] == true))}
		}
		return answer{}
	}
	inParallel(200, 50, func(i int) {
		id := fmt.Sprintf("t%d", i%20)
		result, err := tenantOf(t, kai, id).Ask(background, id)
		wantCompleted(t, id, outcome{result, err})
	})
	for _, request := range api.requests("ask") {
		if request.bearer != fmt.Sprintf("kzt_v1.%s.false", request.body["prompt"]) {
			t.Errorf("the question of %s has the token %s", request.body["prompt"], request.bearer)
		}
	}
	if mints := len(api.requests("mint")); mints != 20 {
		t.Errorf("%d mints", mints)
	}
}

// What a token can say that its place in the cache does not.
var plants = map[string]func(token *tenantToken){
	"another generation": func(token *tenantToken) { token.generation++ },
	"another tenant":     func(token *tenantToken) { token.key.tenantID = "org_b" },
	"another source":     func(token *tenantToken) { token.key.sourceID = "other" },
	"another capability": func(token *tenantToken) { token.key.capability = guardCapability },
	"another lifetime":   func(token *tenantToken) { token.key.ttlSeconds++ },
}

// plantTokens puts a changed copy in the place of every token in the cache.
func plantTokens(client *Client, plant func(token *tenantToken)) {
	client.http.mu.Lock()
	defer client.http.mu.Unlock()
	for _, element := range client.http.tokens.entries {
		entry := element.Value.(*cacheEntry)
		planted := *entry.token
		planted.token = "kzt_v1.other"
		plant(&planted)
		entry.token = &planted
	}
}

// The entry itself says whose token it is, whatever its place in the cache is.
func TestKaiChecksTheEntryItself(t *testing.T) {
	for name, plant := range plants {
		api, db := newFakeAPI(t), &countingDB{}
		client, tenant := handleFor(t, api, db)
		wantCompleted(t, name, await(t, "the first answer", ask(tenant)))
		plantTokens(client, plant)
		wantCompleted(t, name, await(t, "the second answer", ask(tenant)))
		if bearers := api.bearers("ask"); !reflect.DeepEqual(bearers, []string{"kzt_v1.token-1", "kzt_v1.token-2"}) {
			t.Errorf("%s: the questions have the tokens %q", name, bearers)
		}
	}
}

// The oldest entry leaves a full cache whatever its token says. A search for the key that
// the token names would find nothing to take out, and go on for ever under the lock.
func TestKaiEvictsAnEntryThatNamesAnotherKey(t *testing.T) {
	for name, plant := range plants {
		api, db := newFakeAPI(t), &countingDB{}
		client := clientFor(api)
		kai, err := NewKai(client, KaiConfig{SourceID: readContract().Values.Source, Dialect: "postgres", DB: db.open(t), TokenCacheSize: 1})
		if err != nil {
			t.Fatal(err)
		}
		wantCompleted(t, name, await(t, "the first answer", ask(tenantOf(t, kai, "first"))))
		plantTokens(client, plant)
		next := tenantOf(t, kai, "next")
		for range [2]int{} { // the second time with the token that took the place
			wantCompleted(t, name, await(t, "an answer after the eviction", ask(next)))
		}
		if bearers := api.bearers("ask"); !reflect.DeepEqual(bearers, []string{"kzt_v1.token-1", "kzt_v1.token-2", "kzt_v1.token-2"}) {
			t.Errorf("%s: the questions have the tokens %q", name, bearers)
		}
		client.http.mu.Lock()
		if slots, listed := len(client.http.tokens.entries), client.http.tokens.order.Len(); slots != 1 || listed != 1 {
			t.Errorf("%s: %d slots and %d entries in the list", name, slots, listed)
		}
		client.http.mu.Unlock()
	}
}

// A mint that returns after a reset has a token of the old key.
func TestKaiStoresNoTokenOfAnOldGeneration(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, tenant := handleFor(t, api, db)
	call := tenant.kai.newCall(tenant.id, askCapability)
	mint := func(context.Context, operation, tokenKey) (string, []string, *handleFailure) {
		client.SetAPIKey("new-key-of-the-client")
		return "kzt_v1.old", nil, nil
	}
	token, failure := client.http.tenantToken(background, call.op, call.key, mint, call.secrets.add)
	if token != nil || failure == nil || codeOf(failure.local) != "CLIENT_RECONFIGURED" {
		t.Errorf("token %v, failure %+v", token, failure)
	}
	if stored := len(client.http.tokens.entries); stored != 0 {
		t.Errorf("%d tokens are in the cache of the new generation", stored)
	}
	wantCompleted(t, "the next question", await(t, "its answer", ask(tenant)))
	if bearers := api.bearers("ask"); !reflect.DeepEqual(bearers, []string{"kzt_v1.token-1"}) {
		t.Errorf("the question has the tokens %q", bearers)
	}
}

func TestKaiRefusedTokenIsNoFallbackOfItsRefresh(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	refused, minted := make(chan struct{}), make(chan struct{})
	api.answer = func(request sentRequest, count int) answer {
		switch {
		case request.route == "mint" && count == 2:
			return answer{status: 503, body: "{}", after: minted}
		case request.route == "ask" && count == 1:
			return answer{status: 401, body: "{}", after: refused}
		}
		return answer{}
	}
	client, tenant := handleFor(t, api, db)
	clock := useClock(client)
	first := ask(tenant)
	eventually(t, "the question", func() bool { return len(api.requests("ask")) == 1 })
	clock.set(245 * time.Second)
	second := ask(tenant) // refreshes the token that the first call has sent
	eventually(t, "the refresh", func() bool { return len(api.requests("mint")) == 2 })
	joined := clock.reads.Load() + 1
	close(refused)
	eventually(t, "the join of the first call", func() bool { return clock.reads.Load() == joined })
	close(minted)
	for name, running := range map[string]<-chan outcome{"the first call": first, "the second call": second} {
		got := await(t, name, running)
		if failed, ok := got.err.(*KaizenError); !ok || failed.Status != 503 || got.result != nil {
			t.Errorf("%s: %v, %v, want the 503 of the mint", name, got.result, got.err)
		}
	}
	api.wantSent(t, 2, 1)
	db.wantTaken(t, 0)
}

// The life of a token is checked again right before it is sent, and once its mint ends.
func TestKaiTokenLifetime(t *testing.T) {
	for name, late := range map[string]int64{"while the mint was open": 3, "before the request": 4, "before the request, from the cache": 6} {
		api, db := newFakeAPI(t), &countingDB{}
		client, tenant := handleFor(t, api, db)
		reads, start := int64(0), time.Now()
		client.http.tokens.now = func() time.Time {
			if reads++; reads >= late { // two reads to start a mint, one at its end, one before each request
				return start.Add(289 * time.Second)
			}
			return start
		}
		if late == 6 {
			wantCompleted(t, "the first question", await(t, "its answer", ask(tenant)))
		}
		got := await(t, "the end", ask(tenant))
		wantCode(t, name, got, "TOKEN_LIFETIME")
		if got.err.Error() != readContract().Local["TOKEN_LIFETIME"] {
			t.Errorf("%s: %v", name, got.err)
		}
		api.wantSent(t, 1, int(late/6))
	}
}

// slowStart is the context of a call. send derives the context of the request from it, and
// asks for its deadline then: after the call got its token, and before the admission.
type slowStart struct {
	context.Context
	passes func()
}

func (s slowStart) Deadline() (time.Time, bool) { s.passes(); return s.Context.Deadline() }

func TestKaiTokenDiesBeforeTheAdmission(t *testing.T) {
	for route, call := range methods {
		for _, cached := range []int{0, 1} {
			api, db, sent := newFakeAPI(t), &countingDB{}, atomic.Int32{}
			client, tenant := handleFor(t, api, db)
			client.http.httpClient.Transport = sdkTransport{next: roundTripper(func(request *http.Request) (*http.Response, error) {
				sent.Add(1)
				return http.DefaultTransport.RoundTrip(request)
			})}
			clock := useClock(client)
			for i := 0; i < cached; i++ {
				result, err := call(background, tenant)
				wantCompleted(t, "the call before", outcome{result, err})
			}
			result, err := call(slowStart{background, func() { clock.set(289 * time.Second) }}, tenant)
			wantCode(t, route, outcome{result, err}, "TOKEN_LIFETIME")
			if got := int(sent.Load()); got != 1+cached || len(api.requests(route)) != cached {
				t.Errorf("%s: %d requests reached the transport, want %d", route, got, 1+cached)
			}
			db.wantTaken(t, cached)
		}
	}
}

// encoding/json binds a name that differs in its case. The other SDKs do not see such a
// member, and the handle does not take it for the one of the contract.
func TestKaiReadsExactNames(t *testing.T) {
	good := readContract().Replies.Ask["postgres"]
	sqlText := readContract().Values.SQL
	for name, tc := range map[string]struct{ body, want string }{
		"SQL alone":      {asJSON(changed(good, map[string]any{"result": map[string]any{"SQL": sqlText}}, nil)), "The completed reply does not match this request: sql"},
		"SQL after sql":  {strings.Replace(asJSON(good), asJSON(sqlText), asJSON(sqlText)+`,"SQL":"SELECT 2"`, 1), "The completed reply does not match this request: sql"},
		"another error":  {asJSON(changed(good, map[string]any{"result": map[string]any{"sql": sqlText, "Error": "x"}}, nil)), "interactive query completed response must not include error"},
		"another token":  {strings.Replace(clarificationBody, `"question"`, `"ClarificationToken":"kzc_v1.ooo.ooo","question"`, 1), unknownReply().Error()},
		"another option": {strings.Replace(clarificationBody, `"id":"o1"`, `"id":"o1","ID":"o3"`, 1), unknownReply().Error()},
	} {
		api, db := newFakeAPI(t), &countingDB{}
		_, tenant := handleFor(t, api, db)
		api.answer = func(request sentRequest, _ int) answer {
			if request.route == "mint" {
				return answer{}
			}
			return answer{body: tc.body}
		}
		result, err := tenant.Ask(background, "q", KaiAskOptions{Clarifications: AkumaClarificationsStateless})
		wantCode(t, name, outcome{result, err}, "INVALID_RESPONSE")
		if err != nil && err.Error() != tc.want {
			t.Errorf("%s: %v, want %s, for %s", name, err, tc.want, tc.body)
		}
		db.wantTaken(t, 0)
	}
}

// answering is a handle whose API answers a route with the good reply after one change of
// its text.
func answering(t *testing.T, api *fakeAPI, db *countingDB, route, old, now string) (*Client, *KaiTenant) {
	t.Helper()
	good := map[string]map[string]map[string]any{"ask": readContract().Replies.Ask, "guard": readContract().Replies.Guard}[route]
	body := strings.Replace(asJSON(good["postgres"]), old, now, 1)
	if !json.Valid([]byte(body)) || !strings.Contains(body, now) {
		t.Fatalf("no such reply: %s", body)
	}
	api.answer = func(request sentRequest, _ int) answer {
		if request.route == route {
			return answer{body: body}
		}
		return answer{}
	}
	return handleFor(t, api, db)
}

// A decoded struct shows neither a null nor what another spelling of the name has replaced.
func TestKaiReadsTheRawErrorMember(t *testing.T) {
	sqlText := asJSON(readContract().Values.SQL)
	for member, want := range map[string]string{
		`,"error":""`:                 "accepted",
		`,"error":null`:               "handle",
		`,"ERROR":""`:                 "handle",
		`,"Error":null`:               "handle",
		`,"error":"bad","ERROR":""`:   "handle",
		`,"error":"","ERROR":""`:      "handle",
		`,"error":"bad","error":null`: "parser",
		`,"error":" "`:                "parser",
		`,"error":"bad"`:              "parser",
		`,"error":7`:                  "parser",
		`,"error":false`:              "parser",
		`,"error":{}`:                 "parser",
		`,"error":[]`:                 "parser",
	} {
		eachMethod(t, func(t *testing.T, route string, call func(tenant *KaiTenant) (*KaiResult, error)) {
			api, db := newFakeAPI(t), &countingDB{}
			_, tenant := answering(t, api, db, route, sqlText, sqlText+member)
			result, err := call(tenant)
			if want == "accepted" {
				wantCompleted(t, member, outcome{result, err})
				db.wantTaken(t, 1)
				return
			}
			wantCode(t, member, outcome{result, err}, "INVALID_RESPONSE")
			if message := mismatch("completed", "error member").Error(); want == "handle" && err != nil && err.Error() != message {
				t.Errorf("%s: %v, want %s", member, err, message)
			}
			db.wantTaken(t, 0)
		})
	}
}

// A null leaves a field as it is, and an object or a list that is there twice is decoded
// into the same fields. So the summary that the caller gets can have a text which the
// last members do not show.
func TestKaiScopeSummaryHasNoHiddenSecret(t *testing.T) {
	const secret = "opaqueCanaryOfTheClient" // it has no shape, so the registry alone knows it
	const filter = `"filters":[{"kind":"enum","appliesTo":"all_rows","table":"app.orders","column":"state",%s}]`
	for _, tc := range []struct{ old, now string }{
		{`"reads":[]`, `"reads":[{"table":"%s","table":null,"role":"source","instances":1}]`},
		{`"reads":[]`, `"reads":[{"table":"app.orders","role":"%s","role":null,"instances":1}]`},
		{`"reads":[]`, `"reads":[{"table":"%s"}],"reads":[{"role":"source","instances":1}]`},
		{`"text"`, `"tenant":{"state":"%s","state":null,"rls":false},"text"`},
		{`"text"`, `"tenant":{"state":"%s"},"tenant":{"rls":false},"text"`},
		{`"text"`, `"timezone":"%s","timezone":null,"text"`},
		{`"filters":[]`, fmt.Sprintf(filter, `"operator":"%s","operator":null`)},
		{`"filters":[]`, fmt.Sprintf(filter, `"values":[{"type":"string","literal":"%s"}],"values":[{"code":"1","label":"Paid"}]`)},
		{`"filters":[]`, fmt.Sprintf(filter, `"period":{"name":"%s","name":null,"count":1,"unit":"day"}`)},
	} {
		eachMethod(t, func(t *testing.T, route string, call func(tenant *KaiTenant) (*KaiResult, error)) {
			for text, want := range map[string]string{"a harmless text": "", secret: "scope summary"} {
				api, db := newFakeAPI(t), &countingDB{}
				client, tenant := answering(t, api, db, route, tc.old, fmt.Sprintf(tc.now, text))
				client.SetAPIKey(secret)
				result, err := call(tenant)
				if want == "" {
					wantCompleted(t, tc.now, outcome{result, err})
					db.wantTaken(t, 1)
					continue
				}
				wantCode(t, tc.now, outcome{result, err}, "INVALID_RESPONSE")
				if err != nil && err.Error() != mismatch("completed", want).Error() {
					t.Errorf("%s: %v", tc.now, err)
				}
				db.wantTaken(t, 0)
			}
		})
	}
}

func TestKaiCanceledWaiterLeavesTheMint(t *testing.T) {
	api, db, release := newFakeAPI(t), &countingDB{}, make(chan struct{})
	client, tenant := handleFor(t, api, db)
	clock := useClock(client)
	api.answer = func(request sentRequest, _ int) answer {
		if request.route == "mint" {
			return answer{after: release}
		}
		return answer{}
	}
	first, cancelFirst := context.WithCancel(background)
	second, cancelSecond := context.WithTimeout(background, 50*time.Millisecond)
	defer cancelSecond()
	starter := started(func() (*KaiResult, error) { return tenant.Ask(first, "q") }) // the flight is not its own
	eventually(t, "the mint", func() bool { return len(api.requests("mint")) == 1 })
	waiter, stays := started(func() (*KaiResult, error) { return tenant.Ask(second, "q") }), ask(tenant)
	eventually(t, "the last caller", func() bool { return clock.reads.Load() == 4 })
	cancelFirst()
	if got := await(t, "the end of the first", starter); got.err != context.Canceled {
		t.Errorf("the first caller: %v", got.err)
	}
	if got := await(t, "the end of the second", waiter); got.err != context.DeadlineExceeded {
		t.Errorf("the second caller: %v", got.err)
	}
	close(release)
	wantCompleted(t, "the caller that stayed", await(t, "its answer", stays))
	api.wantSent(t, 1, 1)
	db.wantTaken(t, 1)
}

func TestKaiCanceledQuestion(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	_, tenant := handleFor(t, api, db)
	api.answer = func(request sentRequest, _ int) answer {
		if request.route == "ask" {
			return answer{after: make(chan struct{})}
		}
		return answer{}
	}
	ctx, cancel := context.WithCancel(background)
	question := started(func() (*KaiResult, error) { return tenant.Ask(ctx, "q") })
	eventually(t, "the question", func() bool { return len(api.requests("ask")) == 1 })
	cancel()
	if got := await(t, "its end", question); got.result != nil || got.err != context.Canceled {
		t.Errorf("%v, %v", got.result, got.err)
	}
	eventually(t, "the end of the connection", func() bool { return api.gone.Load() == 1 })
	db.wantTaken(t, 0)
}

// The bound of the open mints, on a real listener and through the real transport.

// saturate starts a question for each of 256 new tenants, and returns when the API or the
// transport has all of their mints.
func saturate(t *testing.T, kai *Kai, arrived func() int) []<-chan outcome {
	t.Helper()
	before, calls := arrived(), make([]<-chan outcome, maxPendingMints)
	for i := range calls {
		calls[i] = ask(tenantOf(t, kai, fmt.Sprintf("held%d", i)))
		if (i+1)%64 == 0 { // below the accept backlog of the listener
			eventually(t, "a group of mints", func() bool { return arrived() == before+i+1 })
		}
	}
	return calls
}

// letGo releases 256 held requests in groups below the accept backlog, and returns what
// the calls returned.
func letGo(t *testing.T, release chan<- struct{}, calls []<-chan outcome, settled func(released int) bool) (got []outcome) {
	t.Helper()
	for released := 64; released <= maxPendingMints; released += 64 {
		for range [64]int{} {
			release <- struct{}{}
		}
		released := released
		eventually(t, "the end of a group", func() bool { return settled(released) })
	}
	for _, call := range calls {
		got = append(got, await(t, "the end of a call", call))
	}
	return got
}

func TestKaiPendingMintBound(t *testing.T) {
	api, db, release := newFakeAPI(t), &countingDB{}, make(chan struct{}, maxPendingMints)
	client, _ := handleFor(t, api, db)
	kai, clock := kaiFor(t, client, db, "postgres"), useClock(client)
	api.answer = func(request sentRequest, count int) answer {
		if request.route == "mint" && count > 1 {
			return answer{after: release}
		}
		return answer{}
	}
	cached := tenantOf(t, kai, "cached")
	wantCompleted(t, "the first question", await(t, "its answer", ask(cached)))
	clock.set(239 * time.Second) // past the refresh time of that token

	calls := saturate(t, kai, func() int { return len(api.requests("mint")) })
	if got := unresolved(client); got != maxPendingMints {
		t.Fatalf("%d mints are open", got)
	}
	wantCode(t, "caller 257", await(t, "its end", ask(tenantOf(t, kai, "new"))), "TOKEN_MINT_BUSY")
	wantCompleted(t, "a tenant with a usable token", await(t, "its answer", ask(cached)))
	guard := started(func() (*KaiResult, error) { return cached.Guard(background, "SELECT 1") })
	wantCode(t, "a guard has no token yet", await(t, "its end", guard), "TOKEN_MINT_BUSY")
	// One more caller of a tenant whose mint is open joins it.
	joined := ask(tenantOf(t, kai, "held0"))
	clock.set(289 * time.Second)
	wantCode(t, "a token in the dead zone", await(t, "its end", ask(cached)), "TOKEN_MINT_BUSY")
	api.wantSent(t, 1+maxPendingMints, 2)

	for _, got := range letGo(t, release, append(calls, joined), func(released int) bool { return len(api.requests("ask")) >= 2+released }) {
		wantCompleted(t, "a held caller", got)
	}
	release <- struct{}{}
	wantCompleted(t, "a new tenant", await(t, "its answer", ask(tenantOf(t, kai, "new"))))
	if got := unresolved(client); got != 0 {
		t.Errorf("%d mints are open at the end", got)
	}
}

func TestKaiResetUnderSaturation(t *testing.T) {
	old, now, db := newFakeAPI(t), newFakeAPI(t), &countingDB{}
	client, _ := handleFor(t, old, db)
	kai := kaiFor(t, client, db, "postgres")
	old.answer = func(sentRequest, int) answer { return answer{after: make(chan struct{})} }
	calls := saturate(t, kai, func() int { return len(old.requests("mint")) })
	client.SetBaseURL(now.url)
	for _, call := range calls {
		wantCode(t, "a caller of the old generation", await(t, "its end", call), "CLIENT_RECONFIGURED")
	}
	eventually(t, "the end of every connection", func() bool { return old.gone.Load() == maxPendingMints })
	eventually(t, "room", func() bool { return unresolved(client) == 0 })
	wantCompleted(t, "a caller of the new generation", await(t, "its answer", ask(tenantOf(t, kai, "held0"))))
	old.wantSent(t, maxPendingMints, 0)
	now.wantSent(t, 1, 1)
	db.wantTaken(t, 1)
}

func TestKaiResetWithATransportThatIgnoresIt(t *testing.T) {
	api, db, transport := newFakeAPI(t), &countingDB{}, newStoppedTransport("mint")
	transport.ignoreCancel = true
	client, _ := handleFor(t, api, db)
	client.http.httpClient.Transport = sdkTransport{next: transport}
	kai := kaiFor(t, client, db, "postgres")
	calls := saturate(t, kai, func() int { return len(transport.arrived) })
	client.SetAPIKey("new-key-of-the-client")
	for range calls {
		await(t, "the cancellation", transport.canceled)
	}
	next := func(i int) *KaiTenant { return tenantOf(t, kai, fmt.Sprintf("held%d", i)) }
	for i := 0; i < 3; i++ {
		if got := unresolved(client); got != maxPendingMints {
			t.Fatalf("%d mints are open, want %d", got, maxPendingMints)
		}
		wantCode(t, "a caller without room", await(t, "its end", ask(next(i))), "TOKEN_MINT_BUSY")
		transport.release <- struct{}{} // one old request answers, and one new mint has room
		eventually(t, "room for one", func() bool { return unresolved(client) == maxPendingMints-1 })
		calls = append(calls, ask(next(i)))
		eventually(t, "the new mint", func() bool { return unresolved(client) == maxPendingMints })
	}
	// Three of the 256 have answered, or the new mints have in their place.
	for range [3]int{} {
		transport.release <- struct{}{}
	}
	for i, got := range letGo(t, transport.release, calls, func(released int) bool { return unresolved(client) <= maxPendingMints-released }) {
		if i < maxPendingMints {
			wantCode(t, "a caller of the old generation", got, "CLIENT_RECONFIGURED")
		} else {
			wantCompleted(t, "a caller of the new generation", got)
		}
	}
	eventually(t, "the end of the old mints", func() bool { return unresolved(client) == 0 })
	// Every old reply was a good one, and none was stored or used.
	oldTokens := map[string]bool{}
	for i, mint := range api.requests("mint") {
		if mint.bearer == readContract().Values.Key {
			oldTokens[fmt.Sprintf("kzt_v1.token-%d", i+1)] = true
		}
	}
	for _, bearer := range api.bearers("ask") {
		if oldTokens[bearer] {
			t.Errorf("a question was sent with %s of the old generation", bearer)
		}
	}
	if len(oldTokens) != maxPendingMints || len(client.http.tokens.entries) != 3 {
		t.Errorf("%d old tokens, %d entries", len(oldTokens), len(client.http.tokens.entries))
	}
	db.wantTaken(t, 3)
}

// The admission.

func TestKaiResetBeforeTheAdmission(t *testing.T) {
	api, db, transport := newFakeAPI(t), &countingDB{}, newStoppedTransport("mint", "ask", "guard")
	client, _ := handleFor(t, api, db)
	client.http.httpClient.Transport = sdkTransport{next: transport}
	kai := kaiFor(t, client, db, "postgres")
	call := kai.newCall("org_acme", askCapability)
	client.SetAPIKey("new-key-of-the-client")
	for _, route := range []string{akumaInteractivePath, akumaVerifyPath, "/v1/akuma/sources/s/tenant-tokens"} {
		request := handleRequest{op: call.op, bearer: "kzt_v1.token", path: route, payload: map[string]string{}}
		body, failure := request.send(background, func(string) {})
		if body != nil || failure == nil || codeOf(failure.local) != "CLIENT_RECONFIGURED" {
			t.Errorf("%s: %s, %+v", route, body, failure)
		}
	}
	if _, _, failure := kai.mintToken(background, call.op, call.key); failure == nil || codeOf(failure.local) != "CLIENT_RECONFIGURED" {
		t.Errorf("a mint: %+v", failure)
	}
	if _, failure := client.http.tenantToken(background, call.op, call.key, kai.mintToken, call.secrets.add); failure == nil || codeOf(failure.local) != "CLIENT_RECONFIGURED" {
		t.Errorf("a token: %+v", failure)
	}
	if len(transport.arrived) != 0 || len(api.sent) != 0 || unresolved(client) != 0 {
		t.Errorf("%d requests reached the transport", len(transport.arrived))
	}
}

func TestKaiResetAfterTheAdmission(t *testing.T) {
	resets := map[string]func(client *Client, other *fakeAPI){
		"key":      func(client *Client, _ *fakeAPI) { client.SetAPIKey("new-key-of-the-client") },
		"base URL": func(client *Client, other *fakeAPI) { client.SetBaseURL(other.url) },
	}
	for name, reset := range resets {
		eachMethod(t, func(t *testing.T, route string, call func(tenant *KaiTenant) (*KaiResult, error)) {
			api, other, db, transport := newFakeAPI(t), newFakeAPI(t), &countingDB{}, newStoppedTransport(route)
			client, tenant := handleFor(t, api, db)
			client.http.httpClient.Transport = sdkTransport{next: transport}
			running := started(func() (*KaiResult, error) { return call(tenant) })
			await(t, "the admission", transport.arrived)
			reset(client, other)
			transport.release <- struct{}{}
			got := await(t, "the end of the call", running)
			wantCode(t, name, got, "CLIENT_RECONFIGURED")
			if bearers := api.bearers(route); !reflect.DeepEqual(bearers, []string{"kzt_v1.token-1"}) || len(other.sent) != 0 {
				t.Errorf("sent with %q, and %d requests to the new address", bearers, len(other.sent))
			}
			db.wantTaken(t, 0)
		})
		for _, ignores := range []bool{false, true} {
			t.Run(fmt.Sprintf("a mint, %s, ignored %t", name, ignores), func(t *testing.T) {
				api, other, db, transport := newFakeAPI(t), newFakeAPI(t), &countingDB{}, newStoppedTransport("mint")
				transport.ignoreCancel = ignores
				client, tenant := handleFor(t, api, db)
				client.http.httpClient.Transport = sdkTransport{next: transport}
				running := ask(tenant)
				await(t, "the admission", transport.arrived)
				reset(client, other)
				await(t, "the cancellation", transport.canceled)
				if got := unresolved(client); ignores && got != 1 {
					t.Errorf("%d mints are open", got)
				}
				transport.release <- struct{}{}
				wantCode(t, name, await(t, "the end of the call", running), "CLIENT_RECONFIGURED")
				eventually(t, "the settlement", func() bool { return unresolved(client) == 0 })
				sent := api.bearers("mint")
				if ignores && !reflect.DeepEqual(sent, []string{readContract().Values.Key}) || !ignores && len(sent) != 0 || len(other.sent) != 0 {
					t.Errorf("mints %q, and %d requests to the new address", sent, len(other.sent))
				}
				if len(client.http.tokens.entries) != 0 || len(api.requests("ask")) != 0 {
					t.Error("the token of the old generation was stored or used")
				}
				db.wantTaken(t, 0)
			})
		}
	}
}

// The deadline.

// trickle writes the first part at once and then one byte of the rest every 200 ms,
// until the client closes the connection.
func trickle(first, rest string) func(conn net.Conn) {
	return func(conn net.Conn) {
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			_, _ = io.Copy(io.Discard, conn)
		}()
		_, _ = io.WriteString(conn, first)
		for i := 0; ; i++ {
			select {
			case <-closed:
				return
			case <-time.After(200 * time.Millisecond):
				_, _ = conn.Write([]byte{rest[i%len(rest)]})
			}
		}
	}
}

func TestKaiDeadline(t *testing.T) {
	const block = "HTTP/1.1 %d X\r\nContent-Type: application/json\r\nContent-Length: 1000\r\nX-Request-ID: req-1\r\n\r\n{"
	for _, tc := range []struct {
		name, route string
		raw         func(conn net.Conn)
		old         bool   // a usable old token is cached
		want        string // the code, or completed, or the message of the refusal
	}{
		{"a 403 with a slow body", "mint", trickle(fmt.Sprintf(block, 403), " "), true, "Minting a tenant token failed with HTTP status 403."},
		{"a 403 with slow headers", "mint", trickle("HTTP/1.1 403 X\r\n", "X-A: b\r\n"), true, "completed"},
		{"a 403 with slow headers and no old token", "mint", trickle("HTTP/1.1 403 X\r\n", "X-A: b\r\n"), false, "TIMEOUT"},
		{"a 200 with a slow body", "mint", trickle(fmt.Sprintf(block, 200), " "), true, "completed"},
		{"a 200 with a slow body and no old token", "mint", trickle(fmt.Sprintf(block, 200), " "), false, "TIMEOUT"},
		{"a question with a slow body", "ask", trickle(fmt.Sprintf(block, 200), " "), true, "TIMEOUT"},
		{"a question with a slow 400", "ask", trickle(fmt.Sprintf(block, 400), " "), true, "TIMEOUT"},
		{"a question with slow headers", "ask", trickle("HTTP/1.1 200 X\r\n", "X-A: b\r\n"), true, "TIMEOUT"},
	} {
		tc := tc // go.mod says go 1.21
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, db, slow := newFakeAPI(t), &countingDB{}, atomic.Bool{}
			client, tenant := handleFor(t, api, db)
			client.http.httpClient.Timeout = time.Second
			clock := useClock(client)
			api.answer = func(request sentRequest, _ int) answer {
				if request.route == tc.route && slow.Load() {
					return answer{raw: tc.raw}
				}
				return answer{}
			}
			if tc.old {
				wantCompleted(t, "the first question", await(t, "its answer", ask(tenant)))
				clock.set(239 * time.Second)
			}
			slow.Store(true)
			got := await(t, "the end at the limit", ask(tenant))
			failed, _ := got.err.(*KaizenError)
			switch {
			case tc.want == "completed":
				wantCompleted(t, "a question with the old token", got)
			case tc.want == "TIMEOUT":
				wantCode(t, tc.name, got, "TIMEOUT")
				if failed != nil && (failed.Status != 0 || failed.RequestID != "" || failed.Data != nil) {
					t.Errorf("the timeout names %+v", failed)
				}
			case failed == nil || failed.Message != tc.want || failed.Status != 403 || failed.RequestID != "req-1" || failed.Code != "" || failed.Data != nil:
				t.Errorf("%v, %#v", got.result, got.err)
			}
			eventually(t, "the end of the connection", func() bool { return api.gone.Load() == 1 })
			eventually(t, "the settlement", func() bool { return unresolved(client) == 0 })
			slow.Store(false)
			wantCompleted(t, "the next question", await(t, "its answer", ask(tenant)))
		})
	}
}

// A request that the transport does not give up keeps its place after the deadline.
func TestKaiSettlesAfterTheDeadline(t *testing.T) {
	good := func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		fmt.Fprint(recorder, goodMint("kzt_v1.late"))
		return recorder.Result(), nil
	}
	for name, reply := range map[string]func(request *http.Request) (*http.Response, error){
		"gives up late":    func(request *http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded },
		"swallows the end": good,
	} {
		t.Run(name, func(t *testing.T) {
			api, db, transport := newFakeAPI(t), &countingDB{}, newStoppedTransport("mint")
			transport.ignoreCancel, transport.reply = true, reply
			client, _ := handleFor(t, api, db)
			client.http.httpClient.Transport = sdkTransport{next: transport}
			client.http.httpClient.Timeout = 500 * time.Millisecond
			kai := kaiFor(t, client, db, "postgres")
			calls := saturate(t, kai, func() int { return len(transport.arrived) })
			for range calls {
				await(t, "the cancellation", transport.canceled)
			}
			if len(calls[0]) != 0 || unresolved(client) != maxPendingMints {
				t.Error("a call returned before its request had settled")
			}
			wantCode(t, "a caller of a new tenant", await(t, "its end", ask(tenantOf(t, kai, "new"))), "TOKEN_MINT_BUSY")
			close(transport.release)
			for _, call := range calls {
				wantCode(t, "a held caller", await(t, "its end", call), "TIMEOUT")
			}
			if unresolved(client) != 0 || len(client.http.tokens.entries) != 0 || len(api.sent) != 0 {
				t.Errorf("%d mints open, %d tokens stored, %d requests", unresolved(client), len(client.http.tokens.entries), len(api.sent))
			}
		})
	}
}

// A status that comes after the deadline was not observed: a late 401 evicts no token, and
// a late 403 is no refusal of the mint.
func TestKaiDoesNotSeeALateStatus(t *testing.T) {
	late := func(status int) func(*http.Request) (*http.Response, error) {
		return func(*http.Request) (*http.Response, error) {
			recorder := httptest.NewRecorder()
			recorder.WriteHeader(status)
			fmt.Fprint(recorder, "{}")
			return recorder.Result(), nil
		}
	}
	for route, status := range map[string]int{"ask": 401, "mint": 403} {
		api, db, transport := newFakeAPI(t), &countingDB{}, newStoppedTransport(route)
		transport.ignoreCancel, transport.reply = true, late(status)
		client, tenant := handleFor(t, api, db)
		client.http.httpClient.Transport = sdkTransport{next: transport}
		client.http.httpClient.Timeout = 500 * time.Millisecond
		running := ask(tenant)
		await(t, "the cancellation", transport.canceled)
		transport.release <- struct{}{}
		got := await(t, "its end", running)
		wantCode(t, fmt.Sprintf("a late %d", status), got, "TIMEOUT")
		if failed, ok := got.err.(*KaizenError); ok && failed.Status != 0 {
			t.Errorf("the timeout has the status %d", failed.Status)
		}
		if kept := len(client.http.tokens.entries); kept != len(api.requests("mint")) {
			t.Errorf("%d tokens after a late %d of %s", kept, status, route)
		}
		if route == "ask" && len(transport.arrived) != 1 {
			t.Errorf("the question was sent %d times", len(transport.arrived))
		}
		db.wantTaken(t, 0)
	}
}

// The reset.

func TestKaiResetDuringTheRequest(t *testing.T) {
	replies := readContract().Replies.Ask["postgres"]
	for name, reply := range map[string]answer{
		"a completed reply": {}, "a refused one": {status: 400, body: `{"error":"x"}`}, "a 401": {status: 401, body: "{}"}, "a 503": {status: 503, body: "{}"},
		"an abstention":  {body: `{"status":"abstained","code":"model_abstained"}`},
		"no proof":       {body: asJSON(changed(replies, nil, []string{"scopeSummary"}))},
		"a short secret": {status: 401, body: `{"clarification":{"clarificationToken":"short"}}`},
		"a broken body":  {status: 200, body: "{}{}", cut: "interrupted"},
	} {
		eachMethod(t, func(t *testing.T, route string, call func(tenant *KaiTenant) (*KaiResult, error)) {
			api, db := newFakeAPI(t), &countingDB{}
			client, tenant := handleFor(t, api, db)
			api.answer = func(request sentRequest, _ int) answer {
				if request.route == "mint" {
					return answer{}
				}
				client.SetAPIKey("new-key-of-the-client")
				return reply
			}
			result, err := call(tenant)
			wantCode(t, name, outcome{result, err}, "CLIENT_RECONFIGURED")
			if mints, sent := len(api.requests("mint")), len(api.requests(route)); mints != 1 || sent != 1 {
				t.Errorf("%s: %d mints and %d requests", name, mints, sent)
			}
			db.wantTaken(t, 0)
		})
	}
}

func TestKaiResetDuringTheMint(t *testing.T) {
	old, now, db := newFakeAPI(t), newFakeAPI(t), &countingDB{}
	client, tenant := handleFor(t, old, db)
	old.answer = func(sentRequest, int) answer { return answer{after: make(chan struct{})} }
	first, second := ask(tenant), ask(tenant)
	eventually(t, "the mint", func() bool { return len(old.requests("mint")) == 1 })
	client.SetBaseURL(now.url)
	client.SetAPIKey("new-key-of-the-client")
	wantCode(t, "the first caller", await(t, "its end", first), "CLIENT_RECONFIGURED")
	wantCode(t, "the second caller", await(t, "its end", second), "CLIENT_RECONFIGURED")
	wantCompleted(t, "the next question", await(t, "its answer", ask(tenant)))
	if bearers := now.bearers("mint"); !reflect.DeepEqual(bearers, []string{"new-key-of-the-client"}) {
		t.Errorf("the new mint has the keys %q", bearers)
	}
	old.wantSent(t, 1, 0)
}

func TestKaiResetAroundTheCheckout(t *testing.T) {
	refused := errors.New("the pool is closed")
	for _, dialect := range []string{"postgres", "mysql"} {
		for _, tc := range []struct {
			name string
			fail error
		}{{"a checkout that succeeds", nil}, {"a checkout that fails", refused}} {
			api, db := newFakeAPI(t), &countingDB{}
			api.answer = func(request sentRequest, count int) answer { return answer{body: goodReply(request, count, dialect)} }
			client := clientFor(api)
			tenant := tenantOf(t, kaiFor(t, client, db, dialect), "org_acme")
			db.onConnect = func() error { client.SetAPIKey("new-key-of-the-client"); return tc.fail }
			wantCode(t, dialect+", "+tc.name, await(t, "its end", ask(tenant)), "CLIENT_RECONFIGURED")
			if taken, used := db.taken(); taken != 1 || used != 0 || tc.fail == nil && !db.conns[0].closed.Load() {
				t.Errorf("%s, %s: %d taken, %d used", dialect, tc.name, taken, used)
			}
		}

		// Work that has begun is finished.
		api, db := newFakeAPI(t), &countingDB{}
		api.answer = func(request sentRequest, count int) answer { return answer{body: goodReply(request, count, dialect)} }
		client := clientFor(api)
		tenant := tenantOf(t, kaiFor(t, client, db, dialect), "org_acme")
		first := "begin"
		if dialect == "mysql" {
			first = "SELECT VERSION()"
		}
		db.onBegin = func(*countedConn) error { client.SetAPIKey("new-key-of-the-client"); return nil }
		if dialect == "mysql" {
			db.onConnect = func() error {
				// The first statement of MySQL, which has no hook of its own.
				db.conns[0].onRead = func() { client.SetAPIKey("new-key-of-the-client") }
				return nil
			}
		}
		wantCompleted(t, "a reset after "+first, await(t, "its answer", ask(tenant)))
		if client.http.tokens.generation == 0 {
			t.Errorf("%s: no reset", dialect)
		}
		db.wantTaken(t, 1)
	}
}

// A connection that the server has closed ends its turn, and the gate runs again.
func TestKaiResetBetweenStaleConnections(t *testing.T) {
	for _, reset := range []bool{false, true} {
		api, db := newFakeAPI(t), &countingDB{idle: true}
		client := clientFor(api)
		pool := db.open(t)
		pool.SetMaxIdleConns(3)
		kai, err := NewKai(client, KaiConfig{SourceID: readContract().Values.Source, Dialect: "postgres", DB: pool})
		if err != nil {
			t.Fatal(err)
		}
		var held []*sql.Conn
		for range [3]int{} {
			conn, err := pool.Conn(background)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, conn)
		}
		for _, conn := range held {
			_ = conn.Close()
		}
		stale := 0
		db.reused.Store(0)
		db.onBegin = func(conn *countedConn) error {
			if conn.number > 3 {
				return nil
			}
			if stale++; reset {
				client.SetAPIKey("new-key-of-the-client")
			}
			return driver.ErrBadConn
		}
		got := await(t, "the end", ask(tenantOf(t, kai, "org_acme")))
		if taken, _ := db.taken(); reset {
			wantCode(t, "a reset between two turns", got, "CLIENT_RECONFIGURED")
			// The gate stands before the pool too, so no second connection is taken.
			if stale != 1 || db.reused.Load() != 1 || taken != 3 || pool.Stats().InUse != 0 {
				t.Errorf("%d stale connections were used, %d taken, %d opened", stale, db.reused.Load(), taken)
			}
		} else {
			wantCompleted(t, "stale connections", got)
			if stale != 3 || db.reused.Load() != 3 || taken != 4 {
				t.Errorf("%d stale connections were used, %d taken, %d opened", stale, db.reused.Load(), taken)
			}
		}
	}
}

const clarificationBody = `{"status":"needs_clarification","clarification":{"kind":"tenant_stateless","clarificationToken":"kzc_v1.payload.signature",` +
	`"question":"Which date?","options":[{"id":"o1","label":"Created","ref":{"kind":"column","table":"app.orders","column":"created_at"}},` +
	`{"id":"o2","label":"Paid","ref":{"kind":"column","table":"app.orders","column":"paid_at"}}],"expiresAt":"2027-01-01T00:00:00Z"}}`

func clarify(t *testing.T, api *fakeAPI, tenant *KaiTenant) *KaiNeedsClarification {
	t.Helper()
	api.answer = func(request sentRequest, _ int) answer {
		if request.route == "ask" && request.body["clarifications"] != nil {
			return answer{body: clarificationBody}
		}
		return answer{}
	}
	result, err := tenant.Ask(background, "q", KaiAskOptions{Clarifications: AkumaClarificationsStateless})
	if err != nil || result.Status != KaiStatusNeedsClarification {
		t.Fatalf("%v, %v", result, err)
	}
	wantClean(t, "a clarification", outcome{result, nil}, "payload.signature")
	return result.NeedsClarification
}

func TestKaiAnswer(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, tenant := handleFor(t, api, db)
	asked := clarify(t, api, tenant)
	// What a caller does to the result changes nothing.
	asked.Options[0].ID, asked.Question = "other", "other"
	result, err := asked.Answer(background, "o1")
	wantCompleted(t, "an answer", outcome{result, err})
	sent := api.requests("ask")[1].body
	if want := map[string]any{"token": "kzc_v1.payload.signature", "optionId": "o1"}; !reflect.DeepEqual(sent["clarificationReply"], want) || sent["clarifications"] != nil || sent["prompt"] != "q" {
		t.Errorf("sent %v", sent)
	}
	refused, err := asked.Answer(background, "other")
	wantCode(t, "an option that was not offered", outcome{refused, err}, "INVALID_REQUEST")
	client.SetAPIKey("new-key-of-the-client")
	for _, option := range []string{"o1", "other"} {
		late, err := asked.Answer(background, option)
		wantCode(t, "an answer after a reset", outcome{late, err}, "CLIENT_RECONFIGURED")
	}
	api.wantSent(t, 1, 2)
	db.wantTaken(t, 1)
}

func TestKaiEvictsOnlyTheRefusedToken(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, tenant := handleFor(t, api, db)
	api.answer = func(request sentRequest, count int) answer {
		if request.route == "mint" {
			return answer{body: goodMint("kzt_v1.same")}
		}
		return answer{}
	}
	wantCompleted(t, "a question", await(t, "its answer", ask(tenant)))
	old := tenant.kai.newCall(tenant.id, askCapability)
	client.SetAPIKey(readContract().Values.Key)
	wantCompleted(t, "a question", await(t, "its answer", ask(tenant)))
	entry := client.http.tokens.cached(old.key)
	client.http.evict(old.op, entry) // the same text, for an older generation
	now := tenant.kai.newCall(tenant.id, askCapability).op
	client.http.evict(now, &tenantToken{key: old.key, token: "kzt_v1.other"})
	if client.http.tokens.cached(old.key) != entry {
		t.Error("a newer token was evicted")
	}
	client.http.evict(now, entry)
	if client.http.tokens.cached(old.key) != nil {
		t.Error("the refused token is still there")
	}
}

// Redirects.

func TestRedirectsAreRefused(t *testing.T) {
	const canary = "opaqueCanaryOfTheLocation"
	var followed atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer second.Close()
	// The CLI puts a transport of its own there, for the whole process.
	process, seen := http.DefaultTransport, []string{}
	http.DefaultTransport = roundTripper(func(request *http.Request) (*http.Response, error) {
		seen = append(seen, request.Method+" "+request.URL.Path[strings.Index(request.URL.Path, "/v1"):])
		return process.RoundTrip(request)
	})
	defer func() { http.DefaultTransport = process }()

	for _, status := range []int{300, 301, 302, 303, 304, 307, 308, 399} {
		for _, location := range []string{second.URL + "/" + canary, "/v1/" + canary, "http://[" + canary + "%zz", "://" + canary, ""} {
			what := fmt.Sprintf("%d to %q", status, location)
			redirect := answer{status: status, headers: map[string]string{"Location": location, "X-Request-ID": canary, "Retry-After": "7"}, body: canary}
			for _, refused := range []string{"mint", "ask", "guard"} {
				api, db := newFakeAPI(t), &countingDB{}
				_, tenant := handleFor(t, api, db)
				api.answer = func(request sentRequest, _ int) answer {
					if request.route == refused {
						return redirect
					}
					return answer{}
				}
				call := methods["ask"]
				if refused == "guard" {
					call = methods["guard"]
				}
				before := len(seen)
				result, err := call(background, tenant)
				got := outcome{result, err}
				wantCode(t, what, got, "INVALID_RESPONSE")
				wantClean(t, what, got, canary)
				if failed := err.(*KaizenError); failed.Status != 0 || failed.RequestID != "" || failed.Data != nil {
					t.Errorf("%s: %+v", what, failed)
				}
				if got := len(seen) - before; got != len(api.sent) || got == 0 {
					t.Errorf("%s: the process saw %d requests of %d", what, got, len(api.sent))
				}
				db.wantTaken(t, 0)
			}

			// Every other method of the SDK reports the status.
			api := newFakeAPI(t)
			api.answer = func(sentRequest, int) answer { return redirect }
			client := clientFor(api)
			for name, call := range map[string]func() error{
				"GET":    func() error { _, err := client.Akuma.ListSources(background); return err },
				"POST":   func() error { _, err := client.Akuma.Explain(background, "SELECT 1"); return err },
				"DELETE": func() error { return client.Akuma.DeleteTenantPolicy(background, "src") },
			} {
				err := call()
				failed, ok := err.(*KaizenError)
				if !ok || !reflect.DeepEqual(*failed, KaizenError{Message: failed.Message, Status: status}) || !strings.Contains(failed.Message, "redirect") {
					t.Errorf("%s of %s: %#v", name, what, err)
				}
				wantClean(t, what, outcome{nil, err}, canary)
			}
			if len(api.sent) != 3 {
				t.Errorf("%s: %d requests", what, len(api.sent))
			}
		}
	}
	if followed.Load() != 0 || len(seen) != 8*5*(1+2+2+3) {
		t.Errorf("%d requests followed a redirect, and the process saw %d requests", followed.Load(), len(seen))
	}
}

// A process can put its transport there after it has made the client.
func TestTheTransportOfTheProcessIsReadAtEachRequest(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, tenant := handleFor(t, api, db)
	process, seen := http.DefaultTransport, atomic.Int32{}
	http.DefaultTransport = roundTripper(func(request *http.Request) (*http.Response, error) {
		seen.Add(1)
		return process.RoundTrip(request)
	})
	defer func() { http.DefaultTransport = process }()
	wantCompleted(t, "a question", await(t, "its answer", ask(tenant)))
	_, _ = client.Akuma.ListSources(background)
	if got := seen.Load(); got != 3 || len(api.sent) != 3 {
		t.Errorf("the transport of the process saw %d of %d requests", got, len(api.sent))
	}
}

type roundTripper func(request *http.Request) (*http.Response, error)

func (r roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return r(request) }

// A body of a refused redirect is closed, or the connection leaks.
func TestRedirectBodyIsClosed(t *testing.T) {
	body := &closedBody{}
	_, err := sdkTransport{next: roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 302, Body: body}, nil
	})}.RoundTrip(httptest.NewRequest("GET", "http://x", nil))
	if refusedRedirect(err) == nil || !body.closed || body.read {
		t.Errorf("%v, closed %t, read %t", err, body.closed, body.read)
	}
}

type closedBody struct{ closed, read bool }

func (b *closedBody) Read([]byte) (int, error) { b.read = true; return 0, io.EOF }
func (b *closedBody) Close() error             { b.closed = true; return nil }

// What a caller can see.

func TestKaiNetworkErrors(t *testing.T) {
	const canary = "opaqueCanaryOfTheServer"
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for name, tc := range map[string]struct {
		raw  string // of a server that is not HTTP
		base string
		text string
	}{
		"a server that is not there":      {base: gone.URL, text: "connection refused"},
		"a reply that is no HTTP":         {raw: canary + " x\r\n\r\n"},
		"a status that is none":           {raw: "HTTP/1.1 " + canary + "\r\n\r\n"},
		"a header without a colon":        {raw: "HTTP/1.1 200 OK\r\n" + canary + "\r\n\r\n"},
		"a length that is none":           {raw: "HTTP/1.1 200 OK\r\nContent-Length: " + canary + "\r\n\r\n"},
		"a connection that closes unused": {raw: ""},
	} {
		t.Run(name, func(t *testing.T) {
			api, db := newFakeAPI(t), &countingDB{}
			api.answer = func(sentRequest, int) answer {
				return answer{raw: func(conn net.Conn) { _, _ = io.WriteString(conn, tc.raw) }}
			}
			client, tenant := handleFor(t, api, db)
			if tc.base != "" {
				client.SetBaseURL(tc.base)
			}
			got := await(t, "the end", ask(tenant))
			wantCode(t, name, got, "NETWORK")
			wantClean(t, name, got, canary)
			if !strings.Contains(got.err.Error(), tc.text) {
				t.Errorf("%v does not say %q", got.err, tc.text)
			}
		})
	}
}

func TestKaiPrintsNoSecret(t *testing.T) {
	api, db := newFakeAPI(t), &countingDB{}
	client, tenant := handleFor(t, api, db)
	result, err := tenant.Ask(background, "q")
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "a result", outcome{result, nil})
	asked := clarify(t, api, tenant)
	for _, text := range []string{fmt.Sprintf("%v %+v", client, client), fmt.Sprintf("%#v", client)} {
		if strings.Contains(text, readContract().Values.Key) || strings.Contains(text, "kzt_") {
			t.Errorf("the client shows %s", text)
		}
	}
	for _, value := range []any{tenant, tenant.kai, *result, *result.Completed, asked, *asked, KaiResult{}, KaiConfig{}} {
		for _, text := range shownTexts(value) {
			if found := shownShapes.FindString(text); found != "" {
				t.Errorf("%T shows %q: %s", value, found, text)
			}
		}
	}
	// A log line has the shape of a result and none of its rows.
	if text := result.String(); text != `kaizen.KaiResult{status: "completed", rowCount: 1, rowCap: 1000, truncation: "none"}` {
		t.Error(text)
	}
	if text := fmt.Sprintf("%+v", tenant); text != `kaizen.KaiTenant{tenantId: "org_acme"}` {
		t.Error(text)
	}
	if text := fmt.Sprintf("%#v", KaiResult{Status: KaiStatusAbstained, Abstained: &KaiAbstained{Code: "c", Hint: "h"}}); text != `kaizen.KaiResult{status: "abstained", code: "c", hint: "h"}` {
		t.Error(text)
	}
	if text := shownTexts(KaiAbstained{Code: "c", Hint: "h"})[1]; text != `kaizen.KaiAbstained{code: "c", hint: "h"}` {
		t.Error(text)
	}
	if text := fmt.Sprint((*Kai)(nil), (*KaiTenant)(nil), (*KaiResult)(nil)); text != "<nil> <nil> <nil>" {
		t.Error(text)
	}
	if text := fmt.Sprintf("%v", (&KaiRejected{HTTPStatus: 400, Message: "m"})); text != `kaizen.KaiRejected{httpStatus: 400, code: "", message: "m", requestId: ""}` {
		t.Error(text)
	}
}

// Stretches that overlap get one marker, and stretches that only touch get one each.
func TestRedactMergesStretches(t *testing.T) {
	const mark = redacted
	for name, tc := range map[string]struct {
		secrets    []string
		text, want string
	}{
		"an empty text":               {[]string{"abcdefgh"}, "", ""},
		"no secret":                   {nil, "plain text", "plain text"},
		"no match":                    {[]string{"abcdefgh"}, "abcdefg", "abcdefg"},
		"an empty secret":             {[]string{"", "abcdefgh"}, "x abcdefgh y", "x " + mark + " y"},
		"the whole text":              {[]string{"abcdefgh"}, "abcdefgh", mark},
		"both ends":                   {[]string{"abcdefgh"}, "abcdefgh and abcdefgh", mark + " and " + mark},
		"adjacent, one secret":        {[]string{"abcdefgh"}, "<abcdefghabcdefgh>", "<" + mark + mark + ">"},
		"adjacent, two secrets":       {[]string{"abcdefgh", "ijklmnop"}, "<abcdefghijklmnop>", "<" + mark + mark + ">"},
		"overlapping, one secret":     {[]string{"abababab"}, "<ababababab>", "<" + mark + ">"},
		"overlapping, two secrets":    {[]string{"abcdefgh", "efghijkl"}, "<abcdefghijkl>", "<" + mark + ">"},
		"a chain of three":            {[]string{"abcdefgh", "efghijkl", "ijklmnop"}, "<abcdefghijklmnop>", "<" + mark + ">"},
		"nested, the same start":      {[]string{"abcdefgh", "abcdefghijkl"}, "<abcdefghijkl>", "<" + mark + ">"},
		"nested, the same end":        {[]string{"efghijkl", "abcdefghijkl"}, "<abcdefghijkl>", "<" + mark + ">"},
		"nested, inside":              {[]string{"cdefghij", "abcdefghijkl"}, "<abcdefghijkl> cdefghij", "<" + mark + "> " + mark},
		"a shape":                     {nil, "<Bearer aaaa bbbb>", "<" + mark + " bbbb>"},
		"a secret inside a shape":     {[]string{"aaaaaaaa"}, "<Bearer xaaaaaaaax y", "<" + mark + " y"},
		"a secret over a shape's end": {[]string{"aaaa bbbb"}, "<Bearer aaaa bbbb>", "<" + mark + ">"},
		"a secret next to a shape":    {[]string{"abcdefgh"}, "abcdefghBearer aaaa", mark + mark},
		"beside wider characters":     {[]string{strings.Repeat("\u00e9", 8)}, "\u00fc" + strings.Repeat("\u00e9", 8) + "\u00fc", "\u00fc" + mark + "\u00fc"},
	} {
		s := newSecrets("")
		for _, secret := range tc.secrets {
			s.searched[secret] = true
		}
		// The order of a map is random, and it must not show.
		for i := 0; i < 20; i++ {
			if got := s.redact(tc.text); got != tc.want {
				t.Errorf("%s: %q, want %q", name, got, tc.want)
				break
			}
		}
	}
}

// Two callers that waited for one mint get errors of their own.
func TestKaiErrorsAreNotShared(t *testing.T) {
	for name, reply := range map[string]answer{"a refusal": {status: 403, body: `{"code":"forbidden"}`}, "a local error": {body: "{}"}} {
		api, db := newFakeAPI(t), &countingDB{}
		client, tenant := handleFor(t, api, db)
		clock := useClock(client)
		api.answer = func(sentRequest, int) answer {
			eventually(t, "the second caller", func() bool { return clock.reads.Load() == 3 })
			return reply
		}
		first, second := ask(tenant), ask(tenant)
		one, _ := await(t, "its end", first).err.(*KaizenError)
		two, _ := await(t, "its end", second).err.(*KaizenError)
		if one == nil || two == nil || one == two || !reflect.DeepEqual(one, two) {
			t.Errorf("%s: %v, %v", name, one, two)
		}
		api.wantSent(t, 1, 0)
	}
}
