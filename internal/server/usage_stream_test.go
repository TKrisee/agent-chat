package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/store"
)

type usageFrameRecorder struct {
	headers http.Header
	frames  chan string
}

func (w usageFrameRecorder) Header() http.Header { return w.headers }
func (w usageFrameRecorder) WriteHeader(int)     {}
func (w usageFrameRecorder) Flush()              {}
func (w usageFrameRecorder) Write(data []byte) (int, error) {
	w.frames <- string(data)
	return len(data), nil
}

func TestUsageStreamPublishesChangedFullViewWithoutAdvancingCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	db := openStore(t, nil)
	handler := newHandler(t, db, "127.0.0.1:1234")
	var current atomic.Pointer[[]store.ProviderUsage]
	initial := []store.ProviderUsage{{Provider: "claude", ReservePct: 5, Windows: []store.UsageWindow{{Name: "5 h", UsedPct: 4}}}}
	current.Store(&initial)
	usage := func(context.Context) []store.ProviderUsage { return *current.Load() }
	handler.UsageView = usage
	handler.RuntimeView = func(ctx context.Context) store.RuntimeView { return store.RuntimeView{Usage: usage(ctx)} }
	since, err := db.Sequence(ctx)
	if err != nil {
		t.Fatal(err)
	}

	snapshot := httptest.NewRecorder()
	handler.snapshot(snapshot, httptest.NewRequest(http.MethodGet, "/api/snapshot", nil).WithContext(ctx))
	var bootstrap struct {
		Usage json.RawMessage `json:"usage"`
	}
	if snapshot.Code != http.StatusOK || json.Unmarshal(snapshot.Body.Bytes(), &bootstrap) != nil || len(bootstrap.Usage) == 0 {
		t.Fatalf("snapshot did not supply usage: %d", snapshot.Code)
	}
	heartbeat := make(chan time.Time, 1)
	frames := make(chan string, 20)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/events?since=%d", since), nil).WithContext(ctx)
		handler.streamEvents(usageFrameRecorder{headers: make(http.Header), frames: frames}, req, heartbeat)
	}()
	defer func() { cancel(); <-finished }()
	next := func() string {
		t.Helper()
		select {
		case frame := <-frames:
			return frame
		case <-ctx.Done():
			t.Fatal("missing event stream frame")
			return ""
		}
	}
	if frame := next(); frame != ": connected\n\n" {
		t.Fatalf("unexpected stream opening frame %q", frame)
	}
	if frame := next(); !strings.HasPrefix(frame, "event: activity\n") {
		t.Fatalf("unexpected activity frame %q", frame)
	}
	if frame := next(); frame != "event: usage\ndata: {\"usage\":"+string(bootstrap.Usage)+"}\n\n" {
		t.Fatalf("stream startup did not match snapshot or advanced cursor: %q", frame)
	}

	updated := []store.ProviderUsage{{Provider: "claude", ReservePct: 5, Windows: []store.UsageWindow{{Name: "5 h", UsedPct: 4}, {Name: "week", UsedPct: 0}}}}
	current.Store(&updated)
	heartbeat <- time.Now()
	expected, err := json.Marshal(updated)
	if err != nil {
		t.Fatal(err)
	}
	if frame := next(); frame != "event: usage\ndata: {\"usage\":"+string(expected)+"}\n\n" {
		t.Fatalf("changed usage was not sent in full, without an ID: %q", frame)
	}
	if frame := next(); frame != "event: keepalive\ndata: {}\n\n" {
		t.Fatalf("missing heartbeat: %q", frame)
	}
	heartbeat <- time.Now()
	if frame := next(); frame != "event: keepalive\ndata: {}\n\n" {
		t.Fatalf("unchanged usage was sent again: %q", frame)
	}
	if seq, err := db.Sequence(ctx); err != nil || seq != since {
		t.Fatalf("transient usage changed the durable cursor: %d %v", seq, err)
	}
	var empty []store.ProviderUsage
	current.Store(&empty)
	heartbeat <- time.Now()
	if frame := next(); frame != "event: usage\ndata: {\"usage\":[]}\n\n" {
		t.Fatalf("empty usage did not clear the view: %q", frame)
	}
}
