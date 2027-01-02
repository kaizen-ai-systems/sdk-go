package kaizen

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Invariants of the tenant handle, and what holds each. The numbers are those of the
// TypeScript handle (sdks/typescript/src/clients/tenant.ts).
//
//	K1. Only a completed reply with the full proof touches the database. run is the
//	    one function that calls the runner, and its one caller passes it a reply
//	    that requireProof accepted.
//	K2. A status or a proof that this version does not know is INVALID_RESPONSE, and
//	    so is every HTTP status below 400 but 200. sdkTransport follows no redirect.
//	K3. A request for a tenant carries only a token that was minted for that tenant,
//	    for the configured source, by the same configuration generation. checkMint
//	    and the token cache hold it.
//	K4. One mint at most is open per key and generation (tokenCache).
//	K5. A failed mint is never stored, and an old token replaces one only after a
//	    transient failure (tokenCache). A mint that was refused is a refusal also
//	    when its body does not arrive (send).
//	K6. The stored tokens and the open mint requests are bounded (tokenCache).
//	K7. No text that the API sent reaches the caller with the configured key, a
//	    tenant token or a clarification token in it. send registers the credentials of
//	    a body before anything validates the body, and those of a mint reach every call
//	    that waited for it. Each call has a registry of its own, and Answer starts with
//	    what its question has seen. Every value and every error leaves through the
//	    safe functions and wraps nothing. Two things are the caller's own and pass
//	    unchanged: the rows, and the errors of the run on the caller's database.
//	K8. The SQL that runs is the reply's, never the caller's text.
//	K9. After a reset of the client, a call that began before it sends nothing more and
//	    begins no work on the database. Work that had begun there is finished.
//	    operation.check stands after every wait, around every checkout of a
//	    connection (takeConn) and last in perform, and admit right before every request.

const (
	kaiDefaultTimeout    = 5 * time.Second
	kaiMaxTimeout        = 5 * time.Minute
	kaiDefaultTokenTTL   = 300
	kaiDefaultTokenCache = 1000

	// handleRowCap is the cap that the server gives a request without maxRows.
	handleRowCap = 1000
	// handleMaxOffset is the largest offset that the server's row bound accepts.
	handleMaxOffset = 9_999_999_999

	akumaInteractivePath = "/v1/akuma/queries/interactive"
	akumaVerifyPath      = "/v1/akuma/queries/verify"
)

// KaiConfig says which source and which database the tenant handles of a Kai use.
type KaiConfig struct {
	// SourceID is the connected source that Kai answers from.
	SourceID string
	// Dialect is the dialect of DB: "postgres", "mysql" or "mariadb".
	Dialect SQLDialect
	// DB is where the proven SQL runs. Each run takes one connection of its own.
	DB *sql.DB
	// RLSSetting is the PostgreSQL setting that your row-level security reads. See
	// VerifiedRunOptions.
	RLSSetting string
	// Timeout is the limit of one run on DB, in whole milliseconds up to five
	// minutes. 0 is five seconds. ClientConfig.Timeout limits each API request.
	Timeout time.Duration
	// TokenTTLSeconds is the lifetime of a tenant token, from 60 to 3600. 0 is 300.
	TokenTTLSeconds int
	// TokenCacheSize is how many tokens the Client keeps, from 1 to 10,000. 0 is
	// 1,000. All Kai values of one Client share its cache, which has the largest of
	// their sizes.
	TokenCacheSize int
}

// Kai opens tenant handles. It is safe for concurrent use.
type Kai struct {
	http   *httpClient
	config KaiConfig
}

// NewKai checks the configuration and sends nothing. Every Kai of one Client shares
// its key, its base URL and its cache of tenant tokens. Keep the Client on your
// server: it holds the API key.
func NewKai(client *Client, config KaiConfig) (*Kai, error) {
	if config.Timeout == 0 {
		config.Timeout = kaiDefaultTimeout
	}
	if config.TokenTTLSeconds == 0 {
		config.TokenTTLSeconds = kaiDefaultTokenTTL
	}
	if config.TokenCacheSize == 0 {
		config.TokenCacheSize = kaiDefaultTokenCache
	}
	postgres := config.Dialect == DialectPostgres
	switch {
	case client == nil || client.http == nil:
		return nil, invalidHandle("NewKai needs a Client from NewClient")
	case !akumaPathID(config.SourceID):
		return nil, invalidHandle("SourceID must be the id of a source")
	case !postgres && config.Dialect != DialectMySQL && config.Dialect != "mariadb":
		return nil, invalidHandle("Dialect must be postgres, mysql or mariadb")
	case config.DB == nil:
		return nil, invalidHandle("NewKai needs DB, a *sql.DB")
	case config.RLSSetting != "" && !postgres:
		return nil, invalidHandle("RLSSetting is PostgreSQL only. MySQL and MariaDB have no row-level security.")
	case config.Timeout < time.Millisecond || config.Timeout > kaiMaxTimeout || config.Timeout%time.Millisecond != 0:
		return nil, invalidHandle("Timeout must be whole milliseconds from 1ms to 5m")
	case config.TokenTTLSeconds < 60 || config.TokenTTLSeconds > 3600:
		return nil, invalidHandle("TokenTTLSeconds must be from 60 to 3600")
	case config.TokenCacheSize < 1 || config.TokenCacheSize > 10_000:
		return nil, invalidHandle("TokenCacheSize must be from 1 to 10000")
	}
	client.http.keepTokens(config.TokenCacheSize)
	return &Kai{http: client.http, config: config}, nil
}

