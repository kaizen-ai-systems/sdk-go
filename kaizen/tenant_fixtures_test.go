package kaizen

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// What the tests of the tenant handle share: the contract file, an API on a real
// listener, and a pool that counts.

type contractReply struct {
	Status    int
	Headers   map[string]string
	Body      *json.RawMessage
	Raw       *string
	Set       map[string]any
	Remove    []string
	Cut       string
	AfterCall *int
}

type contractCall struct {
	AtMs           int64
	Count          int
	Clarifications string
	Answers        *string
	Want           struct {
		Completed *string
		Result    map[string]any
		Error     map[string]any
	}
}

type contractScenario struct {
	Name       string
	Methods    []string
	Cuts       []string
	Mint       []contractReply
	MintAlways *contractReply
	Operation  []contractReply
	Calls      []contractCall
	Mints      *int
	Bearers    []string
	Sent       []map[string]any
	Secrets    []string
}

type contractProof struct {
	Name, Method, Dialect, Layer, Term string
	Set                                map[string]any
	Remove                             []string
}

type contractValues struct {
	Known             []string
	Accepted, Refused []any
}

type contractCase struct {
	Known []string
	Key   string
	Max   int
	In    json.RawMessage
	Out   any
}

type tenantContract struct {
	Values       struct{ Key, Source, Tenant, Question, SQL string }
	Constants    map[string]int64
	Options      map[string]struct{ Default, Min, Max int }
	Lifetimes    []struct{ TTLSeconds, RefreshAtMs, DeadAtMs int64 }
	Local        map[string]string
	GuardTexts   []struct{ Given, Sent *string }
	BlankTenants []string
	Replies      struct {
		Mint       map[string]any
		Ask, Guard map[string]map[string]any
	}
	Scenarios  []contractScenario
	Proof      []contractProof
	Projection struct {
		SafeText, SafeExpiry, SafeData        []contractCase
		SafeRequestID, SafeCode, SafeOptionID contractValues
	}
}

var readContract = sync.OnceValue(func() *tenantContract {
	raw, err := os.ReadFile("testdata/tenant_handle_contract.json")
	if err != nil {
		panic(err)
	}
	contract := &tenantContract{}
	if err := json.Unmarshal(raw, contract); err != nil {
		panic(err)
	}
	return contract
})

// changed returns a copy of a good reply with other members.
func changed(good, set map[string]any, remove []string) map[string]any {
	reply := map[string]any{}
	for _, members := range []map[string]any{good, set} {
		for name, value := range members {
			reply[name] = value
		}
	}
	for _, name := range remove {
		delete(reply, name)
	}
	return reply
}

func asJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// The API.

// sentRequest is one request that the API received.
type sentRequest struct {
	route  string // mint, ask or guard
	bearer string
	body   map[string]any
}

// answer is what the API does with a request. It sends the good reply of the route
// when status and body are unset.
type answer struct {
	status  int
	headers map[string]string
	body    string
	cut     string              // interrupted or stalled: after half of the body
	after   <-chan struct{}     // nothing is sent before it is closed
	raw     func(conn net.Conn) // writes the whole reply, until the client closes the connection
}

// fakeAPI is the API of one test run. Every run shares one listener, because a listener
// for each would use up the ports of the machine.
type fakeAPI struct {
	url    string
	answer func(request sentRequest, count int) answer // count is that of the route

	mu   sync.Mutex
	sent []sentRequest
	// gone counts the clients that closed the connection of a stalled request.
	gone atomic.Int32
}

// The default transport keeps two idle connections to a host and opens a new one for
// every other request. Repeated runs would use up the ports of the machine.
func init() {
	transport := http.DefaultTransport.(*http.Transport)
	transport.MaxIdleConns, transport.MaxIdleConnsPerHost = 300, 300
}

var (
	apiRuns   sync.Map // of *fakeAPI by the first segment of the path
	apiCount  atomic.Int64
	apiServer = sync.OnceValue(func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			run, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
			api, ok := apiRuns.Load(run)
			if !ok {
				w.WriteHeader(http.StatusTeapot)
				return
			}
			api.(*fakeAPI).serve(w, r, rest)
		}))
	})
)

func newFakeAPI(t testing.TB) *fakeAPI {
	run := fmt.Sprintf("run%d", apiCount.Add(1))
	api := &fakeAPI{url: apiServer().URL + "/" + run}
	apiRuns.Store(run, api)
	t.Cleanup(func() { apiRuns.Delete(run) })
	return api
}

