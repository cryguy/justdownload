package fetch

import (
	"context"
	"sync"
)

// links holds the file's current link. When the server refuses it, one
// connection asks the Linker for a fresh one while the others wait for it.
type links struct {
	linker Linker

	mu      sync.Mutex
	cur     Link
	gen     int           // counts the links replaced
	fresh   bool          // cur came from Refresh
	proven  bool          // a byte arrived through cur
	running chan struct{} // closed when the running Refresh returns
	err     error         // the error of this phase's failed Refresh
}

func newLinks(l Linker, first Link) *links {
	return &links{linker: l, cur: first}
}

func (k *links) current() (Link, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.cur, k.gen
}

// markProven records that a byte arrived through link generation gen.
func (k *links) markProven(gen int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if gen == k.gen {
		k.proven = true
	}
}

// newPhase forgets the last phase's failed Refresh, which ended that phase
// only: it may have failed because the phase was cancelled.
func (k *links) newPhase() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.err = nil
}

// refused handles the server refusing link generation gen with status. It
// returns nil once a newer link is current, or the error that ends the file:
// Refresh's own, unchanged, or status when the refused link was itself fresh
// and no byte ever came through it.
func (k *links) refused(ctx context.Context, gen int, status *StatusError) error {
	for {
		k.mu.Lock()
		if err := k.err; err != nil {
			k.mu.Unlock()
			return err
		}
		if gen != k.gen {
			k.mu.Unlock()
			return nil
		}
		if ch := k.running; ch != nil {
			k.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if k.fresh && !k.proven {
			k.mu.Unlock()
			return status
		}
		ch := make(chan struct{})
		k.running = ch
		old := k.cur
		k.mu.Unlock()

		next, err := k.linker.Refresh(ctx, old)

		k.mu.Lock()
		k.running = nil
		close(ch)
		if err != nil {
			k.err = err
		} else {
			k.cur, k.gen, k.fresh, k.proven = next, k.gen+1, true, false
		}
		k.mu.Unlock()
		return err
	}
}
