package manager

import (
	"strings"
	"sync"
	"time"
)

const (
	// DefaultEventCapacity is the default fixed size of the in-memory event ring.
	DefaultEventCapacity = 256

	// MaxEventMessageBytes bounds the length of any single event message.
	MaxEventMessageBytes = 512
)

// Event represents a single bounded lifecycle, traffic, or error event.
type Event struct {
	Seq       uint64    `json:"seq"`
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Category  string    `json:"category"`
	TunnelID  string    `json:"tunnel_id,omitempty"`
	Message   string    `json:"message"`
}

// EventFilter narrows an event ring snapshot query.
type EventFilter struct {
	After    uint64
	Limit    int
	TunnelID string
	Level    string
}

// EventSnapshot is a point-in-time copy of events from the ring buffer.
type EventSnapshot struct {
	Events   []Event `json:"events"`
	Dropped  uint64  `json:"dropped"`
	Capacity int     `json:"capacity"`
}

// EventRing is a fixed-capacity, independently locked circular buffer of
// sanitized events. Data-plane workers record events without ever acquiring
// the manager's mutation lock, and readers always receive copies.
type EventRing struct {
	mu      sync.Mutex
	buf     []Event
	cap     int
	head    int
	count   int
	nextSeq uint64
	dropped uint64
}

// NewEventRing allocates a fixed-capacity EventRing.
func NewEventRing(capacity int) *EventRing {
	if capacity <= 0 {
		capacity = DefaultEventCapacity
	}
	return &EventRing{
		buf: make([]Event, capacity),
		cap: capacity,
	}
}

// Record appends a sanitized, length-bounded event to the ring, overwriting
// the oldest entry when full.
func (r *EventRing) Record(level, category, tunnelID, message string) Event {
	if r == nil {
		return Event{}
	}
	level = normalizeEventLevel(level)
	category = normalizeEventCategory(category)
	msg := sanitizeEventMessage(message)

	r.mu.Lock()
	r.nextSeq++
	ev := Event{
		Seq:       r.nextSeq,
		Timestamp: time.Now().UTC(),
		Level:     level,
		Category:  category,
		TunnelID:  tunnelID,
		Message:   msg,
	}
	if r.count < r.cap {
		idx := (r.head + r.count) % r.cap
		r.buf[idx] = ev
		r.count++
	} else {
		r.buf[r.head] = ev
		r.head = (r.head + 1) % r.cap
		r.dropped++
	}
	r.mu.Unlock()
	return ev
}

// Snapshot returns an oldest-to-newest copy of events matching filter.
func (r *EventRing) Snapshot(filter EventFilter) EventSnapshot {
	if r == nil {
		return EventSnapshot{Events: []Event{}}
	}
	levelFilter := strings.ToLower(strings.TrimSpace(filter.Level))

	r.mu.Lock()
	dropped := r.dropped
	capacity := r.cap
	out := make([]Event, 0, r.count)
	for i := 0; i < r.count; i++ {
		ev := r.buf[(r.head+i)%r.cap]
		if filter.After > 0 && ev.Seq <= filter.After {
			continue
		}
		if filter.TunnelID != "" && ev.TunnelID != filter.TunnelID {
			continue
		}
		if levelFilter != "" && ev.Level != levelFilter {
			continue
		}
		out = append(out, ev)
	}
	r.mu.Unlock()

	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[len(out)-filter.Limit:]
	}
	return EventSnapshot{
		Events:   out,
		Dropped:  dropped,
		Capacity: capacity,
	}
}

func normalizeEventLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "warn", "warning":
		return "warn"
	case "error":
		return "error"
	default:
		return "info"
	}
}

func normalizeEventCategory(category string) string {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "traffic":
		return "traffic"
	case "error":
		return "error"
	default:
		return "lifecycle"
	}
}

// sanitizeEventMessage strips control characters and bounds message size so
// logs cannot spoof lines or exhaust memory.
func sanitizeEventMessage(raw string) string {
	var b strings.Builder
	b.Grow(min(len(raw), MaxEventMessageBytes))
	prevSpace := false
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		if b.Len()+4 > MaxEventMessageBytes-3 {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