func routeOf(path string) string {
	switch {
	case strings.HasSuffix(path, "/tenant-tokens"):
		return "mint"
	case path == "v1/akuma/queries/verify":
		return "guard"
	case path == "v1/akuma/queries/interactive":
		return "ask"
	}
	return path
}

func (a *fakeAPI) serve(w http.ResponseWriter, r *http.Request, path string) {
	request := sentRequest{route: routeOf(path), bearer: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &request.body)
	a.mu.Lock()
	a.sent = append(a.sent, request)
	count := len(a.of(request.route))
	a.mu.Unlock()

	reply := answer{}
	if a.answer != nil {
		reply = a.answer(request, count)
	}
	if reply.after != nil {
		select {
		case <-reply.after:
		case <-r.Context().Done():
			a.gone.Add(1)
			return
		}
	}
	if reply.raw != nil {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		defer conn.Close()
		reply.raw(conn)
		a.gone.Add(1)
		return
	}
	if reply.status == 0 && reply.body == "" {
		reply.body = goodReply(request, count, "postgres")
	}
	if reply.status == 0 {
		reply.status = http.StatusOK
	}
	for name, value := range reply.headers {
		w.Header().Set(name, value)
	}
	if reply.cut == "" {
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(reply.body)+1))
	w.WriteHeader(reply.status)
	_, _ = io.WriteString(w, reply.body[:len(reply.body)/2])
	w.(http.Flusher).Flush()
	if reply.cut == "stalled" {
		<-r.Context().Done()
		a.gone.Add(1)
		return
	}
	panic(http.ErrAbortHandler) // breaks the connection
}

// of returns the requests of a route. The caller holds the lock.
func (a *fakeAPI) of(route string) (sent []sentRequest) {
	for _, request := range a.sent {
		if request.route == route {
			sent = append(sent, request)
		}
	}
	return sent
}

func (a *fakeAPI) requests(route string) []sentRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.of(route)
}

func (a *fakeAPI) bearers(route string) []string {
	bearers := []string{}
	for _, request := range a.requests(route) {
		bearers = append(bearers, request.bearer)
	}
	return bearers
}

func (a *fakeAPI) wantSent(t testing.TB, mints, asks int) {
	t.Helper()
	if m, n := len(a.requests("mint")), len(a.requests("ask")); m != mints || n != asks {
		t.Errorf("%d mint requests and %d questions, want %d and %d", m, n, mints, asks)
	}
}

func goodMint(token string) string {
	return asJSON(changed(readContract().Replies.Mint, map[string]any{"token": token}, nil))
}

// goodReply is the body that a request gets when a test does not name one.
func goodReply(request sentRequest, count int, dialect string) string {
	replies := readContract().Replies
	switch request.route {
	case "mint":
		return goodMint(fmt.Sprintf("kzt_v1.token-%d", count))
	case "guard":
		return asJSON(changed(replies.Guard[dialect], map[string]any{"result": map[string]any{"sql": request.body["sql"]}}, nil))
	}
	return asJSON(replies.Ask[dialect])
}

// The database.

// countingDB is a pool whose connections record what was sent on them. It keeps none
// idle, so each checkout opens one and each release closes it.
type countingDB struct {
	onConnect func() error
	onBegin   func(conn *countedConn) error
	failures  map[string]error // by statement
	idle      bool             // keep connections
	reused    atomic.Int32     // how often an idle connection was taken

	mu    sync.Mutex
	conns []*countedConn
}

type countedConn struct {
	mysqlVerifiedDB
	pool   *countingDB
	number int
	onRead func() // runs before a statement that returns rows, which MySQL begins with
	closed atomic.Bool
}

func (d *countingDB) Driver() driver.Driver { return nil }
func (d *countingDB) Connect(context.Context) (driver.Conn, error) {
	conn := &countedConn{pool: d}
	conn.version, conn.charset, conn.saved, conn.failures = "8.0.46", "utf8mb4", int64(0), d.failures
	conn.columns, conn.rows = []string{"id"}, [][]driver.Value{{int64(1)}}
	d.mu.Lock()
	d.conns = append(d.conns, conn)
	conn.number = len(d.conns)
	d.mu.Unlock()
	if d.onConnect != nil {
		if err := d.onConnect(); err != nil {
			return nil, err
		}
	}
	return conn, nil
}
func (c *countedConn) Close() error { c.closed.Store(true); return nil }

