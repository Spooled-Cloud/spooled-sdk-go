// Package realtime provides SSE and WebSocket clients for real-time Spooled events.
package realtime

import (
	"context"
	"encoding/json"
	"time"
)

// ConnectionState represents the state of a realtime connection.
type ConnectionState string

const (
	StateDisconnected ConnectionState = "disconnected"
	StateConnecting   ConnectionState = "connecting"
	StateConnected    ConnectionState = "connected"
	StateReconnecting ConnectionState = "reconnecting"
)

// EventType represents the type of realtime event.
type EventType string

const (
	// Canonical event types emitted by the server. The server tags these with
	// PascalCase variant names on the wire (e.g. "JobStatusChange"); the SDK
	// normalizes them to the dotted names below before dispatch. See
	// normalizeEventType and serverEventTypeMap.
	EventJobStatusChanged   EventType = "job.status_changed"
	EventJobCreated         EventType = "job.created"
	EventJobCompleted       EventType = "job.completed"
	EventJobFailed          EventType = "job.failed"
	EventQueueStats         EventType = "queue.stats"
	EventWorkerHeartbeat    EventType = "worker.heartbeat"
	EventWorkerRegistered   EventType = "worker.registered"
	EventWorkerDeregistered EventType = "worker.deregistered"
	EventSystemHealth       EventType = "system.health"
	EventPing               EventType = "ping"
	EventError              EventType = "error"

	// Additional event names retained for backward compatibility. These are not
	// currently emitted by the server but remain valid handler registration keys.
	EventJobStarted     EventType = "job.started"
	EventJobRetrying    EventType = "job.retrying"
	EventJobProgress    EventType = "job.progress"
	EventQueuePaused    EventType = "queue.paused"
	EventQueueResumed   EventType = "queue.resumed"
	EventWorkerJoined   EventType = "worker.joined"
	EventWorkerLeft     EventType = "worker.left"
	EventWorkerActive   EventType = "worker.active"
	EventWorkerInactive EventType = "worker.inactive"
)

// serverEventTypeMap maps the event `type` values the server puts on the wire to
// the SDK's canonical dotted EventType names. The server emits PascalCase
// variant names (e.g. "JobCreated"); the SSE transport additionally labels the
// stream with dotted event names from the server's own event_type() (which uses
// "job.status" for a status change). Both forms are mapped to the same canonical
// EventType so typed handlers registered against the dotted names fire
// regardless of which transport or spelling the server used.
var serverEventTypeMap = map[EventType]EventType{
	// PascalCase variants (WebSocket + SSE data body `type` field).
	"JobStatusChange":    EventJobStatusChanged,
	"JobCreated":         EventJobCreated,
	"JobCompleted":       EventJobCompleted,
	"JobFailed":          EventJobFailed,
	"QueueStats":         EventQueueStats,
	"WorkerHeartbeat":    EventWorkerHeartbeat,
	"WorkerRegistered":   EventWorkerRegistered,
	"WorkerDeregistered": EventWorkerDeregistered,
	"SystemHealth":       EventSystemHealth,
	"Ping":               EventPing,
	"Error":              EventError,
	// SSE dotted event-line name that differs from the canonical name.
	"job.status": EventJobStatusChanged,
}

// normalizeEventType maps a raw server event type to the SDK's canonical dotted
// EventType. Values that are already canonical (or unrecognized) are returned
// unchanged so both current dotted names and future/custom event kinds still
// reach catch-all (OnEvent) handlers.
func normalizeEventType(raw EventType) EventType {
	if mapped, ok := serverEventTypeMap[raw]; ok {
		return mapped
	}
	return raw
}

// serverEventName is the name of an event in the server's `events` filter. The
// server knows a status change as "job.status"; asked for this SDK's
// "job.status_changed", it sent nothing at all.
func serverEventName(name string) string {
	if canonical := normalizeEventType(EventType(name)); canonical != EventJobStatusChanged {
		return string(canonical)
	}
	return "job.status"
}

