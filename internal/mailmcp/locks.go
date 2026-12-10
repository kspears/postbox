package mailmcp

import "sync"

// locks applies logged actions for one mailbox one at a time (spec, "The activity log"). An
// entry is made only for a mailbox that signed in, so the map stays as small as the number
// of mailboxes on the server.
type locks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func (l *locks) lock(mailbox string) (unlock func()) {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*sync.Mutex{}
	}
	mu := l.m[mailbox]
	if mu == nil {
		mu = &sync.Mutex{}
		l.m[mailbox] = mu
	}
	l.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}