// Tenant returns a handle for one tenant, and sends nothing. Take the id from your
// own session, never from the request of the browser.
func (k *Kai) Tenant(id string) (*KaiTenant, error) {
	if !validTenantID(id) {
		return nil, invalidHandle("The tenant id must be UTF-8 text that is not empty and has no NUL")
	}
	return &KaiTenant{kai: k, id: id}, nil
}

// KaiTenant asks and guards for one tenant. It keeps no token and no connection, so
// you can hold one for as long as you like and call it concurrently.
//
// When the context of a call ends before the database has the SQL, the error is that
// of the context. Every other error before that point is a *KaizenError, an *AuthError
// or a *RateLimitError which holds no credential and wraps nothing. An error of the run
// on your database is the driver's own, as ExecuteVerifiedResult returns it.
type KaiTenant struct {
	kai *Kai
	id  string
}

// TenantID returns the id that the handle was opened for.
func (t *KaiTenant) TenantID() string { return t.id }

// KaiAskOptions are the options of KaiTenant.Ask.
type KaiAskOptions struct {
	// Clarifications lets Kai answer with a question: AkumaClarificationsStateless, or
	// "" to never ask. A clarified answer is two billed questions.
	Clarifications string
}

// Ask asks a question in plain language and runs the proven SQL on your database.
// Pass no options, or one KaiAskOptions.
func (t *KaiTenant) Ask(ctx context.Context, question string, options ...KaiAskOptions) (*KaiResult, error) {
	if len(options) > 1 {
		return nil, invalidHandle("Ask takes one KaiAskOptions")
	}
	call := t.kai.newCall(t.id, askCapability)
	call.question = &AkumaInteractiveQueryRequest{Dialect: t.kai.wireDialect(), Mode: ModeSQLOnly, Prompt: question}
	if len(options) == 1 {
		call.question.Clarifications = options[0].Clarifications
	}
	return t.kai.perform(ctx, call)
}

// Guard proves one SELECT that your application wrote and runs it on your database.
// Verification is no permission to run SQL that an end user wrote.
func (t *KaiTenant) Guard(ctx context.Context, sql string) (*KaiResult, error) {
	sql = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sql), ";"))
	if sql == "" {
		return nil, invalidHandle("Guard needs one SQL statement")
	}
	call := t.kai.newCall(t.id, guardCapability)
	call.statement = &AkumaVerifyTenantSQLRequest{SQL: sql, Dialect: t.kai.wireDialect()}
	return t.kai.perform(ctx, call)
}

// The results.

// KaiStatus says which member of a KaiResult is set.
type KaiStatus string

const (
	KaiStatusCompleted          KaiStatus = "completed"
	KaiStatusNeedsClarification KaiStatus = "needs_clarification"
	KaiStatusAbstained          KaiStatus = "abstained"
	KaiStatusRejected           KaiStatus = "rejected"
)

// KaiResult is the answer of a handle. The pointer that Status names is set, and every
// other one is nil. Ask can return all four, and Guard never needs a clarification.
type KaiResult struct {
	Status             KaiStatus
	Completed          *KaiCompleted
	NeedsClarification *KaiNeedsClarification
	Abstained          *KaiAbstained
	Rejected           *KaiRejected
}

// KaiCompleted says that the SQL ran on your database inside one tenant.
type KaiCompleted struct {
	// SQL is the statement that ran, exactly as Kaizen verified it.
	SQL string
	// ScopeSummary describes what the SQL reads.
	ScopeSummary *AkumaScopeSummary
	VerifiedResult
}

// KaiNeedsClarification says that Kai asks which meaning you want. Nothing ran. Only
// Ask returns it, and only when both hold: the call set Clarifications, and the API
// that you call has tenant clarifications turned on.
type KaiNeedsClarification struct {
	Question string
	Options  []KaiOption
	// ExpiresAt is a time in UTC, in ISO form.
	ExpiresAt string
	turn      *clarifiedTurn
}

// KaiOption is one choice of a clarification.
type KaiOption struct {
	ID    string
	Label string
}

// KaiAbstained says that Kaizen could not prove the statement for this tenant.
// Nothing ran.
type KaiAbstained struct {
	// Code is the reason, for example "tenant_scope_unproven".
	Code string
	// Hint is one sentence for a developer. Not for an end user.
	Hint string
}

