package main

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/cryguy/justdownload/internal/fetch"
)

// board draws download progress on stderr: live lines on a terminal, one
// line per event otherwise.
type board struct {
	enabled bool
	w       io.Writer
	tty     bool
	width   func() int
	now     func() time.Time
	newline string
	// observe, if set, sees every progress report; tests use it to wait.
	observe func(name string, p fetch.Progress)

	mu       sync.Mutex
	files    []*fileProgress
	expected int
	finished int
	drawn    int
	stop     chan struct{}
	stopped  chan struct{}
}

type fileState int

const (
	fileActive fileState = iota
	fileDone
	fileFailed
)

type fileProgress struct {
	b     *board
	name  string
	size  int64
	p     fetch.Progress
	state fileState

	samples    []sample
	resumedLog bool
	lastRetry  time.Time
}

type sample struct {
	at   time.Time
	done int64
}

const speedWindow = 5 * time.Second

func (b *board) start() {
	if !b.enabled || !b.tty {
		return
	}
	b.stop = make(chan struct{})
	b.stopped = make(chan struct{})
	go func() {
		defer close(b.stopped)
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-b.stop:
				return
			case <-tick.C:
				b.mu.Lock()
				b.draw()
				b.mu.Unlock()
			}
		}
	}()
}

// close draws the final state and stops redrawing.
func (b *board) close() {
	if !b.enabled || !b.tty {
		return
	}
	close(b.stop)
	<-b.stopped
	b.mu.Lock()
	defer b.mu.Unlock()
	b.draw()
}

func (b *board) expect(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expected = n
}

func (b *board) add(name string, size int64) *fileProgress {
	b.mu.Lock()
	defer b.mu.Unlock()
	fp := &fileProgress{b: b, name: name, size: size}
	b.files = append(b.files, fp)
	b.event(fmt.Sprintf("Downloading %s (%s)", name, sizeOrUnknown(size)))
	return fp
}

func (fp *fileProgress) update(p fetch.Progress) {
	b := fp.b
	if b.observe != nil {
		b.observe(fp.name, p)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fp.p = p
	now := b.now()
	fp.samples = append(fp.samples, sample{now, p.Done})
	for len(fp.samples) > 2 && now.Sub(fp.samples[0].at) > speedWindow {
		fp.samples = fp.samples[1:]
	}
	if p.Resumed > 0 && !fp.resumedLog {
		fp.resumedLog = true
		b.event(fmt.Sprintf("Resuming %s at %s of %s", fp.name, formatSize(p.Resumed), sizeOrUnknown(fp.size)))
	}
	if p.Retrying != nil && now.Sub(fp.lastRetry) >= time.Minute {
		fp.lastRetry = now
		b.event(fmt.Sprintf("Reconnecting %s: %v", fp.name, p.Retrying))
	}
}

func (fp *fileProgress) done() {
	b := fp.b
	b.mu.Lock()
	defer b.mu.Unlock()
	fp.state = fileDone
	b.event("Done " + fp.name)
}

// fileFinished counts a file of a whole-repo download as handled, whether
// it was downloaded or already there.
func (b *board) fileFinished() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finished++
}

func (fp *fileProgress) fail(err error) {
	b := fp.b
	b.mu.Lock()
	defer b.mu.Unlock()
	fp.state = fileFailed
	b.event(fmt.Sprintf("Stopped %s: %v", fp.name, err))
}

// event prints one line when not on a terminal. Callers hold b.mu.
func (b *board) event(msg string) {
	if !b.enabled || b.tty {
		return
	}
	io.WriteString(b.w, msg+b.newline)
}

// draw repaints the live lines. Callers hold b.mu.
func (b *board) draw() {
	var lines []string
	if b.expected > 1 {
		lines = append(lines, fmt.Sprintf("Fetching %d files: %d done", b.expected, b.finished))
	}
	for _, fp := range b.files {
		if fp.state == fileDone && b.expected > 1 {
			continue
		}
		lines = append(lines, fp.line(b.now()))
	}
	var out strings.Builder
	if b.drawn > 0 {
		fmt.Fprintf(&out, "\x1b[%dA", b.drawn)
	}
	width := b.width()
	for _, l := range lines {
		if runeLen(l) > width-1 && width > 4 {
			l = string([]rune(l)[:width-4]) + "..."
		}
		out.WriteString("\r\x1b[2K" + l + "\n")
	}
	for i := len(lines); i < b.drawn; i++ {
		out.WriteString("\r\x1b[2K\n")
	}
	if extra := b.drawn - len(lines); extra > 0 {
		fmt.Fprintf(&out, "\x1b[%dA", extra)
	}
	b.drawn = len(lines)
	io.WriteString(b.w, out.String())
}

func (fp *fileProgress) line(now time.Time) string {
	p := fp.p
	switch fp.state {
	case fileDone:
		return fmt.Sprintf("%s: done, %s", fp.name, sizeOrUnknown(fp.size))
	case fileFailed:
		return fmt.Sprintf("%s: stopped at %s of %s", fp.name, formatSize(p.Done), sizeOrUnknown(fp.size))
	}
	if p.Verifying {
		return fmt.Sprintf("%s: checking %s", fp.name, sizeOrUnknown(fp.size))
	}
	s := fmt.Sprintf("%s: %s/%s", fp.name, formatSize(p.Done), sizeOrUnknown(fp.size))
	if fp.size > 0 {
		s += fmt.Sprintf(" %3d%%", p.Done*100/fp.size)
	}
	if speed := fp.speed(); speed > 0 {
		s += fmt.Sprintf(" %sB/s", formatSize(int64(speed)))
	}
	s += fmt.Sprintf(" %d conn", p.Active)
	if p.Active != 1 {
		s += "s"
	}
	if p.Resumed > 0 {
		s += ", resumed at " + formatSize(p.Resumed)
	}
	if p.Retrying != nil && p.Active == 0 {
		s += ", reconnecting"
	}
	return s
}

func (fp *fileProgress) speed() float64 {
	if len(fp.samples) < 2 {
		return 0
	}
	first, last := fp.samples[0], fp.samples[len(fp.samples)-1]
	dt := last.at.Sub(first.at).Seconds()
	if dt <= 0 {
		return 0
	}
	return float64(last.done-first.done) / dt
}

func sizeOrUnknown(n int64) string {
	if n < 0 {
		return "unknown size"
	}
	return formatSize(n)
}
