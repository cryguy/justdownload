package fetch

import (
	"sync"
	"sync/atomic"
	"time"
)

const progressEvery = 200 * time.Millisecond

// Progress is a snapshot of one file's download.
type Progress struct {
	Size, Done int64 // Size is -1 while unknown
	Resumed    int64 // bytes found finished on disk when the download started
	Active     int   // connections receiving bytes right now
	Retrying   error // the last error while a connection waits to retry; nil when none waits
	Verifying  bool
}

// reporter calls OnProgress from its own goroutine, so a slow callback never
// holds up the download. Changes are sent at most every progressEvery of
// clock time; a phase change is always sent, as it was when it happened.
type reporter struct {
	clock Clock
	fn    func(Progress)
	snap  func() Progress

	kick  chan struct{}
	quit  chan struct{}
	done  chan struct{}
	dirty atomic.Bool

	mu     sync.Mutex
	phases []Progress
}

func newReporter(clock Clock, fn func(Progress), snap func() Progress) *reporter {
	r := &reporter{
		clock: clock,
		fn:    fn,
		snap:  snap,
		kick:  make(chan struct{}, 1),
		quit:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	go r.loop()
	return r
}

func (r *reporter) changed() {
	if r == nil {
		return
	}
	r.dirty.Store(true)
	r.poke()
}

// phase sends a snapshot taken now. The caller must not hold the download's
// lock.
func (r *reporter) phase() {
	if r == nil {
		return
	}
	p := r.snap()
	r.mu.Lock()
	r.phases = append(r.phases, p)
	r.mu.Unlock()
	r.poke()
}

func (r *reporter) poke() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// stop returns once the last call to OnProgress has.
func (r *reporter) stop() {
	if r == nil {
		return
	}
	close(r.quit)
	<-r.done
}

func (r *reporter) loop() {
	defer close(r.done)
	var (
		t    Timer
		wait <-chan time.Time
		last time.Time
	)
	for {
		select {
		case <-r.quit:
			if t != nil {
				t.Stop()
			}
			r.sendPhases()
			if r.dirty.Swap(false) {
				r.fn(r.snap())
			}
			return
		case <-r.kick:
		case <-wait:
			wait = nil
		}
		if r.sendPhases() {
			last = r.clock.Now()
		}
		if wait != nil || !r.dirty.Load() {
			continue
		}
		if left := progressEvery - r.clock.Now().Sub(last); left > 0 {
			if t == nil {
				t = r.clock.NewTimer(left)
			} else {
				t.Reset(left)
			}
			wait = t.C()
			continue
		}
		r.dirty.Store(false)
		r.fn(r.snap())
		last = r.clock.Now()
	}
}

func (r *reporter) sendPhases() bool {
	r.mu.Lock()
	phases := r.phases
	r.phases = nil
	r.mu.Unlock()
	for _, p := range phases {
		r.fn(p)
	}
	return len(phases) > 0
}