// KaiRejected says that the API refused the question or the statement as it was sent.
// Sending the same thing again gets the same answer. Nothing ran.
type KaiRejected struct {
	// HTTPStatus is 200 for a rejected reply, else the status of the refusal: 400 or 409.
	HTTPStatus int
	// Code is the body's code when it has one, for example "clarification_stale".
	Code string
	// Message is the API's error text, without control characters and credentials.
	Message string
	// RequestID is set only when the API sent an id in its own format.
	RequestID string
}

// clarifiedTurn is what Answer needs of the question. It holds the token of the
// clarification, so nothing of it is exported.
type clarifiedTurn struct {
	kai        *Kai
	generation uint64
	tenantID   string
	secrets    *secrets
	question   *AkumaInteractiveQueryRequest
	reply      *AkumaInteractiveQueryResponse
}

// Answer sends the choice. It is a second billed question.
func (n KaiNeedsClarification) Answer(ctx context.Context, optionID string) (*KaiResult, error) {
	t := n.turn
	if t == nil {
		return nil, invalidHandle("Answer needs the clarification that Ask returned")
	}
	call := t.kai.newCall(t.tenantID, askCapability)
	if call.op.generation != t.generation {
		return nil, errReconfigured()
	}
	question, err := AnswerClarification(t.question, t.reply, optionID)
	if err != nil {
		return nil, err
	}
	call.question = question
	// A copy for this answer alone, so that no answer changes what another one shows.
	call.secrets = t.secrets.snapshot()
	return t.kai.perform(ctx, call)
}

// What fmt and slog show of a result: no row, no SQL and no credential.

func (r KaiResult) attrs() []slog.Attr {
	attrs := []slog.Attr{slog.String("status", string(r.Status))}
	switch {
	case r.Completed != nil:
		attrs = append(attrs, r.Completed.attrs()...)
	case r.NeedsClarification != nil:
		attrs = append(attrs, r.NeedsClarification.attrs()...)
	case r.Abstained != nil:
		attrs = append(attrs, r.Abstained.attrs()...)
	case r.Rejected != nil:
		attrs = append(attrs, r.Rejected.attrs()...)
	}
	return attrs
}

func (c KaiCompleted) attrs() []slog.Attr {
	return []slog.Attr{slog.Int("rowCount", c.RowCount), slog.Int("rowCap", c.RowCap), slog.String("truncation", string(c.Truncation))}
}

func (n KaiNeedsClarification) attrs() []slog.Attr {
	return []slog.Attr{slog.String("question", n.Question), slog.Int("options", len(n.Options)), slog.String("expiresAt", n.ExpiresAt)}
}

func (a KaiAbstained) attrs() []slog.Attr {
	return []slog.Attr{slog.String("code", a.Code), slog.String("hint", a.Hint)}
}

func (r KaiRejected) attrs() []slog.Attr {
	return []slog.Attr{slog.Int("httpStatus", r.HTTPStatus), slog.String("code", r.Code), slog.String("message", r.Message), slog.String("requestId", r.RequestID)}
}

func (k Kai) attrs() []slog.Attr {
	return []slog.Attr{slog.String("sourceId", k.config.SourceID), slog.String("dialect", string(k.config.Dialect))}
}

func (t KaiTenant) attrs() []slog.Attr {
	return []slog.Attr{slog.String("tenantId", t.id)}
}

func describeHandle(name string, attrs []slog.Attr) string {
	var out strings.Builder
	for i, attr := range attrs {
		if i > 0 {
			out.WriteString(", ")
		}
		if attr.Value.Kind() == slog.KindString {
			fmt.Fprintf(&out, "%s: %q", attr.Key, attr.Value.String())
		} else {
			fmt.Fprintf(&out, "%s: %v", attr.Key, attr.Value)
		}
	}
	return "kaizen." + name + "{" + out.String() + "}"
}

func (r KaiResult) String() string          { return describeHandle("KaiResult", r.attrs()) }
func (r KaiResult) GoString() string        { return r.String() }
func (r KaiResult) LogValue() slog.Value    { return slog.GroupValue(r.attrs()...) }
func (c KaiCompleted) String() string       { return describeHandle("KaiCompleted", c.attrs()) }
func (c KaiCompleted) GoString() string     { return c.String() }
func (c KaiCompleted) LogValue() slog.Value { return slog.GroupValue(c.attrs()...) }
func (n KaiNeedsClarification) String() string {
	return describeHandle("KaiNeedsClarification", n.attrs())
}
func (n KaiNeedsClarification) GoString() string {
	return n.String()
}
func (n KaiNeedsClarification) LogValue() slog.Value { return slog.GroupValue(n.attrs()...) }
func (a KaiAbstained) String() string                { return describeHandle("KaiAbstained", a.attrs()) }
func (a KaiAbstained) GoString() string              { return a.String() }
func (a KaiAbstained) LogValue() slog.Value          { return slog.GroupValue(a.attrs()...) }
func (r KaiRejected) String() string                 { return describeHandle("KaiRejected", r.attrs()) }
func (r KaiRejected) GoString() string               { return r.String() }
func (r KaiRejected) LogValue() slog.Value           { return slog.GroupValue(r.attrs()...) }
func (k Kai) String() string                         { return describeHandle("Kai", k.attrs()) }
func (k Kai) GoString() string                       { return k.String() }
func (k Kai) LogValue() slog.Value                   { return slog.GroupValue(k.attrs()...) }
func (t KaiTenant) String() string                   { return describeHandle("KaiTenant", t.attrs()) }
func (t KaiTenant) GoString() string                 { return t.String() }
func (t KaiTenant) LogValue() slog.Value             { return slog.GroupValue(t.attrs()...) }

