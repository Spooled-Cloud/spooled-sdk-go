package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

const (
	// commandTimeout bounds the sending of one command.
	commandTimeout = 10 * time.Second
	// closeGrace is how long Disconnect waits for the server's half of the closing
	// handshake.
	closeGrace = time.Second
)

// WebSocketClient implements RealtimeClient using WebSocket.
type WebSocketClient struct {
	*core
	httpClient *http.Client

	// tokens caches the JWT exchanged from an API key so reconnects reuse it
	// instead of logging in every time. Unused when an access token is set.
	tokens tokenCache

	// commandMu is held while the subscriptions and the connection's knowledge of
	// them change together, so that no subscription falls between two connections.
	// It is taken before core.mu.
	commandMu sync.Mutex
	link      *wsLink // the open connection; guarded by commandMu

	// Guarded by core.mu.
	subscriptions map[string]SubscriptionFilter
	// filtered is true from the first Subscribe on: without a subscription left,
	// nothing is delivered.
	filtered bool
}

// NewWebSocketClient creates a new WebSocket realtime client.
func NewWebSocketClient(opts ConnectionOptions) *WebSocketClient {
	if opts.WSURL == "" {
		opts.WSURL = DefaultConnectionOptions().WSURL
	}
	opts.applyDefaults()

	c := &WebSocketClient{
		core:          newCore(opts, "spooled-ws"),
		httpClient:    &http.Client{CheckRedirect: httpx.RefuseRedirect},
		subscriptions: make(map[string]SubscriptionFilter),
	}
	c.open = func(ctx context.Context) (link, error) {
		ctx, cancel := context.WithTimeout(ctx, connectTimeout)
		defer cancel()
		return c.openAuthenticated(ctx, c.resolveToken, c.dial)
	}
	return c
}

// Connect opens the WebSocket and waits for the result of the first attempt.
//
// When it fails, Connect returns the error and the client is disconnected; call it
// again, or set RetryFirstConnect. Once connected, the client keeps the connection
// open until Disconnect is called: it reconnects after every drop, unless
// DisableAutoReconnect is set. Only when the API refuses the credential for good does
// it end by itself, with an EventError that says why. Calling Connect while the
// client is reconnecting tries at once.
//
// The server begins to listen for events a moment after the connection is up and
// then sends a ping (EventPing). An event before that is not delivered: wait for
// the ping before you create a job whose events you must not miss.
func (c *WebSocketClient) Connect() error { return c.connect(nil) }

// resolveToken returns the JWT to place in the ?token= query parameter of the
// WebSocket URL: the access token if there is one, otherwise a JWT that the login
// endpoint issues for the API key.
//
// The /ws endpoint authenticates ONLY via this parameter. It does not read the
// Authorization header for the upgrade and never reads X-API-Key.
func (c *WebSocketClient) resolveToken(ctx context.Context) (string, error) {
	token, err := c.accessToken(ctx)
	if err != nil || token != "" {
		return token, err
	}
	if c.opts.APIKey == "" {
		return "", errors.New("no authentication configured: set an access token or API key")
	}

	// Reuse a cached JWT across reconnects; only hit the (rate-limited) login
	// endpoint when the cache is empty, the token is at/near expiry, or the
	// server previously rejected it. The cache lock is held across the login so
	// a reconnect storm coalesces into a single request instead of a 429 flood.
	return c.tokens.getOrLogin(time.Now(), func() (string, error) {
		return realtimeLogin(ctx, c.opts.BaseURL, c.opts.APIKey)
	})
}

// dial opens the WebSocket once and installs the subscriptions on it.
func (c *WebSocketClient) dial(ctx context.Context, token string) (link, error) {
	// Log the base URL without the token to avoid leaking credentials.
	c.log("Connecting to WebSocket: %s", c.opts.WSURL)

	dialURL, err := appendQueryParam(c.opts.WSURL, "token", token)
	if err != nil {
		return nil, &permanentError{fmt.Errorf("invalid websocket url: %w", err)}
	}

	conn, resp, err := websocket.Dial(ctx, dialURL, &websocket.DialOptions{HTTPClient: c.httpClient})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			failure := newStatusError("websocket dial failed", resp)
			// Drop a JWT the server rejected, so the next attempt logs in again.
			// Other failures leave the cache alone: an outage must not cause a login
			// on every retry.
			if failure.unauthorized() {
				c.tokens.invalidate()
			}
			return nil, failure
		}
		// A *url.Error repeats the URL, and this one carries the token.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("websocket dial failed: %w", err)
	}

	// coder/websocket reads at most 32 KiB per message unless told otherwise, and
	// a job.completed event carries the whole job result. An oversized message
	// closes the connection, so raise the limit.
	conn.SetReadLimit(int64(c.opts.MaxMessageBytes))

	l := &wsLink{client: c, conn: conn, opened: time.Now()}
	if err := c.installSubscriptions(ctx, l); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	return l, nil
}

