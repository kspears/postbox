// Package slots limits how many calls do one costly thing at once, across the process and for
// any one key, such as a mailbox, so that no one key holds every slot.
package slots

import (
	"context"
	"sync"
)

// Slots holds the calls doing one costly thing: at most Size at once, one per key. The zero
// value with Size set is ready to use.
type Slots struct {
	Size int

	all  chan struct{}
	mu   sync.Mutex
	keys map[string]*keySlot
}

// keySlot is one key's slot, and the calls holding or waiting for it.
type keySlot struct {
	held  chan struct{}
	users int
}

// Acquire waits for a slot for key, as long as ctx allows, and returns its release. It gives none
// once ctx has ended, even if one is free.
func (s *Slots) Acquire(ctx context.Context, key string) (func(), error) {
	s.mu.Lock()
	if s.keys == nil {
		s.keys = map[string]*keySlot{}
		s.all = make(chan struct{}, s.Size)
	}
	k := s.keys[key]
	if k == nil {
		k = &keySlot{held: make(chan struct{}, 1)}
		s.keys[key] = k
	}
	k.users++
	all := s.all
	s.mu.Unlock()
	leave := func() {
		s.mu.Lock()
		if k.users--; k.users == 0 {
			delete(s.keys, key)
		}
		s.mu.Unlock()
	}
	select {
	case k.held <- struct{}{}:
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
	select {
	case all <- struct{}{}:
	case <-ctx.Done():
		<-k.held
		leave()
		return nil, ctx.Err()
	}
	release := func() {
		<-all
		<-k.held
		leave()
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// Held is how many slots are held now.
func (s *Slots) Held() int {
	s.mu.Lock()
	all := s.all
	s.mu.Unlock()
	return len(all)
}
