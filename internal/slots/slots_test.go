package slots

import (
	"context"
	"sync"
	"testing"
	"time"
)

// At most Size run at once, at most one of them for any key, and a call
// waiting for its turn gives up when its context ends.
func TestSlots(t *testing.T) {
	s := Slots{Size: 2}
	var mu sync.Mutex
	running, most := map[string]int{}, 0
	total := 0
	release := make(chan struct{})
	var wg sync.WaitGroup
	for _, key := range []string{"a", "a", "a", "b", "b", "c"} {
		wg.Go(func() {
			done, err := s.Acquire(t.Context(), key)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			running[key]++
			total++
			most = max(most, total)
			if running[key] > 1 {
				t.Errorf("%s holds two slots", key)
			}
			mu.Unlock()
			<-release
			mu.Lock()
			running[key]--
			total--
			mu.Unlock()
			done()
		})
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.Acquire(ctx, "d"); err == nil {
		t.Error("a waiting call did not give up with its context")
	}
	close(release)
	wg.Wait()
	if most != 2 {
		t.Errorf("%d ran at once, want %d", most, 2)
	}
	if len(s.keys) != 0 {
		t.Errorf("%d keys left behind", len(s.keys))
	}
}

// A call whose context has ended gets no slot, though all are free: select picks at random
// between a free slot and the ended context, so it is tried often enough to meet both.
func TestSlotsEndedContext(t *testing.T) {
	s := Slots{Size: 2}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 200 {
		if _, err := s.Acquire(ctx, "a"); err == nil {
			t.Fatal("got a slot")
		}
	}
	if s.Held() != 0 || len(s.keys) != 0 {
		t.Errorf("%d slots held, %d keys left behind", s.Held(), len(s.keys))
	}
}