// The errors.

func invalidHandle(message string) error {
	return &KaizenError{Message: message, Code: "INVALID_REQUEST"}
}

func mismatch(reply, term string) error {
	return &KaizenError{Message: fmt.Sprintf("The %s reply does not match this request: %s", reply, term), Code: "INVALID_RESPONSE"}
}

func unknownReply() error {
	return &KaizenError{Message: "The API sent a reply that this version of the SDK does not know", Code: "INVALID_RESPONSE"}
}

// handleFailure is why a call of a handle failed. Its texts can quote the API, so it
// stays inside the package, and public makes what the caller gets.
type handleFailure struct {
	local      error // the SDK's own error or that of a context. The other members are unset.
	mint       bool
	code       string // one of the SDK's own codes
	message    string
	status     int // the observed HTTP status, or 0
	requestID  string
	retryAfter int
	body       []byte // of a status from 400 on, when it was read whole
}

func localFailure(err error) *handleFailure { return &handleFailure{local: err} }

// transient reports whether a mint can have failed for a reason that says nothing
// about the key, the policy or the request.
func (f *handleFailure) transient() bool {
	return f.status == http.StatusTooManyRequests || f.status >= 500 && f.status <= 599 ||
		f.status == 0 && (f.code == "NETWORK" || f.code == "TIMEOUT")
}

// public returns a new error for one caller, because the callers that waited for one
// mint share its failure. A refusal of the mint route keeps nothing of the body but its
// code: the text can name what belongs to another tenant, which no search for
// credentials finds.
func (f *handleFailure) public(s *secrets) error {
	if f.local != nil {
		if own, ok := f.local.(*KaizenError); ok {
			copied := *own
			return &copied
		}
		return f.local
	}
	failed := KaizenError{Message: safeText(f.message, maxHandleMessage, s, "Request failed"), Code: f.code, RequestID: safeRequestID(f.requestID, s)}
	if f.status >= 100 && f.status <= 599 {
		failed.Status = f.status
	}
	switch {
	case f.status < 400:
	case f.mint:
		failed.Message = fmt.Sprintf("Minting a tenant token failed with HTTP status %d.", f.status)
		members, _ := akumaRawMembers(f.body)
		if code := safeJSONCode(members["code"], s); code != "" {
			failed.Data = map[string]interface{}{"code": code}
		}
	default:
		failed.Data = safeData(f.body, s)
	}
	switch f.status {
	case http.StatusUnauthorized:
		failed.Code = "AUTH_ERROR"
		return &AuthError{failed}
	case http.StatusTooManyRequests:
		failed.Code = "RATE_LIMIT"
		return &RateLimitError{KaizenError: failed, RetryAfter: safeRetryAfter(f.retryAfter)}
	}
	return &failed
}

// The requests.

// handleRequest is one request of a call, with the setting of the call.
type handleRequest struct {
	op      operation
	bearer  string
	path    string
	payload any
	mint    bool
	token   *tenantToken // the one of the bearer, and nil for a mint
	// refused hears of a 401 before its body is read, because the body can fail to
	// arrive and what it holds can end the call.
	refused func()
}

func (r handleRequest) failed(code, message string) *handleFailure {
	return &handleFailure{mint: r.mint, code: code, message: message}
}

