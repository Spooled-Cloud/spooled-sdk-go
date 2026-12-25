package realtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// SSEClient implements RealtimeClient using Server-Sent Events.
// Note: SSE is unidirectional - subscriptions must be set at connection time.
type SSEClient struct {
	*core
	httpClient *http.Client

	// What to listen to; guarded by core.mu.
	path   string // the stream's path under BaseURL
	jobID  string // set for the stream of one job
	filter *SubscriptionFilter
}

const eventsPath = "/api/v1/events"

// NewSSEClient creates a new SSE realtime client.
func NewSSEClient(opts ConnectionOptions) *SSEClient {
	opts.applyDefaults()

	c := &SSEClient{
		core:       newCore(opts, "spooled-sse"),
		path:       eventsPath,
		httpClient: &http.Client{CheckRedirect: httpx.RefuseRedirect}, // no timeout: a stream stays open
	}
	c.open = func(ctx context.Context) (link, error) {
		return c.openAuthenticated(ctx, c.credential, c.dial)
	}
	return c
}

// Connect opens the event stream and waits for the result of the first attempt.
//
// When it fails, Connect returns the error and the client is disconnected; call it
// again, or set RetryFirstConnect. Once connected, the client keeps the stream open
// until Disconnect is called: it reconnects after every drop, unless
// DisableAutoReconnect is set. Only when the API refuses the credential or the
// request for good does it end by itself, with an EventError that says why. Calling
// Connect while the client is reconnecting tries at once.
//
// Connect asks for every event; use ConnectWithFilter to receive only some. On a
// client that is already connecting, connected or reconnecting it keeps the
// current filter.
func (c *SSEClient) Connect() error {
	return c.connect(func(active bool) {
		if !active {
			c.path, c.jobID, c.filter = eventsPath, "", nil
		}
	})
}

// ConnectWithFilter is Connect with a filter. To change the filter of a
// connected client, call Disconnect first.
//
// QueueName, JobID and Events are applied by the server. WorkerID is applied by
// the client: only events that name this worker are delivered.
func (c *SSEClient) ConnectWithFilter(filter *SubscriptionFilter) error {
	if filter != nil {
		copied := *filter
		copied.Events = append([]string(nil), filter.Events...)
		filter = &copied
	}
	return c.connect(func(bool) {
		c.path, c.jobID, c.filter = eventsPath, "", filter
	})
}

// ConnectToJob follows one job (GET /events/jobs/{id}): a job.status_changed
// event with the current status first, then one for every change. The client
// disconnects by itself when the job has reached its final status. A job that
// does not exist is an error.
func (c *SSEClient) ConnectToJob(jobID string) error {
	segment, err := httpx.IDSegment("job id", jobID)
	if err != nil {
		return err
	}
	return c.connect(func(bool) {
		c.path, c.jobID, c.filter = eventsPath+"/jobs/"+segment, jobID, nil
	})
}

// ConnectToQueue follows the job counts of one queue (GET /events/queues/{name}):
// a queue.stats event every few seconds, see QueueEvent.
func (c *SSEClient) ConnectToQueue(queueName string) error {
	segment, err := httpx.NameSegment("queue name", queueName)
	if err != nil {
		return err
	}
	return c.connect(func(bool) {
		c.path, c.jobID, c.filter = eventsPath+"/queues/"+segment, "", nil
	})
}

// Subscribe is not supported for SSE - use ConnectWithFilter instead.
func (c *SSEClient) Subscribe(filter SubscriptionFilter) error {
	return fmt.Errorf("SSE does not support runtime subscriptions; use ConnectWithFilter instead")
}

// Unsubscribe is not supported for SSE.
func (c *SSEClient) Unsubscribe(filter SubscriptionFilter) error {
	return fmt.Errorf("SSE does not support runtime unsubscriptions; reconnect with a new filter")
}

// credential is the bearer credential for the stream: the access token if there
// is one, otherwise the API key.
func (c *SSEClient) credential(ctx context.Context) (string, error) {
	token, err := c.accessToken(ctx)
	if err != nil || token != "" {
		return token, err
	}
	return c.opts.APIKey, nil
}

