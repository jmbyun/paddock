package api

import (
	"testing"

	"gitlab.com/jmbyun/paddock/internal/engine"
)

func journal(sequences ...uint64) []engine.JournalEvent {
	events := make([]engine.JournalEvent, 0, len(sequences))
	for _, sequence := range sequences {
		events = append(events, engine.JournalEvent{Sequence: sequence})
	}
	return events
}

func sequences(events []engine.JournalEvent) []uint64 {
	got := make([]uint64, 0, len(events))
	for _, event := range events {
		got = append(got, event.Sequence)
	}
	return got
}

func TestPageEvents(t *testing.T) {
	full := journal(1, 2, 3, 4, 5, 6, 7, 8)
	for _, test := range []struct {
		name   string
		before uint64
		limit  int
		want   []uint64
	}{
		{name: "unpaged returns everything", want: []uint64{1, 2, 3, 4, 5, 6, 7, 8}},
		{name: "limit keeps the newest", limit: 3, want: []uint64{6, 7, 8}},
		{name: "limit past the end is the whole journal", limit: 99, want: []uint64{1, 2, 3, 4, 5, 6, 7, 8}},
		{name: "before is exclusive", before: 6, limit: 2, want: []uint64{4, 5}},
		{name: "before walks to the start", before: 3, limit: 5, want: []uint64{1, 2}},
		{name: "before the first sequence is empty", before: 1, limit: 5, want: []uint64{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := sequences(pageEvents(full, test.before, test.limit))
			if len(got) != len(test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
			for i := range got {
				if got[i] != test.want[i] {
					t.Fatalf("got %v, want %v", got, test.want)
				}
			}
		})
	}
	// Paging must never disturb the journal it reads from.
	if len(full) != 8 || full[0].Sequence != 1 {
		t.Fatalf("pageEvents mutated its input: %v", sequences(full))
	}
}
