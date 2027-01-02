package kaizen

import (
	"container/list"
	"context"
	"time"
)

const (
	// tokenDeadZone: a token with this much life left, or less, is never sent.
	tokenDeadZone = 10 * time.Second
	// tokenIssueMargin: the server's clock drops the fraction of the second in which
	// it mints.
	tokenIssueMargin = time.Second
	// tokenLeastRefreshMargin and a fifth of the lifetime: the longer of the two is
	// how long before its end a token is replaced.
	tokenLeastRefreshMargin = 30 * time.Second
	// maxPendingMints is the most mint requests of one Client that can be open at once.
	maxPendingMints = 256
)

// capability is what a tenant token may do. Only a guard token can submit SQL.
type capability string

const (
	askCapability   capability = "ask"
	guardCapability capability = "guard"
)

// tokenKey names the tokens that can stand in for each other.
type tokenKey struct {
	sourceID   string
	ttlSeconds int // two Kai values of one Client can ask for different lifetimes
	capability capability
	tenantID   string
}

// operation is the setting of the moment a call of a handle began. All of its
// requests use it.
type operation struct {
	client     *httpClient
	baseURL    string
	apiKey     string
	generation uint64
}

// begin takes the snapshot of a new operation.
func (c *httpClient) begin() operation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return operation{client: c, baseURL: c.baseURL, apiKey: c.apiKey, generation: c.tokens.generation}
}

// check returns CLIENT_RECONFIGURED when the key or the base URL of the client was
// set since the operation began.
func (op operation) check() error { return op.admit(nil) }

// admit is the admission of a request, right before it is sent: a reset takes the same
// lock, so it is wholly before the admission or wholly after it. token is the one that
// the request carries, or nil for a mint. Time passes after tenantToken returned it, so
// one that is in the dead zone by now is refused here.
func (op operation) admit(token *tenantToken) error {
	op.client.mu.Lock()
	defer op.client.mu.Unlock()
	switch {
	case op.generation != op.client.tokens.generation:
		return errReconfigured()
	case token != nil && !token.usable(op.client.tokens.now()):
		return errTokenLifetime()
	}
	return nil
}

func errReconfigured() error {
	return &KaizenError{Code: "CLIENT_RECONFIGURED", Message: "The client was reconfigured while this call was running. Call again."}
}

// tenantToken is one token and its life on the cache's clock, never longer than on
// the server's.
type tenantToken struct {
	key        tokenKey
	generation uint64
	token      string
	refreshAt  time.Time
	expiresAt  time.Time
}

func (t *tenantToken) usable(now time.Time) bool { return t.expiresAt.Sub(now) > tokenDeadZone }

// mintFlight is one mint request and everybody who waits for it. The fields below
// done are written before done is closed, and only read after.
type mintFlight struct {
	cancel  context.CancelFunc
	done    chan struct{}
	learned []string // every credential that the reply held, whether or not it was accepted
	token   *tenantToken
	failure *handleFailure
}

// tokenCache holds the tenant tokens of one Client. httpClient.mu guards it.
//
// Invariants:
//  1. A token is returned only for the source, lifetime, capability, tenant and
//     generation that it was minted for. reset drops every token, and cached compares
//     what the entry itself says.
//  2. One mint at most is open per key and generation. A flight removes its own
//     pending entry and no other.
//  3. A flight of an older generation stores nothing.
//  4. A failed mint is never stored. An old token is used after one only when the
//     failure is transient and the token is still cached and usable.
//  5. unresolved counts the mint requests that have not settled, and a flight that
//     was canceled counts until its request has returned. reset leaves it alone, so
//     a reset is no way around maxPendingMints.
//  6. Times have the monotonic reading of time.Now. A wall clock that jumps changes
//     nothing.
//  7. Every caller that waited for a flight learns the credentials of its reply
//     before the caller goes on, whether the flight failed or not.
//  8. store ends whatever the tokens say: each eviction takes one element off the
//     list, and cacheEntry has the key of its slot in the map.
type tokenCache struct {
	generation uint64
	size       int // the largest TokenCacheSize of the Kai values of this Client
	entries    map[tokenKey]*list.Element
	order      *list.List // of *cacheEntry, the least recently used first
	pending    map[tokenKey]*mintFlight
	unresolved int
	now        func() time.Time // replaced by tests
}

// cacheEntry is a token and the key that entries has it under.
type cacheEntry struct {
	key   tokenKey
	token *tenantToken
}

func newTokenCache() tokenCache {
	return tokenCache{entries: map[tokenKey]*list.Element{}, order: list.New(), pending: map[tokenKey]*mintFlight{}, now: time.Now}
}

// reset starts a new generation and returns the flights that the caller cancels
// once it has left the lock.
func (t *tokenCache) reset() []*mintFlight {
	t.generation++
	flights := make([]*mintFlight, 0, len(t.pending))
	for _, flight := range t.pending {
		flights = append(flights, flight)
	}
	t.entries, t.pending = map[tokenKey]*list.Element{}, map[tokenKey]*mintFlight{}
	t.order.Init()
	return flights
}

func cancelAll(flights []*mintFlight) {
	for _, flight := range flights {
		flight.cancel()
	}
}

