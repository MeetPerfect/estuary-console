package events

import (
	"sync"

	"github.com/MeetPerfect/estuary-console/internal/domain"
)

// Broker fans persisted events out to live SSE subscribers.
// The database remains the source of truth; a slow subscriber that
// misses a live event can always replay from its last event ID.
type Broker struct {
	mu   sync.Mutex
	subs map[string]map[chan domain.Event]struct{}
}

func NewBroker() *Broker {
	return &Broker{subs: make(map[string]map[chan domain.Event]struct{})}
}

func (b *Broker) Subscribe(taskID string) (<-chan domain.Event, func()) {
	// Larger buffer: streaming deltas arrive token-by-token.
	ch := make(chan domain.Event, 1024)
	b.mu.Lock()
	if b.subs[taskID] == nil {
		b.subs[taskID] = make(map[chan domain.Event]struct{})
	}
	b.subs[taskID][ch] = struct{}{}
	b.mu.Unlock()

	return ch, func() {
		b.mu.Lock()
		delete(b.subs[taskID], ch)
		if len(b.subs[taskID]) == 0 {
			delete(b.subs, taskID)
		}
		b.mu.Unlock()
	}
}

func (b *Broker) Publish(event domain.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs[event.TaskID] {
		select {
		case ch <- event:
		default: // never block the runner on a slow browser
		}
	}
}
