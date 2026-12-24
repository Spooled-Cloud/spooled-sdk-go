package realtime

import (
	"encoding/json"
	"strings"
)

// matches reports whether event passes the filter: every field that is set must
// fit. An event that does not carry a field the filter asks for does not pass.
func (f SubscriptionFilter) matches(event *Event) bool {
	if len(f.Events) > 0 {
		wanted := false
		for _, name := range f.Events {
			if name == "*" || normalizeEventType(EventType(name)) == event.Type {
				wanted = true
				break
			}
		}
		if !wanted {
			return false
		}
	}
	if f.QueueName == "" && f.JobID == "" && f.WorkerID == "" {
		return true
	}

	var about struct {
		QueueName    string `json:"queue_name"`
		JobID        string `json:"job_id"`
		CurrentJobID string `json:"current_job_id"`
		WorkerID     string `json:"worker_id"`
	}
	if json.Unmarshal(event.Data, &about) != nil {
		return false
	}
	if about.JobID == "" {
		about.JobID = about.CurrentJobID
	}
	return (f.QueueName == "" || f.QueueName == about.QueueName) &&
		(f.JobID == "" || f.JobID == about.JobID) &&
		(f.WorkerID == "" || f.WorkerID == about.WorkerID)
}

// onServer reports whether the WebSocket subscribe command can express at least
// a part of the filter. The server ignores a command without queue and job.
func (f SubscriptionFilter) onServer() bool { return f.QueueName != "" || f.JobID != "" }

// concernsConnection is true for events about the connection or the service. They
// belong to no queue, job or worker, so no filter holds them back.
func concernsConnection(t EventType) bool {
	return t == EventPing || t == EventError || t == EventSystemHealth
}

// subscriptionKey identifies a subscription.
func subscriptionKey(f SubscriptionFilter) string {
	key, _ := json.Marshal([]string{f.QueueName, f.JobID, f.WorkerID, strings.Join(f.Events, ",")})
	return string(key)
}

func isJobEvent(t EventType) bool {
	switch t {
	case EventJobStatusChanged, EventJobCreated, EventJobStarted, EventJobCompleted,
		EventJobFailed, EventJobRetrying, EventJobProgress:
		return true
	}
	return false
}

func isQueueEvent(t EventType) bool {
	switch t {
	case EventQueueStats, EventQueuePaused, EventQueueResumed:
		return true
	}
	return false
}

func isWorkerEvent(t EventType) bool {
	switch t {
	case EventWorkerHeartbeat, EventWorkerRegistered, EventWorkerDeregistered,
		EventWorkerJoined, EventWorkerLeft, EventWorkerActive, EventWorkerInactive:
		return true
	}
	return false
}