// dial opens the stream once.
func (c *SSEClient) dial(ctx context.Context, credential string) (link, error) {
	c.mu.RLock()
	jobID := c.jobID
	c.mu.RUnlock()
	sseURL := c.buildSSEURL()
	c.log("Connecting to SSE: %s", sseURL)

	// The stream may stay open for as long as it likes, but the server has to
	// begin its answer in time.
	streamCtx, cancel := context.WithCancel(ctx)
	late := time.AfterFunc(connectTimeout, cancel)

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, sseURL, nil)
	if err != nil {
		late.Stop()
		cancel()
		return nil, &permanentError{fmt.Errorf("failed to create SSE request: %w", err)}
	}

	// The SSE data plane authenticates via a Bearer token - a JWT or the raw API
	// key - and does NOT read X-API-Key. Always use the header: the legacy
	// ?api_key= query form put the long-lived key into proxy and CDN access logs
	// and tracing spans.
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")

	resp, err := c.httpClient.Do(req)
	inTime := late.Stop()
	if err != nil {
		cancel()
		if !inTime && ctx.Err() == nil {
			return nil, fmt.Errorf("SSE connection failed: no answer within %v", connectTimeout)
		}
		return nil, fmt.Errorf("SSE connection failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer cancel()
		defer resp.Body.Close()
		bodyLate := time.AfterFunc(connectTimeout, cancel)
		defer bodyLate.Stop()
		failure := newStatusError("SSE connection failed", resp)
		// The same request would be refused again, however long the client waits.
		if failure.fromAPI && (failure.status == http.StatusBadRequest || jobID != "" && failure.status == http.StatusNotFound) {
			return nil, &permanentError{failure}
		}
		return nil, failure
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		_ = resp.Body.Close()
		cancel()
		return nil, errors.New("SSE connection failed: the server sent a web page instead of an event stream")
	}
	return &sseLink{client: c, body: resp.Body, cancel: cancel, jobID: jobID}, nil
}

func (c *SSEClient) buildSSEURL() string {
	c.mu.RLock()
	filter := c.filter
	path := c.path
	c.mu.RUnlock()
	sseURL := strings.TrimSuffix(c.opts.BaseURL, "/") + path

	// The credential travels in the Authorization header only, never the URL.
	params := url.Values{}
	if filter != nil {
		if filter.QueueName != "" {
			params.Set("queue", filter.QueueName)
		}
		if filter.JobID != "" {
			params.Set("job_id", filter.JobID)
		}
		if len(filter.Events) > 0 {
			names := make([]string, len(filter.Events))
			for i, name := range filter.Events {
				names[i] = serverEventName(name)
			}
			params.Set("events", strings.Join(names, ","))
		}
	}
	if len(params) > 0 {
		sseURL += "?" + params.Encode()
	}
	return sseURL
}

// sseLink is one open event stream.
type sseLink struct {
	client *SSEClient
	body   io.ReadCloser
	cancel context.CancelFunc
	jobID  string
}

