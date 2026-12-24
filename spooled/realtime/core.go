package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

const (
	// connectTimeout bounds one connection attempt, the login included.
	connectTimeout = 30 * time.Second
	// idleTime is how long a connection may be silent before the client doubts it,
	// answerTime how long it then waits for a sign of life. The server sends one
	// every 30 seconds (WebSocket) or 15 seconds (SSE).
	idleTime   = 45 * time.Second
	answerTime = 15 * time.Second
)

// errRedial is returned by link.serve when the connection was closed on purpose
// to open a fresh one at once.
var errRedial = errors.New("connection replaced")

// errSilent ends a connection whose other end gives no sign of life.
var errSilent = errors.New("the server gives no sign of life")

// link is one established connection. serve reads it until it ends or ctx is
// done and closes it before it returns.
type link interface {
	serve(ctx context.Context) error
}

// attempt is one try to connect. err may be read once done is closed.
type attempt struct {
	done chan struct{}
	err  error
}

func newAttempt() *attempt { return &attempt{done: make(chan struct{})} }

// session is the time between Connect and Disconnect: one goroutine (core.run)
// that connects, reads, and connects again. Nothing outside that goroutine
// touches its connection, so a session that was ended cannot disturb the next
// one. core.mu guards next, wake and silenced.
type session struct {
	ctx    context.Context
	cancel context.CancelFunc
	// done is closed when the goroutine has ended and its connection is closed.
	done chan struct{}
	// silenced is set by Disconnect: nothing of this session is reported any more.
	silenced bool
	// next is the attempt in progress, or the one that follows the back-off.
	next *attempt
	// wake is not nil during a back-off; closing it starts the attempt at once.
	wake chan struct{}
}

// core is what the SSE and the WebSocket client share: the event handlers, the
// connection state, and the life of a connection.
type core struct {
	opts   ConnectionOptions
	prefix string
	// open makes one connection attempt.
	open func(ctx context.Context) (link, error)
	// idle and answerWait are idleTime and answerTime, except in tests.
	idle, answerWait time.Duration

	mu    sync.RWMutex
	state ConnectionState
	// current is the session Connect started, nil after Disconnect or when the
	// client gave up. last is the newest session, ended or not.
	current *session
	last    *session

	// refused is the access token the server refused last.
	refused string

	eventHandlers       map[EventType][]JobEventHandler
	queueEventHandlers  map[EventType][]QueueEventHandler
	workerEventHandlers map[EventType][]WorkerEventHandler
	allEventHandlers    []EventHandler
	stateChangeHandlers []StateChangeHandler

	// Callbacks never run on the session goroutine or under mu, so they may call
	// any method of the client, Connect and Disconnect included.
	eventCalls callbackQueue
	stateCalls callbackQueue
}

func newCore(opts ConnectionOptions, prefix string) *core {
	return &core{
		opts:                opts,
		prefix:              prefix,
		idle:                idleTime,
		answerWait:          answerTime,
		state:               StateDisconnected,
		eventHandlers:       make(map[EventType][]JobEventHandler),
		queueEventHandlers:  make(map[EventType][]QueueEventHandler),
		workerEventHandlers: make(map[EventType][]WorkerEventHandler),
	}
}

// connect starts a session, or joins the one that is running, and waits for the
// result of the first attempt. prepare runs under mu before the attempt; active
// says whether a session is running already.
func (c *core) connect(prepare func(active bool)) error {
	c.mu.Lock()
	s := c.current
	if s != nil && c.state == StateConnected {
		c.mu.Unlock()
		return nil
	}
	if prepare != nil {
		prepare(s != nil)
	}
	if s == nil {
		previous := c.last
		s = &session{done: make(chan struct{}), next: newAttempt()}
		s.ctx, s.cancel = context.WithCancel(context.Background())
		c.current, c.last = s, s
		c.setStateLocked(StateConnecting)
		go c.run(s, previous)
	} else if s.wake != nil {
		close(s.wake) // do not make the caller wait for the back-off
		s.wake = nil
	}
	a := s.next
	c.mu.Unlock()

	<-a.done
	return a.err
}

