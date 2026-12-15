package event

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func BenchmarkBusPublishLogChunkSubs100FilteredOut(b *testing.B) {
	bus := New()
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)

	for range 100 {
		if _, err := bus.Subscribe(ctx, Filter{
			JobID: uuid.New(),
			Types: []Type{TypeRunCompleted, TypeRunFailed},
		}); err != nil {
			b.Fatal(err)
		}
	}

	evt := Event{
		Type:      TypeLogChunk,
		JobID:     uuid.New(),
		RunID:     uuid.New(),
		TaskID:    uuid.New(),
		Timestamp: time.Now().UTC(),
		Payload:   []byte(`{"line":"hello"}`),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		bus.Publish(evt)
	}
}
