package sse

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
)

type Broadcaster interface {
	BroadcastTailnetChange(tailnetID int)
	BroadcastGlobalChange()
}

// subscriberBufferSize is the per-subscriber channel capacity. When a
// subscriber's buffer is full, new events are dropped and a warning is logged.
// 10 is generous for an SSE UI that sends one event per state change.
const subscriberBufferSize = 10

// SSEBroadcaster manages Server-Sent Events subscriptions and broadcasts.
type SSEBroadcaster struct {
	mu          sync.RWMutex
	subscribers map[string]chan string
	nextClient  int
	logger      *slog.Logger
}

// NewSSEBroadcaster creates a new SSE broadcaster.
func NewSSEBroadcaster() *SSEBroadcaster {
	return &SSEBroadcaster{
		subscribers: make(map[string]chan string),
		nextClient:  1,
		logger:      slog.Default().With("component", "sse"),
	}
}

// Subscribe creates a new subscription and returns a channel that receives events.
func (b *SSEBroadcaster) Subscribe(ctx context.Context) (string, <-chan string) {
	b.mu.Lock()
	id := fmt.Sprintf("client-%d", b.nextClient)
	b.nextClient++
	ch := make(chan string, subscriberBufferSize) // Buffer to prevent blocking
	b.subscribers[id] = ch
	b.mu.Unlock()

	b.logger.DebugContext(ctx, "New SSE subscriber", slog.String("id", id), slog.Int("total", len(b.subscribers)))

	// Clean up on context cancellation
	go func() {
		<-ctx.Done()
		b.Unsubscribe(id)
	}()

	return id, ch
}

// Unsubscribe removes a subscription.
func (b *SSEBroadcaster) Unsubscribe(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if ch, ok := b.subscribers[id]; ok {
		close(ch)
		delete(b.subscribers, id)
		b.logger.Debug("SSE subscriber disconnected", slog.String("id", id), slog.Int("remaining", len(b.subscribers)))
	}
}

// Broadcast sends an event to all subscribers.
func (b *SSEBroadcaster) Broadcast(event string) {
	b.mu.RLock()
	if len(b.subscribers) == 0 {
		b.mu.RUnlock()
		return
	}

	subs := make([]chan string, 0, len(b.subscribers))
	for _, ch := range b.subscribers {
		subs = append(subs, ch)
	}
	count := len(subs)
	b.mu.RUnlock()

	b.logger.Debug("Broadcasting SSE event", slog.Int("subscribers", count))

	for idx, ch := range subs {
		select {
		case ch <- event:
			// Successfully sent
		default:
			// Channel is full, skip this subscriber
			b.logger.Warn("SSE subscriber channel full, skipping event", slog.Int("subscriber", idx))
		}
	}
}

// BroadcastTailnetChange broadcasts a tailnet-specific change event.
func (b *SSEBroadcaster) BroadcastTailnetChange(tailnetID int) {
	b.Broadcast(fmt.Sprintf("tailnet-%d", tailnetID))
}

// BroadcastGlobalChange broadcasts a global change event (e.g., tailnet add/remove).
func (b *SSEBroadcaster) BroadcastGlobalChange() {
	b.Broadcast("global")
}

// ServeSSE streams events for GET requests and returns only headers for HEAD.
func (b *SSEBroadcaster) ServeSSE(w http.ResponseWriter, r *http.Request) {
	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if r.Method == http.MethodHead {
		return
	}

	// Create subscription
	clientID, eventChan := b.Subscribe(r.Context())
	defer b.Unsubscribe(clientID)

	// Always force a global refresh on connect to sync state
	writeSSEEvent(w, "global")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	// Stream events to client
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-eventChan:
			if !ok {
				return
			}
			writeSSEEvent(w, event)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, name string) {
	fmt.Fprintf(w, "event: %s\ndata: update\n\n", name)
}