// Disconnect closes the connection and stops reconnecting. When it returns, the
// connection is closed and no further event is delivered; an event handler that
// is running at that moment may still finish. It is safe to call from any
// goroutine, event handlers included, and more than once.
func (c *core) Disconnect() error {
	c.mu.Lock()
	if s := c.current; s != nil {
		s.cancel()
		c.current = nil
		c.setStateLocked(StateDisconnected)
	}
	last := c.last
	if last != nil {
		last.silenced = true
	}
	c.mu.Unlock()

	if last != nil {
		<-last.done
	}
	return nil
}

// run is the goroutine of one session.
func (c *core) run(s *session, previous *session) {
	defer close(s.done)
	defer s.cancel()
	if previous != nil {
		<-previous.done // never two connections at a time
	}

	failures := 0
	connected := false // at some time
	for first := true; ; first = false {
		l, err := c.open(s.ctx)
		if err == nil {
			connected = true
			if s.ctx.Err() == nil {
				c.finishAttempt(s, StateConnected, nil)
			}
			connectedAt := time.Now()
			err = l.serve(s.ctx)
			// A connection that stayed up is not part of a failure streak. One that
			// is accepted and dropped at once is, or it would be opened again and
			// again without a growing delay.
			if time.Since(connectedAt) >= stableConnection {
				failures = 0
			}
		}
		if s.ctx.Err() != nil {
			c.finishAttempt(s, StateDisconnected, fmt.Errorf("disconnected while connecting: %w", context.Canceled))
			return
		}
		if errors.Is(err, errRedial) {
			continue
		}

		failures++
		var final *permanentError
		hopeless := errors.As(err, &final) || c.opts.MaxReconnectAttempts > 0 && failures > c.opts.MaxReconnectAttempts
		if hopeless || !c.opts.AutoReconnect || !connected && !c.opts.RetryFirstConnect {
			c.log("Not reconnecting: %v", err)
			// Connect returned the error of the first attempt to its caller.
			c.giveUp(s, err, hopeless && !first && !errors.Is(err, errJobFinished))
			return
		}
		delay := reconnectBackoff(c.opts.ReconnectDelay, c.opts.MaxReconnectDelay, failures)
		c.log("Reconnecting in %v (attempt %d): %v", delay, failures, err)
		c.pause(s, delay, err)
	}
}

// giveUp ends a session that Disconnect did not end. With report, the program gets
// the reason as an "error" event: nobody waits for the result of a reconnect.
func (c *core) giveUp(s *session, err error, report bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishAttemptLocked(s, StateDisconnected, err)
	if !report {
		return
	}
	now := time.Now()
	data, _ := json.Marshal(map[string]any{"message": err.Error(), "timestamp": now})
	c.eventCalls.add(func() { // not waited for: the handler may call Connect, which waits for this session
		c.mu.RLock()
		silenced := s.silenced
		c.mu.RUnlock()
		if !silenced {
			c.dispatchEvent(&Event{Type: EventError, Timestamp: now, Data: data})
		}
	})
}

// finishAttempt publishes how the current attempt ended and prepares the next.
func (c *core) finishAttempt(s *session, state ConnectionState, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishAttemptLocked(s, state, err)
}

func (c *core) finishAttemptLocked(s *session, state ConnectionState, err error) {
	if c.current == s { // Disconnect has set the state of an ended session
		c.setStateLocked(state)
		if state == StateDisconnected {
			c.current = nil
		}
	}
	s.next.err = err
	close(s.next.done)
	s.next = newAttempt()
	if state == StateDisconnected {
		s.next.err = err
		close(s.next.done)
	}
}

// pause reports a failed attempt and waits out the back-off. A Connect in the
// meantime ends it early.
func (c *core) pause(s *session, delay time.Duration, err error) {
	wake := make(chan struct{})
	c.mu.Lock()
	if c.state == StateConnected {
		// The connection was up and dropped: no caller waits for an attempt.
		if c.current == s {
			c.setStateLocked(StateReconnecting)
		}
	} else {
		c.finishAttemptLocked(s, StateReconnecting, err)
	}
	s.wake = wake
	c.mu.Unlock()

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-wake:
	case <-s.ctx.Done():
	}

	c.mu.Lock()
	s.wake = nil
	c.mu.Unlock()
}

// deliver hands one event to the handlers and waits until they are done, so a
// slow handler slows the reading down instead of filling the memory. Events of
// an ended session are dropped.
func (c *core) deliver(ctx context.Context, dispatch func()) {
	c.eventCalls.run(ctx, dispatch)
}