// send posts the request and returns the body of a 200. learn hears of the credentials
// of the body before anyone reads it. It has returned only when the request has
// settled: http.Client.Do and the reading of the body are over.
func (r handleRequest) send(parent context.Context, learn func(credential string)) ([]byte, *handleFailure) {
	var payload bytes.Buffer
	encoder := json.NewEncoder(&payload)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(r.payload) != nil {
		return nil, localFailure(invalidHandle("The request cannot be written as JSON"))
	}
	// One limit covers the request and the reading of its body.
	ctx, cancel := parent, context.CancelFunc(func() {})
	client := r.op.client.httpClient
	if client.Timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, client.Timeout)
	}
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.op.baseURL+r.path, bytes.NewReader(bytes.TrimSuffix(payload.Bytes(), []byte("\n"))))
	if err != nil {
		return nil, localFailure(invalidHandle("The base URL of the client is not a URL")) // err quotes it
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "kaizen-go/"+Version)
	if r.bearer != "" {
		request.Header.Set("Authorization", "Bearer "+r.bearer)
	}

	if err := r.op.admit(r.token); err != nil {
		return nil, localFailure(err)
	}
	response, err := client.Do(request)
	if err == nil {
		defer response.Body.Close()
	}
	// A transport can ignore the end of the context. What it hands over late is dropped.
	if err != nil || ctx.Err() != nil {
		return nil, r.unsent(parent, ctx, err)
	}

	// The header block is complete, so the status counts from here on.
	status := response.StatusCode
	if status == http.StatusUnauthorized && r.refused != nil {
		r.refused()
	}
	if status < 400 && status != http.StatusOK {
		// A 202, for one, says that nothing is decided yet, whatever its body claims.
		return nil, localFailure(unknownReply())
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || ctx.Err() != nil {
		if !r.mint || status < 400 {
			return nil, r.unsent(parent, ctx, err)
		}
		body = nil // the status of a mint decides alone
	}
	body = bytes.TrimPrefix(body, []byte("\ufeff"))
	if short := registerCredentials(body, r.mint, learn); short != nil {
		return nil, localFailure(short)
	}
	failure := r.failed("", "Request failed")
	failure.status, failure.requestID = status, response.Header.Get("X-Request-ID")
	whole := len(body) == 0 || json.Valid(body)
	if status >= 400 {
		failure.retryAfter, _ = strconv.Atoi(response.Header.Get("Retry-After"))
		if failure.body = body; !whole {
			failure.body, _ = json.Marshal(map[string]string{"error": string(body)})
		}
		members, _ := akumaRawMembers(failure.body)
		if text, ok := jsonText(members["error"]); ok {
			failure.message = text
		}
		return nil, failure
	}
	if !whole {
		failure.code, failure.message = "INVALID_JSON", "Invalid JSON response"
		return nil, failure
	}
	if len(body) == 0 {
		body = []byte("{}")
	}
	return body, nil
}

// unsent returns the failure of a request that brought no whole reply.
func (r handleRequest) unsent(parent, ctx context.Context, err error) *handleFailure {
	if parent.Err() != nil {
		return localFailure(parent.Err())
	}
	if timeout := net.Error(nil); ctx.Err() != nil || errors.As(err, &timeout) && timeout.Timeout() {
		return r.failed("TIMEOUT", "The request to the API timed out")
	}
	if refusedRedirect(err) != nil {
		return localFailure(unknownReply())
	}
	// Other errors of net/http can quote what the server sent.
	message := "The request to the API failed"
	var connection *net.OpError
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &connection) {
		message += ": " + connection.Error()
	} else if errors.As(err, &certificate) {
		message += ": " + certificate.Error()
	}
	return r.failed("NETWORK", message)
}

// registerCredentials tells learn every credential of a body: the clarification token
// that any reply can have, and the token of a mint. One that is too short to search for
// ends the call, with nothing of the reply shown. An empty one is an ordinary malformed
// reply.
func registerCredentials(body []byte, mint bool, learn func(credential string)) (short error) {
	reply, _ := akumaRawMembers(body)
	clarification, _ := akumaRawMembers(reply["clarification"])
	for _, found := range []struct {
		name string
		raw  json.RawMessage
		read bool
	}{{"mint", reply["token"], mint}, {"clarification", clarification["clarificationToken"], true}} {
		credential, _ := jsonText(found.raw)
		if !found.read || credential == "" {
			continue
		}
		learn(credential)
		if short == nil && utf16Len(stripControls(credential)) < minSearchedSecret {
			short = mismatch(found.name, "token")
		}
	}
	return short
}

var tenantTokenForm = regexp.MustCompile(`\Akzt_v1\.[\x21-\x7e]+\z`) // visible ASCII, which no header can break at

func asciiLower(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}, text)
}

// checkMint refuses a mint reply that is not for this source or whose policy the
// handle does not support.
func checkMint(reply []byte, sourceID string) error {
	members, _ := akumaRawMembers(reply)
	token, _ := jsonText(members["token"])
	source, _ := jsonText(members["sourceId"])
	mode, _ := jsonText(members["mode"])
	expiry, _ := jsonText(members["expiresAt"])
	_, dated := parseExpiry(expiry)
	switch {
	case !tenantTokenForm.MatchString(token):
		return mismatch("mint", "token")
	case asciiLower(source) != asciiLower(sourceID):
		return mismatch("mint", "source")
	case mode != "column_scope":
		return mismatch("mint", "policy mode")
	case !dated:
		return mismatch("mint", "expiry")
	}
	return nil
}

