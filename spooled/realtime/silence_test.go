package realtime

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// A server that vanishes without closing the connection, or stands still, used to
// leave the client "connected" for good, without an event and without an error.
func TestSilence_ADeadServerIsNoticed(t *testing.T) {
	const idle = 100 * time.Millisecond
	t.Run("websocket", func(t *testing.T) {
		var dials atomic.Int32
		stop := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			if dials.Add(1) > 1 {
				_, _, _ = conn.Read(r.Context()) // answers pings
			}
			<-stop // nobody reads, so a ping gets no answer
		}))
		defer server.Close()
		defer close(stop)
		c := NewWebSocketClient(ConnectionOptions{WSURL: "ws" + strings.TrimPrefix(server.URL, "http"), Token: "t", ReconnectDelay: time.Millisecond})
		c.idle, c.answerWait = idle, idle
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer c.Disconnect()
		eventually(t, "a second connection", func() bool { return dials.Load() == 2 && c.State() == StateConnected })
	})
	// The stream of all events has a health event every ten seconds and therefore no
	// comments, the others have comments.
	for name, sign := range map[string]string{
		"sse, comments": ": ping\n\n",
		"sse, health":   "event: system.health\ndata: {\"type\":\"SystemHealth\",\"data\":{\"status\":\"healthy\"}}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			var dials atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := dials.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				for i := 0; r.Context().Err() == nil; i++ {
					if n == 1 && i == 3 {
						<-r.Context().Done()
						return
					}
					fmt.Fprint(w, sign)
					w.(http.Flusher).Flush()
					time.Sleep(10 * time.Millisecond)
				}
			}))
			defer server.Close()
			c := NewSSEClient(ConnectionOptions{BaseURL: server.URL, Token: "t", ReconnectDelay: time.Millisecond})
			c.idle, c.answerWait = idle, idle
			if err := c.Connect(); err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer c.Disconnect()
			eventually(t, "a second connection", func() bool { return dials.Load() == 2 && c.State() == StateConnected })
		})
	}
}

// The connection can die before the first of the regular signs has arrived: the
// health of the stream of all events comes ten seconds after it was opened.
func TestSilence_AStreamThatDiesAtOnceIsNoticed(t *testing.T) {
	const idle = 100 * time.Millisecond
	for name, opening := range map[string]string{
		"nothing but the headers": "",
		"after the greeting":      ": connected\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			var dials atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dials.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, opening)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			c := NewSSEClient(ConnectionOptions{BaseURL: server.URL, Token: "t", ReconnectDelay: time.Millisecond})
			c.idle, c.answerWait = idle, idle
			if err := c.Connect(); err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer c.Disconnect()
			eventually(t, "a second connection", func() bool { return dials.Load() >= 2 })
		})
	}
}

// The stream of all events can die after an event and before its first health
// event, ten seconds after it was opened. The API's greeting says that it sends
// something regularly, so this silence is noticed too.
func TestSilence_AStreamThatDiesAfterAnEarlyEventIsNoticed(t *testing.T) {
	const idle = 100 * time.Millisecond
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, ": connected\n\nevent: job.created\ndata: %s\n\n", jobCreated("j", "q"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	c := NewSSEClient(ConnectionOptions{BaseURL: server.URL, Token: "t", ReconnectDelay: time.Millisecond})
	c.idle, c.answerWait = idle, idle
	if err := c.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	eventually(t, "a second connection", func() bool { return dials.Load() >= 2 })
}

// Nothing happens for a while, or a handler takes its time: no reason to reconnect,
// because the events in between would be lost.
func TestSilence_AQuietConnectionIsKept(t *testing.T) {
	const idle = 50 * time.Millisecond
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, nil, func(_ int, r *http.Request, send func(string)) {
			send(jobCreated("slow", "q"))
			<-r.Context().Done()
		})
		c := create(s.options())
		switch c := c.(type) {
		case *WebSocketClient:
			c.idle, c.answerWait = idle, 2*time.Second
		case *SSEClient:
			c.idle, c.answerWait = idle, idle
		}
		var handled atomic.Bool
		c.OnEvent(func(*Event) { time.Sleep(10 * idle); handled.Store(true) })
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer c.Disconnect()
		eventually(t, "the slow handler", handled.Load)
		time.Sleep(10 * idle)
		if n := s.requests.Load(); n != 1 || c.State() != StateConnected {
			t.Errorf("connections = %d, state = %s; want the first one to stay", n, c.State())
		}
	})
}
