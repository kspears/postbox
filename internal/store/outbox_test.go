package store

import (
	"errors"
	"testing"
	"time"
)

// Once the person has been told of a send, its notice is gone. One that may have gone out is
// still known, so a composer that lost the answer to it does not send it again.
func TestDismissSend(t *testing.T) {
	st, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for state, known := range map[string]bool{"sent": true, "sent_no_copy": true, "unknown": true, "failed": false, "unsent": false} {
		send := Send{ID: state, Account: "a@example.test", DraftsFolder: "Drafts", DraftUID: 1, State: state, CreatedAt: time.Now()}
		if err := st.AddSend(t.Context(), send); err != nil {
			t.Fatal(err)
		}
		if err := st.DismissSend(t.Context(), "b@example.test", state); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetSend(t.Context(), send.Account, state); err != nil || got.State != state {
			t.Errorf("%s: %q, %v after another account dismissed it", state, got.State, err)
		}
		if err := st.DismissSend(t.Context(), send.Account, state); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetSend(t.Context(), send.Account, state)
		if known && (err != nil || got.State != "sent") || !known && !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %q, %v once dismissed", state, got.State, err)
		}
	}
	if left, err := st.SendsIn(t.Context(), "a@example.test", "sent_no_copy", "unknown", "failed", "unsent"); err != nil || len(left) > 0 {
		t.Errorf("notices left: %v, %v", left, err)
	}
}
