package grpc

import (
	"context"
	"strings"
	"testing"
)

// A method given no request used to panic.
func TestClient_NilRequestIsAnError(t *testing.T) {
	ctx := context.Background()
	c := &Client{}
	for name, call := range map[string]func() error{
		"Enqueue":          func() error { _, err := c.Enqueue(ctx, nil); return err },
		"Dequeue":          func() error { _, err := c.Dequeue(ctx, nil); return err },
		"Complete":         func() error { return c.Complete(ctx, nil) },
		"Fail":             func() error { return c.Fail(ctx, nil) },
		"FailWithResponse": func() error { _, err := c.FailWithResponse(ctx, nil); return err },
		"RenewLease":       func() error { _, err := c.RenewLease(ctx, nil); return err },
		"Release":          func() error { return c.Release(ctx, nil) },
		"RegisterWorker":   func() error { _, err := c.RegisterWorker(ctx, nil); return err },
		"WorkerHeartbeat":  func() error { return c.WorkerHeartbeat(ctx, nil) },
		"WorkerHeartbeatWithResponse": func() error {
			_, err := c.WorkerHeartbeatWithResponse(ctx, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic: %v", r)
				}
			}()
			if err := call(); err == nil || !strings.Contains(err.Error(), name+": request is nil") {
				t.Errorf("error = %v, want one that says the request of %s is nil", err, name)
			}
		})
	}
}