// mintToken asks for a token of the key. It runs in the goroutine of a flight.
func (k *Kai) mintToken(ctx context.Context, op operation, key tokenKey) (token string, learned []string, failure *handleFailure) {
	path, err := akumaTenantPath(key.sourceID, "tenant-tokens")
	if err != nil {
		return "", nil, localFailure(err)
	}
	request := AkumaTenantTokenRequest{TenantValue: &key.tenantID, TTLSeconds: &key.ttlSeconds, AllowSQLVerify: key.capability == guardCapability}
	body, failure := handleRequest{op: op, bearer: op.apiKey, path: path, payload: &request, mint: true}.
		send(ctx, func(credential string) { learned = append(learned, credential) })
	if failure != nil {
		return "", learned, failure
	}
	if err := checkMint(body, key.sourceID); err != nil {
		return "", learned, localFailure(err)
	}
	reply, err := request.parseReply(body)
	if err != nil {
		return "", learned, localFailure(err)
	}
	return reply.Token, learned, nil
}

// The calls.

// kaiCall is one question or one statement, on its way to an answer.
type kaiCall struct {
	op        operation
	key       tokenKey
	secrets   *secrets
	question  *AkumaInteractiveQueryRequest // of Ask and Answer
	statement *AkumaVerifyTenantSQLRequest  // of Guard
}

func (k *Kai) newCall(tenantID string, allowed capability) *kaiCall {
	op := k.http.begin()
	return &kaiCall{
		op: op, secrets: newSecrets(op.apiKey),
		key: tokenKey{sourceID: k.config.SourceID, ttlSeconds: k.config.TokenTTLSeconds, capability: allowed, tenantID: tenantID},
	}
}

func (k *Kai) wireDialect() SQLDialect {
	if k.config.Dialect == DialectPostgres {
		return DialectPostgres
	}
	return DialectMySQL
}

// perform takes one call from its start to its end.
func (k *Kai) perform(ctx context.Context, c *kaiCall) (*KaiResult, error) {
	if ctx == nil {
		return nil, invalidHandle("A call needs a context")
	}
	result, proven, failure := k.answer(ctx, c)
	// Last, because an answer or an error of an old generation is none.
	if err := c.op.check(); err != nil {
		return nil, err
	}
	switch {
	case failure != nil:
		return nil, failure.public(c.secrets)
	case proven != nil:
		return k.run(ctx, c, proven)
	}
	return result, nil
}

// answer returns a result that needs no run, or the reply whose SQL may run.
func (k *Kai) answer(ctx context.Context, c *kaiCall) (result *KaiResult, proven *AkumaInteractiveQueryResponse, failure *handleFailure) {
	body, failure := k.exchange(ctx, c)
	if failure != nil {
		if rejected := c.rejected(failure); rejected != nil {
			return &KaiResult{Status: KaiStatusRejected, Rejected: rejected}, nil, nil
		}
		return nil, nil, failure
	}
	reply, failure := c.parse(body)
	if failure != nil {
		return nil, nil, failure
	}
	return k.judge(c, reply)
}

// exchange sends the call's request. A token that the API refuses is replaced once.
func (k *Kai) exchange(ctx context.Context, c *kaiCall) ([]byte, *handleFailure) {
	path, payload := akumaInteractivePath, any(c.question)
	if c.question == nil {
		path, payload = akumaVerifyPath, c.statement
	}
	for retry := false; ; retry = true {
		if err := ctx.Err(); err != nil {
			return nil, localFailure(err) // and no mint for nobody
		}
		token, failure := k.http.tenantToken(ctx, c.op, c.key, k.mintToken, c.secrets.add)
		if failure != nil {
			return nil, failure
		}
		c.secrets.add(token.token) // one from the cache was learned by an earlier call
		body, failure := handleRequest{
			op: c.op, bearer: token.token, path: path, payload: payload, token: token,
			refused: func() { k.http.evict(c.op, token) },
		}.send(ctx, c.secrets.add)
		if failure == nil {
			return body, nil
		}
		if failure.status != http.StatusUnauthorized || retry {
			return nil, c.named(failure)
		}
	}
}

// named gives a refusal of the verify route its code.
func (c *kaiCall) named(failure *handleFailure) *handleFailure {
	if c.question == nil && failure.status == http.StatusForbidden && failure.bodyCode() == "verify_not_enabled" {
		failure.code, failure.message = "VERIFY_NOT_ENABLED", "SQL verification is not enabled on this API."
	}
	return failure
}

func (f *handleFailure) bodyCode() string {
	members, _ := akumaRawMembers(f.body)
	code, _ := jsonText(members["code"])
	return code
}

// rejected returns the result for an HTTP error that judges the question or the
// statement, or nil. A refusal of the mint is no such judgment.
func (c *kaiCall) rejected(failure *handleFailure) *KaiRejected {
	stale := failure.status == http.StatusConflict && c.question != nil && c.question.ClarificationReply != nil &&
		failure.bodyCode() == "clarification_stale"
	if failure.mint || failure.status != http.StatusBadRequest && !stale {
		return nil
	}
	members, _ := akumaRawMembers(failure.body)
	return &KaiRejected{
		HTTPStatus: failure.status, Code: safeCode(failure.bodyCode(), c.secrets),
		Message:   safeJSONText(members["error"], maxHandleMessage, c.secrets, refusedText),
		RequestID: safeRequestID(failure.requestID, c.secrets),
	}
}

