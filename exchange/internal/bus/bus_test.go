package bus

import (
	"testing"

	"esm/exchange/pkg/types"
)

func TestPublishFiltersAndDropsSlowSubscribers(t *testing.T) {
	b := New()
	trades, cancel := b.Subscribe("t", 4, types.EventTrade)
	defer cancel()
	slow, _ := b.Subscribe("slow", 1)

	b.Publish(types.Event{Type: types.EventState, Seq: 1})
	b.Publish(types.Event{Type: types.EventTrade, Seq: 2})
	b.Publish(types.Event{Type: types.EventTrade, Seq: 3})

	if got := (<-trades).Seq; got != 2 {
		t.Fatalf("first trade seq = %d, want 2", got)
	}
	if got := (<-trades).Seq; got != 3 {
		t.Fatalf("second trade seq = %d, want 3", got)
	}
	// The slow subscriber got one event, then overflowed and was closed.
	if got := (<-slow).Seq; got != 1 {
		t.Fatalf("slow first seq = %d, want 1", got)
	}
	if _, open := <-slow; open {
		t.Fatal("slow subscriber should be closed after overflow")
	}
}