// Subscribe adds a filter: from the first Subscribe on, an event is delivered
// when it matches at least one subscription. An empty filter matches every event.
//
// It may be called at any time. While the client is not connected the filter is
// remembered and used by the next connection, and every reconnect installs it
// again. The server sends no acknowledgement, so Subscribe does not wait for one.
//
// The server narrows the stream by QueueName and JobID. WorkerID and Events are
// applied by the client, which also holds back events that the server sent before
// it knew the filter.
func (c *WebSocketClient) Subscribe(filter SubscriptionFilter) error {
	filter.Events = append([]string(nil), filter.Events...)

	c.commandMu.Lock()
	defer c.commandMu.Unlock()

	c.mu.Lock()
	c.subscriptions[subscriptionKey(filter)] = filter
	c.filtered = true
	c.mu.Unlock()

	l := c.link
	switch {
	case l == nil || l.wide:
		return nil
	case filter.onServer():
		l.narrowed = true
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		defer cancel()
		err := l.send(ctx, wsCommand{Cmd: "subscribe", Queue: filter.QueueName, JobID: filter.JobID})
		if err != nil && c.opts.AutoReconnect {
			c.log("Subscribing after the reconnect: %v", err)
			return nil
		}
		return err
	case l.narrowed:
		// The server leaves out events this filter wants, and it has no command for
		// "everything again": only a new connection has.
		l.redial.Store(true)
		_ = l.conn.CloseNow()
	default:
		l.wide = true
	}
	return nil
}

// Unsubscribe removes a filter that was given to Subscribe. When the last one is
// removed, nothing is delivered until the next Subscribe; Subscribe with an empty
// filter to receive every event again.
func (c *WebSocketClient) Unsubscribe(filter SubscriptionFilter) error {
	c.commandMu.Lock()
	defer c.commandMu.Unlock()

	// The server's unsubscribe takes a missing field as "any", so it would also
	// remove narrower filters that are still wanted. Then the client alone holds
	// the events back.
	stillNeeded := false
	c.mu.Lock()
	delete(c.subscriptions, subscriptionKey(filter))
	for _, other := range c.subscriptions {
		if (filter.QueueName == "" || filter.QueueName == other.QueueName) &&
			(filter.JobID == "" || filter.JobID == other.JobID) {
			stillNeeded = true
		}
	}
	c.mu.Unlock()

	l := c.link
	if l == nil || l.wide || stillNeeded || !filter.onServer() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	err := l.send(ctx, wsCommand{Cmd: "unsubscribe", Queue: filter.QueueName, JobID: filter.JobID})
	if err != nil && c.opts.AutoReconnect {
		return nil // the next connection starts without the filter
	}
	return err
}

// installSubscriptions tells a new connection what to send and makes it the one
// that Subscribe and Unsubscribe talk to.
func (c *WebSocketClient) installSubscriptions(ctx context.Context, l *wsLink) error {
	c.commandMu.Lock()
	defer c.commandMu.Unlock()

	c.mu.RLock()
	filters := make([]SubscriptionFilter, 0, len(c.subscriptions))
	for _, filter := range c.subscriptions {
		filters = append(filters, filter)
		if !filter.onServer() {
			l.wide = true
		}
	}
	c.mu.RUnlock()

	if !l.wide {
		for _, filter := range filters {
			if err := l.send(ctx, wsCommand{Cmd: "subscribe", Queue: filter.QueueName, JobID: filter.JobID}); err != nil {
				return err
			}
			l.narrowed = true
		}
	}
	c.link = l
	return nil
}