const refusedText = "The API refused the request."

// parse reads the body of a 200. The error of a parser can quote the body.
func (c *kaiCall) parse(body []byte) (reply *AkumaInteractiveQueryResponse, failure *handleFailure) {
	members, _ := akumaRawMembers(body)
	if status, _ := jsonText(members["status"]); status == string(AkumaInteractiveQueryStatusNeedsClarification) {
		// The answer to a clarification does not ask for another one.
		if c.question == nil || c.question.Clarifications != AkumaClarificationsStateless {
			return nil, localFailure(unknownReply())
		}
		if err := c.checkClarification(members["clarification"]); err != nil {
			return nil, localFailure(err)
		}
	}
	var err error
	if c.question != nil {
		reply, err = parseAkumaInteractiveResponse(body)
	} else {
		reply, err = c.statement.parseReply(body)
	}
	if err != nil {
		return nil, &handleFailure{code: "INVALID_RESPONSE", message: err.Error()}
	}
	return reply, nil
}

// checkClarification refuses a clarification with a term that the handle cannot use.
// It stands before the parser, which refuses some of these terms with a text of its own.
func (c *kaiCall) checkClarification(raw json.RawMessage) error {
	// The parser binds names without regard to case, and would take another member.
	if !akumaExactKeys(raw, reflect.TypeOf(AkumaClarification{})) {
		return unknownReply()
	}
	members, _ := akumaRawMembers(raw)
	kind, _ := jsonText(members["kind"])
	token, _ := jsonText(members["clarificationToken"])
	expiry, _ := jsonText(members["expiresAt"])
	var options []json.RawMessage
	_ = json.Unmarshal(members["options"], &options) // the parser refuses what is no list
	switch {
	case kind != AkumaClarificationKindTenantStateless:
		return mismatch("clarification", "kind")
	case akumaAnyBlank(token):
		return mismatch("clarification", "token")
	}
	for _, option := range options {
		members, _ := akumaRawMembers(option)
		id, _ := jsonText(members["id"])
		if akumaAnyBlank(safeOptionID(id, c.secrets)) {
			return mismatch("clarification", "option id")
		}
	}
	if safeExpiry(expiry, c.secrets) == "" {
		return mismatch("clarification", "expiry")
	}
	return nil
}

var abstentionHints = map[string]string{
	"row_bound_unproven":          "Add a plain LIMIT of at most 1000 as the last clause of the statement.",
	"tenant_scope_unproven":       "Every tenant table in the statement needs the tenant column compared to this tenant's value as a literal.",
	"join_fanout_unproven":        "A join can repeat rows before an aggregate. Aggregate in a subquery first, then join.",
	"reporting_contract_unproven": "The statement does not follow the source's reporting contract.",
	"model_abstained":             "Kai did not answer this question. kai unanswered lists such questions.",
}

// judge turns a reply that the parser accepted into a result, or finds that its SQL
// may run.
func (k *Kai) judge(c *kaiCall, reply *AkumaInteractiveQueryResponse) (result *KaiResult, proven *AkumaInteractiveQueryResponse, failure *handleFailure) {
	code := safeCode(reply.Code, c.secrets)
	switch {
	case reply.Status == AkumaInteractiveQueryStatusCompleted:
		if err := requireProof(reply, proofTerms{mysql: k.wireDialect() == DialectMySQL, statement: c.statement, secrets: c.secrets}); err != nil {
			return nil, nil, localFailure(err)
		}
		return nil, reply, nil
	case reply.Status == AkumaInteractiveQueryStatusAbstained && code != "":
		hint, known := abstentionHints[code]
		if !known {
			hint = "Kaizen could not prove this statement for the tenant."
		}
		return &KaiResult{Status: KaiStatusAbstained, Abstained: &KaiAbstained{Code: code, Hint: hint}}, nil, nil
	case reply.Status == AkumaInteractiveQueryStatusNeedsClarification && c.question != nil:
		return &KaiResult{Status: KaiStatusNeedsClarification, NeedsClarification: k.clarified(c, reply)}, nil, nil
	case reply.Status == AkumaInteractiveQueryStatusRejected && c.question != nil:
		members, _ := akumaRawMembers(reply.RawResponse["result"])
		return &KaiResult{Status: KaiStatusRejected, Rejected: &KaiRejected{
			HTTPStatus: http.StatusOK, Code: code, Message: safeJSONText(members["error"], maxHandleMessage, c.secrets, refusedText),
		}}, nil, nil
	}
	return nil, nil, localFailure(unknownReply())
}