// cached returns the token of a key, or nil. An entry that says it is for another key
// or generation is dropped, and is none.
func (t *tokenCache) cached(key tokenKey) *tenantToken {
	element := t.entries[key]
	if element == nil {
		return nil
	}
	token := element.Value.(*cacheEntry).token
	if token.key != key || token.generation != t.generation {
		t.drop(key)
		return nil
	}
	return token
}

func (t *tokenCache) use(token *tenantToken) *tenantToken {
	t.order.MoveToBack(t.entries[token.key])
	return token
}

func (t *tokenCache) drop(key tokenKey) {
	if element := t.entries[key]; element != nil {
		t.order.Remove(element)
		delete(t.entries, key)
	}
}

func (t *tokenCache) store(token *tenantToken) {
	t.drop(token.key)
	for t.order.Len() >= t.size {
		oldest := t.order.Remove(t.order.Front()).(*cacheEntry)
		delete(t.entries, oldest.key)
	}
	t.entries[token.key] = t.order.PushBack(&cacheEntry{key: token.key, token: token})
}

// keepTokens makes room for the tokens of one more Kai.
func (c *httpClient) keepTokens(size int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens.size = max(c.tokens.size, size)
}

// mintToken asks for a token, and returns it with the credentials of the reply.
type mintToken func(ctx context.Context, op operation, key tokenKey) (token string, learned []string, failure *handleFailure)

// tenantToken returns a token for the key from the cache or from a mint, and waits
// for the mint until ctx ends. Nobody waits for room in the cache.
func (c *httpClient) tenantToken(ctx context.Context, op operation, key tokenKey, mint mintToken, learn func(credential string)) (*tenantToken, *handleFailure) {
	c.mu.Lock()
	if op.generation != c.tokens.generation {
		c.mu.Unlock()
		return nil, localFailure(errReconfigured())
	}
	entry, now := c.tokens.cached(key), c.tokens.now()
	if entry != nil && now.Before(entry.refreshAt) {
		defer c.mu.Unlock()
		return c.tokens.use(entry), nil
	}
	flight := c.tokens.pending[key]
	if flight == nil {
		if c.tokens.unresolved >= maxPendingMints {
			defer c.mu.Unlock()
			if entry != nil && entry.usable(now) {
				return c.tokens.use(entry), nil
			}
			return nil, localFailure(&KaizenError{Code: "TOKEN_MINT_BUSY", Message: "Too many tenant tokens are being minted. Try again shortly."})
		}
		flight = c.startMint(ctx, op, key, mint)
	}
	c.mu.Unlock()

	select {
	case <-flight.done:
	case <-ctx.Done(): // The mint goes on for the others.
		if err := op.check(); err != nil {
			return nil, localFailure(err)
		}
		return nil, localFailure(ctx.Err())
	}
	for _, credential := range flight.learned {
		learn(credential)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now = c.tokens.now()
	switch {
	case op.generation != c.tokens.generation:
		return nil, localFailure(errReconfigured())
	case flight.failure == nil:
		if !flight.token.usable(now) {
			return nil, localFailure(errTokenLifetime())
		}
		return flight.token, nil
	case entry != nil && flight.failure.transient() && c.tokens.cached(key) == entry && entry.usable(now):
		return c.tokens.use(entry), nil
	}
	return nil, flight.failure
}

func errTokenLifetime() error {
	return &KaizenError{Code: "TOKEN_LIFETIME", Message: "The tenant token has too little of its lifetime left to be sent. Try again."}
}

// startMint starts a flight. The caller holds the lock.
func (c *httpClient) startMint(ctx context.Context, op operation, key tokenKey, mint mintToken) *mintFlight {
	// The flight is not the caller's: it goes on when the caller leaves.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	flight := &mintFlight{cancel: cancel, done: make(chan struct{})}
	c.tokens.pending[key] = flight
	c.tokens.unresolved++
	startedAt := c.tokens.now()
	go func() {
		defer cancel()
		token, learned, failure := mint(ctx, op, key) // has returned only when the request has settled
		c.mu.Lock()
		defer c.mu.Unlock()
		defer close(flight.done)
		c.tokens.unresolved--
		if c.tokens.pending[key] == flight {
			delete(c.tokens.pending, key)
		}
		flight.learned, flight.failure = learned, failure
		if failure != nil {
			return
		}
		if op.generation != c.tokens.generation {
			flight.failure = localFailure(errReconfigured())
			return
		}
		life := time.Duration(key.ttlSeconds) * time.Second
		expiresAt := startedAt.Add(life - tokenIssueMargin)
		flight.token = &tenantToken{key: key, generation: op.generation, token: token, expiresAt: expiresAt, refreshAt: expiresAt.Add(-max(tokenLeastRefreshMargin, life/5))}
		c.tokens.store(flight.token)
	}()
	return flight
}

// evict forgets a token that the API refused, unless a newer one took its place.
func (c *httpClient) evict(op operation, refused *tenantToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.tokens.cached(refused.key); entry != nil && entry.token == refused.token && op.generation == c.tokens.generation {
		c.tokens.drop(refused.key)
	}
}