// State returns the current connection state.
func (c *core) State() ConnectionState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

// OnEvent registers a handler for all events. Handlers run one at a time, in
// the order the events arrived.
func (c *core) OnEvent(handler EventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allEventHandlers = append(c.allEventHandlers, handler)
}

// OnJobEvent registers a handler for job events.
func (c *core) OnJobEvent(eventType EventType, handler JobEventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	eventType = normalizeEventType(eventType)
	c.eventHandlers[eventType] = append(c.eventHandlers[eventType], handler)
}

// OnQueueEvent registers a handler for queue events.
func (c *core) OnQueueEvent(eventType EventType, handler QueueEventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	eventType = normalizeEventType(eventType)
	c.queueEventHandlers[eventType] = append(c.queueEventHandlers[eventType], handler)
}

// OnWorkerEvent registers a handler for worker events.
func (c *core) OnWorkerEvent(eventType EventType, handler WorkerEventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	eventType = normalizeEventType(eventType)
	c.workerEventHandlers[eventType] = append(c.workerEventHandlers[eventType], handler)
}

// OnStateChange registers a handler for state changes. The changes arrive one at
// a time, in the order they happened.
func (c *core) OnStateChange(handler StateChangeHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stateChangeHandlers = append(c.stateChangeHandlers, handler)
}

func (c *core) setStateLocked(state ConnectionState) {
	if c.state == state {
		return
	}
	c.state = state

	handlers := append([]StateChangeHandler(nil), c.stateChangeHandlers...)
	if len(handlers) == 0 {
		return
	}
	c.stateCalls.add(func() {
		for _, handler := range handlers {
			c.guard("State change handler", func() { handler(state) })
		}
	})
}

// dispatchEvent calls the handlers registered for event.
func (c *core) dispatchEvent(event *Event) {
	c.mu.RLock()
	allHandlers := append([]EventHandler(nil), c.allEventHandlers...)
	jobHandlers := append([]JobEventHandler(nil), c.eventHandlers[event.Type]...)
	queueHandlers := append([]QueueEventHandler(nil), c.queueEventHandlers[event.Type]...)
	workerHandlers := append([]WorkerEventHandler(nil), c.workerEventHandlers[event.Type]...)
	c.mu.RUnlock()

	for _, handler := range allHandlers {
		c.guard("Event handler", func() { handler(event) })
	}

	switch {
	case isJobEvent(event.Type) && len(jobHandlers) > 0:
		var jobEvent JobEvent
		if c.decodeData(event, &jobEvent) {
			for _, handler := range jobHandlers {
				c.guard("Job event handler", func() { handler(&jobEvent) })
			}
		}
	case isQueueEvent(event.Type) && len(queueHandlers) > 0:
		var queueEvent QueueEvent
		if c.decodeData(event, &queueEvent) {
			for _, handler := range queueHandlers {
				c.guard("Queue event handler", func() { handler(&queueEvent) })
			}
		}
	case isWorkerEvent(event.Type) && len(workerHandlers) > 0:
		var workerEvent WorkerEvent
		if c.decodeData(event, &workerEvent) {
			for _, handler := range workerHandlers {
				c.guard("Worker event handler", func() { handler(&workerEvent) })
			}
		}
	}
}

func (c *core) decodeData(event *Event, target any) bool {
	if err := json.Unmarshal(event.Data, target); err != nil {
		c.log("Failed to decode a %s event: %v", event.Type, err)
		return false
	}
	return true
}

// guard keeps a panic in a callback out of the client.
func (c *core) guard(what string, call func()) {
	defer func() {
		if r := recover(); r != nil {
			c.log("%s panic: %v", what, r)
		}
	}()
	call()
}

func (c *core) log(format string, args ...any) {
	if c.opts.Logger != nil {
		c.opts.Logger(format, args...)
	} else if c.opts.Debug {
		fmt.Printf("["+c.prefix+"] "+format+"\n", args...)
	}
}

// accessToken returns the configured access token, renewed by the token source
// when there is one. It is "" when only an API key is left to use.
func (c *core) accessToken(ctx context.Context) (string, error) {
	c.mu.RLock()
	refused := c.refused
	c.mu.RUnlock()

	if c.opts.TokenSource != nil {
		return c.opts.TokenSource(ctx, refused)
	}
	if c.opts.Token != "" && c.opts.Token == refused && c.opts.APIKey != "" {
		return "", nil // the token has expired; the key still works
	}
	return c.opts.Token, nil
}