// ResetSession is what database/sql calls each time it hands out an idle connection.
func (c *countedConn) ResetSession(context.Context) error { c.pool.reused.Add(1); return nil }
func (c *countedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.pool.onBegin != nil {
		if err := c.pool.onBegin(c); err != nil {
			c.calls = append(c.calls, []any{"refused"})
			return nil, err
		}
	}
	return c.verifiedDB.BeginTx(ctx, opts)
}

func (c *countedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.onRead != nil {
		c.onRead()
	}
	return c.mysqlVerifiedDB.QueryContext(ctx, query, args)
}

func (d *countingDB) open(t testing.TB) *sql.DB {
	db := sql.OpenDB(d)
	if !d.idle {
		db.SetMaxIdleConns(-1)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// taken returns how many connections were taken, and how many of them had a statement.
func (d *countingDB) taken() (taken, used int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, conn := range d.conns {
		if len(conn.calls) > 0 {
			used++
		}
	}
	return len(d.conns), used
}

func (d *countingDB) wantTaken(t testing.TB, want int) {
	t.Helper()
	if taken, used := d.taken(); taken != want || used != want {
		t.Errorf("%d connections taken and %d used, want %d", taken, used, want)
	}
}

// The transport.

// stoppedTransport is an inner transport that stops each request which it is given, after
// the admission and before anything is sent, until the test releases it.
type stoppedTransport struct {
	ignoreCancel bool // go on after the context has ended, and send without it
	arrived      chan string
	canceled     chan string // hears of each request whose context ends
	release      chan struct{}
	reply        func(request *http.Request) (*http.Response, error) // in place of sending it
	stop         func(route string) bool
}

func newStoppedTransport(stop ...string) *stoppedTransport {
	return &stoppedTransport{
		arrived: make(chan string, 1000), canceled: make(chan string, 1000), release: make(chan struct{}, 1000),
		stop: func(route string) bool { return slices.Contains(stop, route) },
	}
}

func (s *stoppedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	_, path, _ := strings.Cut(strings.TrimPrefix(request.URL.Path, "/"), "/")
	route, ctx := routeOf(path), request.Context()
	if !s.stop(route) {
		return http.DefaultTransport.RoundTrip(request)
	}
	s.arrived <- route
	if s.ignoreCancel {
		ended := context.AfterFunc(ctx, func() { s.canceled <- route })
		defer ended()
		<-s.release
		request = request.Clone(context.WithoutCancel(ctx))
	} else {
		select {
		case <-s.release:
		case <-ctx.Done():
			s.canceled <- route
			return nil, ctx.Err()
		}
	}
	if s.reply != nil {
		return s.reply(request)
	}
	return http.DefaultTransport.RoundTrip(request)
}

// The handle.

// testClock is the clock of a token cache. The cache reads it under its lock once for
// each caller that looks for a token, in the step in which the caller joins a flight, and
// once for each flight that starts. So the count says how many callers wait.
type testClock struct{ offset, reads atomic.Int64 }

func (c *testClock) set(offset time.Duration) { c.offset.Store(int64(offset)) }

func useClock(client *Client) *testClock {
	clock, start := &testClock{}, time.Now()
	client.http.mu.Lock()
	defer client.http.mu.Unlock()
	client.http.tokens.now = func() time.Time {
		clock.reads.Add(1)
		return start.Add(time.Duration(clock.offset.Load()))
	}
	return clock
}

func clientFor(api *fakeAPI) *Client {
	return NewClient(&ClientConfig{BaseURL: api.url, APIKey: readContract().Values.Key})
}

func kaiFor(t testing.TB, client *Client, db *countingDB, dialect string) *Kai {
	t.Helper()
	kai, err := NewKai(client, KaiConfig{SourceID: readContract().Values.Source, Dialect: SQLDialect(dialect), DB: db.open(t)})
	if err != nil {
		t.Fatal(err)
	}
	return kai
}

func tenantOf(t testing.TB, kai *Kai, id string) *KaiTenant {
	t.Helper()
	tenant, err := kai.Tenant(id)
	if err != nil {
		t.Fatal(err)
	}
	return tenant
}

// handleFor is the handle of org_acme on a new client.
func handleFor(t testing.TB, api *fakeAPI, db *countingDB) (*Client, *KaiTenant) {
	t.Helper()
	client := clientFor(api)
	return client, tenantOf(t, kaiFor(t, client, db, "postgres"), readContract().Values.Tenant)
}

// outcome is what a call returned.
type outcome struct {
	result *KaiResult
	err    error
}

func started(call func() (*KaiResult, error)) <-chan outcome {
	done := make(chan outcome, 1)
	go func() {
		result, err := call()
		done <- outcome{result, err}
	}()
	return done
}

const testPatience = 30 * time.Second

func await[T any](t testing.TB, what string, from <-chan T) (value T) {
	t.Helper()
	select {
	case value = <-from:
	case <-time.After(testPatience):
		t.Fatalf("%s did not happen", what)
	}
	return value
}

func eventually(t testing.TB, what string, holds func() bool) {
	t.Helper()
	for end := time.Now().Add(testPatience); !holds(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

func codeOf(err error) string {
	switch err := err.(type) {
	case *KaizenError:
		return err.Code
	case *AuthError:
		return err.Code
	case *RateLimitError:
		return err.Code
	case nil:
		return ""
	}
	return fmt.Sprintf("%T: %v", err, err)
}

func wantCode(t testing.TB, what string, got outcome, code string) {
	t.Helper()
	if got.result != nil || codeOf(got.err) != code {
		t.Errorf("%s: %v, %v, want %s", what, got.result, got.err, code)
	}
}

func wantCompleted(t testing.TB, what string, got outcome) {
	t.Helper()
	if got.err != nil || got.result == nil || got.result.Status != KaiStatusCompleted || got.result.Completed == nil {
		t.Errorf("%s: %v, %v, want a completed result", what, got.result, got.err)
	}
}

// unresolved returns the count of mints that have not settled.
func unresolved(client *Client) int {
	client.http.mu.Lock()
	defer client.http.mu.Unlock()
	return client.http.tokens.unresolved
}

// inParallel calls each index from goroutines of its own, at most limit at once.
func inParallel(count, limit int, call func(index int)) {
	var wait sync.WaitGroup
	room := make(chan struct{}, limit)
	for i := 0; i < count; i++ {
		wait.Add(1)
		room <- struct{}{}
		go func(i int) {
			defer func() { <-room; wait.Done() }()
			call(i)
		}(i)
	}
	wait.Wait()
}

var shownShapes = regexp.MustCompile(`kz[tc]_v1\.[\w-]|kz_[A-Za-z0-9]+_[\w-]{8}|Bearer [^\s"'\\]`)

// shownTexts returns all that a caller can print of a value without reflection on
// unexported members.
func shownTexts(value any) []string {
	var logged bytes.Buffer
	options := &slog.HandlerOptions{ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
		if attr.Key == slog.TimeKey && len(groups) == 0 {
			return slog.Attr{}
		}
		return attr
	}}
	slog.New(slog.NewJSONHandler(&logged, options)).Info("x", "value", value)
	slog.New(slog.NewTextHandler(&logged, options)).Info("x", "value", value)
	texts := []string{logged.String(), fmt.Sprint(value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value), fmt.Sprintf("%s %q %x", value, value, value), asJSON(value)}
	// Inside another value fmt does not call the methods of an unexported member.
	texts = append(texts, fmt.Sprintf("%+v", struct{ inner any }{value}), fmt.Sprintf("%#v", struct{ inner any }{value}))
	if pointer := reflect.ValueOf(value); pointer.Kind() == reflect.Pointer && !pointer.IsNil() {
		if _, ok := value.(error); !ok {
			texts = append(texts, shownTexts(pointer.Elem().Interface())...)
		}
	}
	if err, ok := value.(error); ok {
		texts = append(texts, err.Error())
	}
	return texts
}

// wantClean fails when an outcome shows a credential, or an error that it wraps.
func wantClean(t testing.TB, what string, got outcome, secrets ...string) {
	t.Helper()
	secrets = append([]string{readContract().Values.Key}, secrets...)
	values := []any{}
	if got.err != nil {
		values = append(values, got.err)
		if inner := errors.Unwrap(got.err); inner != nil {
			t.Errorf("%s: the error wraps %T", what, inner)
		}
	}
	if r := got.result; r != nil {
		values = append(values, r)
		if n := r.NeedsClarification; n != nil {
			values = append(values, n, n.Options)
		}
		if r.Rejected != nil {
			values = append(values, r.Rejected)
		}
		if r.Completed != nil {
			values = append(values, r.Completed)
		}
	}
	for _, value := range values {
		for _, text := range shownTexts(value) {
			if found := shownShapes.FindString(text); found != "" {
				t.Errorf("%s: %q is in %s", what, found, text)
			}
			for _, secret := range secrets {
				if strings.Contains(text, secret) || strings.Contains(text, fmt.Sprintf("%x", secret)) {
					t.Errorf("%s: %q is in %s", what, secret, text)
				}
			}
		}
	}
}
