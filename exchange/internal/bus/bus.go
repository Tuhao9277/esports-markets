// Package bus is the in-process implementation of ports.Bus (dev profile).
package bus

import (
	"sync"

	"esm/exchange/pkg/types"
)

type subscriber struct {
	name  string
	ch    chan types.Event
	types map[types.EventType]bool
}

type Bus struct {
	mu   sync.RWMutex
	subs map[*subscriber]struct{}
}

func New() *Bus { return &Bus{subs: map[*subscriber]struct{}{}} }

func (b *Bus) Publish(e types.Event) {
	b.mu.RLock()
	var slow []*subscriber
	for s := range b.subs {
		if len(s.types) > 0 && !s.types[e.Type] {
			continue
		}
		select {
		case s.ch <- e:
		default:
			slow = append(slow, s)
		}
	}
	b.mu.RUnlock()
	for _, s := range slow {
		b.drop(s)
	}
}

func (b *Bus) Subscribe(name string, buffer int, eventTypes ...types.EventType) (<-chan types.Event, func()) {
	if buffer <= 0 {
		buffer = 1024
	}
	s := &subscriber{name: name, ch: make(chan types.Event, buffer), types: map[types.EventType]bool{}}
	for _, t := range eventTypes {
		s.types[t] = true
	}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s.ch, func() { b.drop(s) }
}

func (b *Bus) drop(s *subscriber) {
	b.mu.Lock()
	if _, ok := b.subs[s]; ok {
		delete(b.subs, s)
		close(s.ch)
	}
	b.mu.Unlock()
}