// openAuthenticated calls open, and once more when the server refused the
// credential and there is another one to try. When the API refuses all there is, the
// error is permanent.
func (c *core) openAuthenticated(ctx context.Context, credential func(context.Context) (string, error),
	open func(ctx context.Context, credential string) (link, error)) (link, error) {
	used := ""
	var refusal error
	for {
		token, err := credential(ctx)
		if err != nil {
			return nil, finalIfRefused(fmt.Errorf("realtime authentication failed: %w", err))
		}
		if refusal != nil && token == used {
			if c.opts.TokenSource != nil {
				return nil, refusal // it may have a renewed one the next time
			}
			return nil, finalIfRefused(refusal)
		}
		l, err := open(ctx, token)
		var status *statusError
		if err == nil || !errors.As(err, &status) || !status.unauthorized() {
			return l, err
		}
		c.mu.Lock()
		c.refused = token
		c.mu.Unlock()
		if refusal != nil {
			return nil, finalIfRefused(err)
		}
		used, refusal = token, err
	}
}

// statusError is an answer other than an open stream.
type statusError struct {
	what   string
	status int
	target string // where a redirect pointed
	code   string // the error code in the answer
	// fromAPI is false for the answer of a proxy, which is an outage.
	fromAPI bool
}

// newStatusError reads the answer to a request that should have opened a stream or
// returned a token.
func newStatusError(what string, resp *http.Response) *statusError {
	code, fromAPI := httpx.ReadRefusal(resp)
	return &statusError{what: what, status: resp.StatusCode, target: httpx.RedirectTarget(resp), code: code, fromAPI: fromAPI}
}

func (e *statusError) Error() string {
	if e.target != "" {
		return fmt.Sprintf("%s: the server redirects to %s (status %d); redirects are not followed, correct the URL",
			e.what, e.target, e.status)
	}
	if e.code != "" {
		return fmt.Sprintf("%s with status: %d (%s)", e.what, e.status, e.code)
	}
	return fmt.Sprintf("%s with status: %d", e.what, e.status)
}

// unauthorized reports whether another credential may help. A 403 of a proxy is an
// outage, and a login for each of them would use up the budget for logins.
func (e *statusError) unauthorized() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden && e.fromAPI
}

// permanentError is a failure that trying again cannot change.
type permanentError struct{ error }

func (e *permanentError) Unwrap() error { return e.error }

// errJobFinished ends the stream of a job. It is not a failure.
var errJobFinished = errors.New("the job has reached its final status")

// finalIfRefused makes err permanent when the API itself refuses the request or the
// credential. The same status from a proxy is an outage.
func finalIfRefused(err error) error {
	status := 0
	var answer *statusError
	if errors.As(err, &answer) && answer.fromAPI {
		status = answer.status
	} else if apiErr, ok := httpx.AsAPIError(err); ok && httpx.FromAPI(err) { // from a TokenSource
		status = apiErr.StatusCode
	}
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return &permanentError{err}
	}
	return err
}

// callbackQueue runs callbacks one at a time, in the order they were added. Its
// goroutine ends by itself when the queue is empty.
type callbackQueue struct {
	mu      sync.Mutex
	pending []func()
	running bool
}

func (q *callbackQueue) add(call func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pending = append(q.pending, call)
	if !q.running {
		q.running = true
		go q.drain()
	}
}

// run adds a call and waits until it is done. A call whose ctx is done before
// its turn is skipped, and run stops waiting.
func (q *callbackQueue) run(ctx context.Context, call func()) {
	done := make(chan struct{})
	q.add(func() {
		defer close(done)
		if ctx.Err() == nil {
			call()
		}
	})
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (q *callbackQueue) drain() {
	empty := false
	defer func() {
		if !empty { // runtime.Goexit in a callback ended this goroutine
			go q.drain()
		}
	}()
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.pending = nil
			q.running = false
			empty = true
			q.mu.Unlock()
			return
		}
		call := q.pending[0]
		q.pending[0] = nil
		q.pending = q.pending[1:]
		q.mu.Unlock()
		call()
	}
}