// serve reads the stream until it ends. The request's context, a child of ctx,
// ends a read that is waiting.
func (l *sseLink) serve(ctx context.Context) error {
	defer l.cancel()
	defer l.body.Close()
	c := l.client

	// One SSE line carries a whole event (data: {...}), and job.completed includes
	// the job result. The default 64 KiB scanner token made one large result drop
	// the stream, and with reconnect on it then looped on the same event.
	scanner := bufio.NewScanner(l.body)
	initial := 64 * 1024
	if initial > c.opts.MaxMessageBytes {
		initial = c.opts.MaxMessageBytes // the scanner's limit is the larger of max and the buffer's capacity
	}
	scanner.Buffer(make([]byte, 0, initial), c.opts.MaxMessageBytes)
	var eventType string
	var data strings.Builder

	// A server that is gone without a word leaves the stream open for ever. What it
	// sends at regular times (comments, its health, the counts of a queue) tells it
	// from one that has nothing to say: once that comes, its absence means that
	// nobody is there. The API's greeting promises such signs; of other comments
	// the first one does not. Until the first event the client also expects one of these signs, so that a stream that dies as soon as it
	// is open is noticed. The time a handler takes does not count.
	quiet := time.AfterFunc(time.Hour, l.cancel)
	quiet.Stop()
	defer quiet.Stop()
	regular, comments, anEvent := false, 0, false
	var longest time.Duration // the longest pause so far

	for {
		watching := regular || !anEvent
		if watching {
			quiet.Reset(max(c.idle+c.answerWait, 3*longest))
		}
		began := time.Now()
		more := scanner.Scan()
		if watching && !quiet.Stop() && ctx.Err() == nil {
			return errSilent
		}
		if !more {
			break
		}
		line := scanner.Text()
		longest = max(longest, time.Since(began))

		// Empty line signals end of event
		if line == "" {
			if data.Len() > 0 {
				event := c.decodeSSEEvent(eventType, data.String())
				anEvent = true
				regular = regular || event.Type == EventSystemHealth || event.Type == EventPing || event.Type == EventQueueStats
				c.deliver(ctx, func() { c.handleEvent(&event) })
				if l.finishedBy(&event) {
					return &permanentError{errJobFinished}
				}
			}
			// Reset even when the event had no data, so an "event:" line cannot
			// leak its type onto the next event.
			eventType = ""
			data.Reset()
			continue
		}

		// Parse SSE fields
		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteString("\n")
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		} else if strings.HasPrefix(line, ":") {
			// The API greets with ": connected". A server that does so also sends
			// something at regular times from the start, at the latest a comment
			// after 15 seconds without an event.
			regular = regular || strings.TrimSpace(line[1:]) == "connected"
			// Comment line, ignore (often used for keep-alive)
			c.log("SSE comment: %s", line)
			comments++
			regular = regular || comments > 1
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("SSE read error: %w", err)
	}
	return errors.New("the server closed the stream")
}

// finishedBy reports whether event is the last one of a job stream. The server
// closes the stream after it; opening it again would only repeat the event.
func (l *sseLink) finishedBy(event *Event) bool {
	if l.jobID == "" {
		return false
	}
	switch event.Type {
	case EventError: // "Job not found": deleted while it was followed
		return true
	case EventJobStatusChanged:
		var change JobEvent
		if json.Unmarshal(event.Data, &change) != nil {
			return false
		}
		switch change.Status {
		case "completed", "failed", "deadletter", "cancelled":
			return true
		}
	}
	return false
}

func (c *SSEClient) decodeSSEEvent(eventType string, data string) Event {
	c.log("Received SSE event: type=%s data=%s", eventType, data)

	// Parse the event data as JSON
	event, err := decodeEvent([]byte(data))
	if err != nil {
		// If data is not valid JSON, try wrapping it
		event = Event{
			Type:      EventType(eventType),
			Timestamp: time.Now(),
			Data:      json.RawMessage(data),
		}
	}

	// If no event type from JSON body, fall back to the SSE `event:` line type.
	if eventType != "" && event.Type == "" {
		event.Type = EventType(eventType)
	}

	// Normalize the server's event type (PascalCase in the JSON body, or a dotted
	// SSE `event:` name) to the SDK's canonical dotted EventType before dispatch.
	event.Type = normalizeEventType(event.Type)
	return event
}

func (c *SSEClient) handleSSEEvent(eventType string, data string) {
	event := c.decodeSSEEvent(eventType, data)
	c.handleEvent(&event)
}

// handleEvent applies the part of the filter that the server does not know.
func (c *SSEClient) handleEvent(event *Event) {
	c.mu.RLock()
	filter := c.filter
	c.mu.RUnlock()
	if filter != nil && filter.WorkerID != "" && !concernsConnection(event.Type) {
		if !(SubscriptionFilter{WorkerID: filter.WorkerID}).matches(event) {
			return
		}
	}
	c.dispatchEvent(event)
}