// Event represents a realtime event from the Spooled API.
type Event struct {
	Type EventType `json:"type"`
	// Timestamp is when the server emitted the event. The server sends it
	// inside data ({"type": ..., "data": {..., "timestamp": ...}}); the SSE
	// and WebSocket clients read it from there when the event has no
	// top-level timestamp.
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

// decodeEvent decodes a server event and fills Timestamp from data.timestamp
// when the top-level field is absent. It is a function rather than an
// UnmarshalJSON method on Event, because such a method would be promoted to
// any user struct that embeds Event and take over decoding of the whole
// struct, dropping its other fields.
func decodeEvent(data []byte) (Event, error) {
	var e Event
	if err := json.Unmarshal(data, &e); err != nil {
		return Event{}, err
	}
	if e.Timestamp.IsZero() && len(e.Data) > 0 {
		var inner struct {
			Timestamp *time.Time `json:"timestamp"`
		}
		if json.Unmarshal(e.Data, &inner) == nil && inner.Timestamp != nil {
			e.Timestamp = *inner.Timestamp
		}
	}
	return e, nil
}

// JobEvent contains data for job-related events.
type JobEvent struct {
	JobID     string `json:"job_id"`
	QueueName string `json:"queue_name"`
	// Status is the job's status. On job.status_changed the server sends
	// old_status and new_status and no "status", so Status is filled from
	// NewStatus; a handler comparing e.Status to "processing" therefore works.
	Status string `json:"status"`
	// OldStatus and NewStatus are sent with job.status_changed.
	OldStatus  string  `json:"old_status,omitempty"`
	NewStatus  string  `json:"new_status,omitempty"`
	Priority   int     `json:"priority,omitempty"`
	RetryCount int     `json:"retry_count,omitempty"`
	Error      string  `json:"error,omitempty"`
	Progress   float64 `json:"progress,omitempty"`
	// DurationMs is how long the job ran; sent with job.completed.
	DurationMs int64 `json:"duration_ms,omitempty"`
	// Result is the job result when it is a JSON object, and nil otherwise.
	// RawResult has the result whatever its JSON type; a non-object result used to
	// make the whole event fail to decode and silently disappear.
	Result      map[string]any    `json:"-"`
	RawResult   any               `json:"result,omitempty"`
	WorkerID    string            `json:"worker_id,omitempty"`
	Timestamp   time.Time         `json:"timestamp,omitempty"`
	ScheduledAt *time.Time        `json:"scheduled_at,omitempty"`
	StartedAt   *time.Time        `json:"started_at,omitempty"`
	CompletedAt *time.Time        `json:"completed_at,omitempty"`
	FailedAt    *time.Time        `json:"failed_at,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// UnmarshalJSON decodes a job event, mapping new_status onto Status and keeping a
// non-object result instead of failing the event.
func (e *JobEvent) UnmarshalJSON(data []byte) error {
	type jobEventAlias JobEvent
	if err := json.Unmarshal(data, (*jobEventAlias)(e)); err != nil {
		return err
	}
	if e.Status == "" {
		e.Status = e.NewStatus
	}
	e.Result, _ = e.RawResult.(map[string]any)
	return nil
}

// QueueEvent contains data for queue-related events.
type QueueEvent struct {
	QueueName string `json:"queue_name"`
	Reason    string `json:"reason,omitempty"`
	// Pending, Processing, Completed and Failed are the queue's job counts, sent
	// with queue.stats. Failed includes dead-lettered jobs.
	Pending    int64     `json:"pending,omitempty"`
	Processing int64     `json:"processing,omitempty"`
	Completed  int64     `json:"completed,omitempty"`
	Failed     int64     `json:"failed,omitempty"`
	Timestamp  time.Time `json:"timestamp,omitempty"`
}

// WorkerEvent contains data for worker-related events.
type WorkerEvent struct {
	WorkerID   string    `json:"worker_id"`
	QueueName  string    `json:"queue_name"`
	Hostname   string    `json:"hostname,omitempty"`
	Version    string    `json:"version,omitempty"`
	LastSeenAt time.Time `json:"last_seen_at,omitempty"`
	// Status and CurrentJobID are sent with worker.heartbeat.
	Status       string    `json:"status,omitempty"`
	CurrentJobID string    `json:"current_job_id,omitempty"`
	Timestamp    time.Time `json:"timestamp,omitempty"`
}

// SubscriptionFilter specifies which events to receive. An event has to fit
// every field that is set; one that does not carry a field you ask for (a worker
// event has no job, a job event names no worker) does not fit. ping, error and
// system.health events concern the connection and always pass.
type SubscriptionFilter struct {
	QueueName string `json:"queue_name,omitempty"`
	JobID     string `json:"job_id,omitempty"`
	WorkerID  string `json:"worker_id,omitempty"`
	// Events are event types, such as string(EventJobCompleted).
	Events []string `json:"events,omitempty"`
}

// ConnectionOptions configures a realtime connection.
type ConnectionOptions struct {
	// BaseURL is the base API URL (e.g., "https://api.spooled.cloud")
	BaseURL string
	// WSURL is the WebSocket URL (e.g., "wss://api.spooled.cloud/api/v1/ws")
	WSURL string
	// Token is an access token (JWT). It wins over APIKey until the server
	// refuses it.
	Token string
	// APIKey is the API key for authentication (alternative to Token)
	APIKey string
	// TokenSource returns the access token for the next connection attempt. It is
	// asked every time instead of using Token, so that a reconnect days later does
	// not come with an expired token. refused is the token the server refused last
	// ("" when none was): return a renewed one then. An empty token means "use
	// APIKey".
	TokenSource func(ctx context.Context, refused string) (string, error)
	// AutoReconnect is ignored: reconnecting is on unless DisableAutoReconnect is
	// set. A zero ConnectionOptions used to mean "never reconnect", so a client
	// built from Client.Realtime/RealtimeSSE went silent for good the first time
	// the connection dropped - and the server ends every stream after 30 minutes.
	//
	// Deprecated: use DisableAutoReconnect to turn reconnecting off.
	AutoReconnect bool
	// DisableAutoReconnect turns automatic reconnection off.
	DisableAutoReconnect bool
	// RetryFirstConnect makes the client go on trying in the background when the
	// first attempt of Connect has failed. Connect still returns that error. Call
	// Disconnect when you give up: a client that is left alone connects as soon as
	// the server is there.
	RetryFirstConnect bool
	// MaxReconnectAttempts is the maximum number of consecutive failed connection
	// attempts before the client gives up. The default (0, or a negative value) is
	// no limit: the client tries until Disconnect is called. The count restarts
	// once a connection has stayed up for a while.
	MaxReconnectAttempts int
	// MaxMessageBytes is the largest event the client reads (default: 4 MiB). A
	// job.completed event carries the job result, which can be large; an event
	// over the limit drops the connection.
	MaxMessageBytes int
	// ReconnectDelay is the initial delay between reconnect attempts
	ReconnectDelay time.Duration
	// MaxReconnectDelay is the maximum delay between reconnect attempts
	MaxReconnectDelay time.Duration
	// Debug enables debug logging
	Debug bool
	// Logger is a custom logger function
	Logger func(msg string, args ...any)
}

// DefaultConnectionOptions returns options with sensible defaults.
func DefaultConnectionOptions() ConnectionOptions {
	return ConnectionOptions{
		BaseURL:           "https://api.spooled.cloud",
		WSURL:             "wss://api.spooled.cloud/api/v1/ws",
		AutoReconnect:     true,
		ReconnectDelay:    1 * time.Second,
		MaxReconnectDelay: 30 * time.Second,
		MaxMessageBytes:   DefaultMaxMessageBytes,
	}
}

// DefaultMaxMessageBytes is the default ConnectionOptions.MaxMessageBytes.
const DefaultMaxMessageBytes = 4 << 20

// stableConnection is how long a connection must stay up before the next drop is
// treated as a fresh failure rather than part of a reconnect loop.
const stableConnection = 10 * time.Second

// applyDefaults fills the zero values of opts that have a default. Reconnecting
// is on unless DisableAutoReconnect says otherwise.
func (o *ConnectionOptions) applyDefaults() {
	defaults := DefaultConnectionOptions()
	if o.BaseURL == "" {
		o.BaseURL = defaults.BaseURL
	}
	if o.ReconnectDelay == 0 {
		o.ReconnectDelay = defaults.ReconnectDelay
	}
	if o.MaxReconnectDelay == 0 {
		o.MaxReconnectDelay = defaults.MaxReconnectDelay
	}
	if o.MaxMessageBytes <= 0 {
		o.MaxMessageBytes = defaults.MaxMessageBytes
	}
	o.AutoReconnect = !o.DisableAutoReconnect
}

// EventHandler is a callback for handling events.
type EventHandler func(event *Event)

// JobEventHandler is a callback for handling job events.
type JobEventHandler func(event *JobEvent)

// QueueEventHandler is a callback for handling queue events.
type QueueEventHandler func(event *QueueEvent)

// WorkerEventHandler is a callback for handling worker events.
type WorkerEventHandler func(event *WorkerEvent)

// StateChangeHandler is a callback for connection state changes.
type StateChangeHandler func(state ConnectionState)

// RealtimeClient is the interface for realtime connections.
type RealtimeClient interface {
	// Connect establishes the connection and keeps it until Disconnect. When it
	// returns an error, the client is disconnected.
	Connect() error
	// Disconnect closes the connection and stops reconnecting
	Disconnect() error
	// State returns the current connection state
	State() ConnectionState
	// Subscribe adds a subscription filter (WebSocket only - SSE uses filter at connect time)
	Subscribe(filter SubscriptionFilter) error
	// Unsubscribe removes a subscription (WebSocket only)
	Unsubscribe(filter SubscriptionFilter) error
	// OnEvent registers a handler for all events
	OnEvent(handler EventHandler)
	// OnJobEvent registers a handler for job events
	OnJobEvent(eventType EventType, handler JobEventHandler)
	// OnQueueEvent registers a handler for queue events
	OnQueueEvent(eventType EventType, handler QueueEventHandler)
	// OnWorkerEvent registers a handler for worker events
	OnWorkerEvent(eventType EventType, handler WorkerEventHandler)
	// OnStateChange registers a handler for state changes
	OnStateChange(handler StateChangeHandler)
}

// wsCommand is the client → server command envelope. The server decodes an
// internally-tagged enum keyed on "cmd" ("subscribe" / "unsubscribe" / "ping")
// with optional "queue" and "job_id" fields. It sends no acknowledgement for
// subscribe/unsubscribe, so commands are written fire-and-forget.
type wsCommand struct {
	Cmd   string `json:"cmd"`
	Queue string `json:"queue,omitempty"`
	JobID string `json:"job_id,omitempty"`
}