// clarified returns the result for a clarification that checkClarification and the
// parser accepted.
func (k *Kai) clarified(c *kaiCall, reply *AkumaInteractiveQueryResponse) *KaiNeedsClarification {
	asked := reply.Clarification
	result := &KaiNeedsClarification{
		Question:  safeText(asked.Question, maxClarificationText, c.secrets, "Which one do you mean?"),
		ExpiresAt: safeExpiry(asked.ExpiresAt, c.secrets),
		turn: &clarifiedTurn{
			kai: k, generation: c.op.generation, tenantID: c.key.tenantID,
			secrets:  c.secrets.snapshot(), // the token of this clarification is in it
			question: c.question, reply: reply,
		},
	}
	for _, option := range asked.Options {
		label := safeText(option.Label, maxClarificationText, c.secrets, "This option has no text that can be shown.")
		result.Options = append(result.Options, KaiOption{ID: option.ID, Label: label})
	}
	return result
}

// The proof.

// proofTerms are what a completed reply has to prove.
type proofTerms struct {
	mysql     bool                         // the database is MySQL or MariaDB
	statement *AkumaVerifyTenantSQLRequest // what Guard sent, or nil
	secrets   *secrets
}

// requireProof refuses a completed reply that does not prove the request that the
// handle sent. The parser has checked that the reply is well formed. It accepts the
// proof of every request that the API serves, and the handle sends only two of them.
func requireProof(reply *AkumaInteractiveQueryResponse, terms proofTerms) error {
	refuse := func(term string) error { return mismatch("completed", term) }
	scope, bound := reply.TenantScope, reply.RowBound
	// A null and a name in another case leave no trace in a decoded string.
	failed, exact := onlyMember(reply.RawResponse["result"], "error")
	if reply.Code != "" || !exact || failed != nil && string(bytes.TrimSpace(failed)) != `""` {
		return refuse("error member")
	}
	if scope == nil || scope.Mode != "column_ast" || scope.RLSArmed || scope.ScopedTables < 1 && scope.SharedReferenceTables < 1 {
		return refuse("policy mode")
	}
	if reply.Reporting != nil && reply.Reporting.Timezone != "" {
		return refuse("time zone")
	}
	// The plain checker of the dialect: no transaction, no time zone and no probe.
	if checker, known := tenantScopeCheckers[scope.Checker]; !known || checker != (tenantScopeChecker{mysql: terms.mysql}) {
		return refuse("checker")
	}
	if bound == nil || bound.ProbeRequested || bound.Probe || bound.Rebound || bound.Cap != handleRowCap ||
		bound.SQLLimit < 1 || bound.SQLLimit > bound.Cap || bound.Offset != nil && (*bound.Offset < 0 || *bound.Offset > handleMaxOffset) {
		return refuse("row bound")
	}
	// The caller brought the statement, or the model wrote its LIMIT, or the server
	// appended one. The server appends the cap itself, and next to an offset only on
	// PostgreSQL.
	source := bound.Source == "query" || bound.Source == "injected" && bound.SQLLimit == bound.Cap && (!terms.mysql || bound.Offset == nil)
	if terms.statement != nil {
		source = bound.Source == "saved"
	}
	if !source {
		return refuse("row bound")
	}
	// A member that is there twice can leave in the struct what the last one hides in the
	// JSON, so both are searched.
	if reply.ScopeSummary == nil || !reply.ScopeSummary.valid() || terms.secrets.holdsSecret(reply.RawResponse["scopeSummary"]) ||
		terms.secrets.shownBy(reflect.ValueOf(reply.ScopeSummary)) {
		return refuse("scope summary")
	}
	// The parser binds names without regard to case, so the exact member decides.
	members, _ := akumaRawMembers(reply.RawResponse["result"])
	sent, _ := jsonText(members["sql"])
	if reply.Result == nil || reply.Result.SQL != sent {
		return refuse("sql")
	}
	if one, ok := singleStatement(sent); !ok || one != sent || terms.statement != nil && sent != terms.statement.SQL || terms.secrets.in(sent) {
		return refuse("sql")
	}
	return nil
}

// run runs the SQL of a proven reply on the caller's database. Its errors are the
// runner's and the driver's, and pass as they are.
func (k *Kai) run(ctx context.Context, c *kaiCall, proven *AkumaInteractiveQueryResponse) (*KaiResult, error) {
	options := VerifiedRunOptions{TenantID: c.key.tenantID, RLSSetting: k.config.RLSSetting, Timeout: k.config.Timeout}
	rows, err := executeVerifiedResult(ctx, k.config.DB, proven, options, c.op.check)
	if err != nil {
		return nil, err
	}
	return &KaiResult{Status: KaiStatusCompleted, Completed: &KaiCompleted{
		SQL: proven.Result.SQL, ScopeSummary: proven.ScopeSummary, VerifiedResult: *rows,
	}}, nil
}