func (c *WebSocketClient) handleMessage(data []byte) {
	c.log("Received message: %s", string(data))

	// Parse as an event. The server tags events with a "type" field (and nests
	// the payload under "data"); it does not acknowledge subscribe/unsubscribe,
	// so there are no command responses to route here.
	event, err := decodeEvent(data)
	if err != nil {
		c.log("Failed to parse event: %v", err)
		return
	}

	// Normalize the server's PascalCase event type (e.g. "JobCreated") to the
	// SDK's canonical dotted EventType before dispatching typed handlers.
	event.Type = normalizeEventType(event.Type)

	if c.wants(&event) {
		c.dispatchEvent(&event)
	}
}

// wants applies the subscriptions on the client as well. The server sends
// everything until it has read the first subscribe command, some servers also after
// the last filter was removed, and none of them knows the WorkerID and Events
// filters.
func (c *WebSocketClient) wants(event *Event) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.filtered || concernsConnection(event.Type) {
		return true
	}
	for _, filter := range c.subscriptions {
		if filter.matches(event) {
			return true
		}
	}
	return false
}

// wsLink is one open WebSocket.
type wsLink struct {
	client *WebSocketClient
	conn   *websocket.Conn
	redial atomic.Bool
	silent atomic.Bool // see watch
	// waiting is since when serve has been waiting for a message, in nanoseconds
	// after opened, and 0 while a handler has the last one.
	waiting atomic.Int64
	opened  time.Time

	// Guarded by client.commandMu. narrowed: the server has filters of ours. wide:
	// a filter the server cannot apply is in use, so it must go on sending
	// everything.
	narrowed bool
	wide     bool
}

func (l *wsLink) send(ctx context.Context, cmd wsCommand) error {
	data, err := json.Marshal(cmd)
	if err != nil {
		return fmt.Errorf("failed to marshal %s command: %w", cmd.Cmd, err)
	}
	if err := l.conn.Write(ctx, websocket.MessageText, data); err != nil {
		return fmt.Errorf("failed to send %s command: %w", cmd.Cmd, err)
	}
	return nil
}

// serve reads the socket until it ends, or says goodbye when ctx is done.
func (l *wsLink) serve(ctx context.Context) error {
	c := l.client
	readCtx, stopReading := context.WithCancel(context.Background())
	readEnded := make(chan struct{})
	closed := make(chan struct{})
	watched := make(chan struct{})
	go func() { defer close(watched); l.watch(readEnded) }()
	go func() {
		defer close(closed)
		select {
		case <-readEnded:
			_ = l.conn.CloseNow()
		case <-ctx.Done():
			grace := time.AfterFunc(closeGrace, stopReading)
			_ = l.conn.Close(websocket.StatusNormalClosure, "client disconnect")
			grace.Stop()
		}
	}()
	defer func() {
		close(readEnded)
		<-closed
		<-watched // the closed connection ends a ping
		stopReading()
		c.commandMu.Lock()
		if c.link == l {
			c.link = nil
		}
		c.commandMu.Unlock()
	}()

	for {
		l.waiting.Store(max(1, int64(time.Since(l.opened))))
		_, data, err := l.conn.Read(readCtx)
		l.waiting.Store(0)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case l.redial.Load():
			return errRedial
		case l.silent.Load():
			return errSilent
		case err != nil:
			return fmt.Errorf("websocket read failed: %w", err)
		}
		c.deliver(ctx, func() { c.handleMessage(data) })
	}
}

// watch closes the connection when the other end is gone without a word: a server
// that lost its network, or a proxy that forgot the connection. Otherwise the
// client would wait for events for ever and call itself connected. Any WebSocket
// server answers a ping, and the answer is read while serve waits for a message.
func (l *wsLink) watch(readEnded <-chan struct{}) {
	c := l.client
	ticker := time.NewTicker(c.idle / 3)
	defer ticker.Stop()
	for {
		select {
		case <-readEnded:
			return
		case <-ticker.C:
		}
		since := l.waiting.Load()
		if since == 0 || time.Since(l.opened)-time.Duration(since) < c.idle {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), c.answerWait)
		err := l.conn.Ping(ctx)
		cancel()
		if err != nil && l.waiting.Load() == since { // no message has come either
			l.silent.Store(true)
			_ = l.conn.CloseNow()
			return
		}
	}
}
