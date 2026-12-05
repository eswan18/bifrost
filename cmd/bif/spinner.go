package main

import (
	"io"
	"os"
	"sync"
	"time"
)

// This file is the wait indicator: the one line on stderr — "⠹ reading
// cluster…" — that every networked command shows while it blocks, so a slow
// cluster or a hung GitHub read looks like waiting rather than like a hang. Like
// previewprogress.go it touches no network, and main_test.go's import ban
// applies to it in full.
//
// Four properties are the design, and the tests in spinner_test.go pin each:
//
//   - stdout is never touched. The indicator draws on stderr, and the wrappers
//     below pass stdout's bytes through unchanged, because scripts pipe it and
//     `bif status <app>` is used for its exit code.
//   - Off a terminal it does not exist. Every method is a no-op and the
//     wrappers ARE the underlying writers, so a pipe, a CI log or a test buffer
//     cannot receive a '\r' from here — structurally, as with progress.
//   - Nothing else can land beside it. Every other write a command makes goes
//     through a wrapper that erases the line first, under the same mutex the
//     animation draws under; a call site cannot forget to.
//   - It is gone before anything is final. stop erases the line and returns
//     only once the animation goroutine has exited, so callers stop before a
//     prompt or a result and know the line stays erased.
//
// It deliberately never hides the cursor: a hidden cursor has to be restored on
// every exit including SIGINT, and a spinner is not worth a signal handler.

const (
	// spinInterval is the frame rate.
	spinInterval = 90 * time.Millisecond
	// spinDelayTicks is how many ticks pass before the first frame, so the
	// first paint is at ~180ms: a command that answers faster than that — a
	// warm cluster read, a usage error — never draws, and so never flickers.
	spinDelayTicks = 2
)

// ticker starts a frame clock, returning its channel and the function that
// stops it. It is a value rather than a call to time.NewTicker so tests can
// hand in a channel they send on themselves, and get real frames without
// sleeping.
type ticker func() (<-chan time.Time, func())

func realTicker() (<-chan time.Time, func()) {
	t := time.NewTicker(spinInterval)
	return t.C, t.Stop
}

// spinEnv is everything outside the process the wait indicator depends on:
// whether stderr is a terminal that wants one, and the frame clock. It is a
// parameter rather than two package-level calls for previewEnv's reason — a Go
// test's stderr is never a terminal, so without it the drawing path could only
// ever run in production. The zero value is "not a terminal", which is what
// every existing caller in the tests gets.
type spinEnv struct {
	isTTY bool
	tick  ticker
}

// defaultSpinEnv is the real world, decided against the stream the indicator
// draws on: `bif status -v 2>log` gets none even with a terminal on stdout.
func defaultSpinEnv(stderr io.Writer) spinEnv {
	return spinEnv{isTTY: wantsSpinner(isTerminal(stderr), os.Getenv("TERM")), tick: realTicker}
}

// wantsSpinner is the terminal check plus TERM=dumb, which is how a terminal
// that cannot return the carriage (an editor's shell buffer, a serial console)
// says so. Separate so the TERM half is testable from a test with no terminal.
func wantsSpinner(isTTY bool, term string) bool {
	return isTTY && term != "dumb"
}

// animate calls frame on every tick, from its own goroutine, until the
// returned stop is called. stop returns only once the goroutine has exited, so
// no frame can be drawn after it — which is what lets a caller erase the line
// and know it will stay erased. Shared by the wait indicator and `bif preview
// up`'s poll loop, which are the two things in this CLI that move.
func animate(tick ticker, frame func()) (stop func()) {
	ticks, halt := tick()
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer halt()
		for {
			select {
			case <-quit:
				return
			case <-ticks:
				frame()
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// spinner is one command's wait indicator. A command makes one, defers stop,
// and replaces its own stdout and stderr with the wrappers before writing
// anything; wait then names each blocking phase and stop ends it.
type spinner struct {
	tty            bool
	tick           ticker
	rawOut, rawErr io.Writer

	// mu guards everything below AND every byte written to either stream
	// while the indicator exists, which is what makes "erase, then write"
	// atomic against the animation.
	mu    sync.Mutex
	bar   progress // the line itself, on stderr; reused for its rune padding
	label string
	ticks int // since this run started; frames are drawn from spinDelayTicks on
	frame int
	// midLine is whether the last write through a wrapper left a partial
	// line. Drawing then would '\r' over it, so the animation holds off until
	// a newline arrives.
	midLine bool
	halt    func() // stops the running animation; nil when stopped
}

func newSpinner(stdout, stderr io.Writer, env spinEnv) *spinner {
	return &spinner{
		tty:    env.isTTY,
		tick:   env.tick,
		rawOut: stdout,
		rawErr: stderr,
		bar:    progress{w: stderr, tty: env.isTTY},
	}
}

// stdout and stderr are the streams a command writes through once it has a
// spinner. Off a terminal they are the very writers it was given.
func (s *spinner) stdout() io.Writer { return s.wrap(s.rawOut) }
func (s *spinner) stderr() io.Writer { return s.wrap(s.rawErr) }

func (s *spinner) wrap(w io.Writer) io.Writer {
	if !s.tty {
		return w
	}
	return spinWriter{s: s, w: w}
}

// wait shows the indicator with label, or relabels it if it is already
// running (the new label appears on the next frame). Labels are short and
// lowercase — "reading cluster" — and the ellipsis is added here.
//
// A fresh start is taken to be at the start of a line: wait follows either a
// full line of output or a prompt the operator has just answered with Enter.
func (s *spinner) wait(label string) {
	if !s.tty {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.label = label
	if s.halt != nil {
		return
	}
	s.ticks, s.frame, s.midLine = 0, 0, false
	s.halt = animate(s.tick, s.onTick)
}

func (s *spinner) onTick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ticks++
	if s.ticks < spinDelayTicks || s.midLine {
		return
	}
	s.bar.write(spinnerFrame(s.frame) + " " + s.label + "…")
	s.frame++
}

// stop erases the indicator and ends its goroutine, returning only after the
// goroutine's last write. Idempotent, and a later wait starts it again — which
// is how promote stops for its prompt and resumes for the patch.
func (s *spinner) stop() {
	if !s.tty {
		return
	}
	s.mu.Lock()
	halt := s.halt
	s.halt = nil
	s.mu.Unlock()
	if halt == nil {
		return
	}
	// Outside mu: the goroutine may be waiting on it to draw a last frame.
	halt()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bar.clear()
}

// spinWriter erases the indicator before every write, under the indicator's
// own lock, and then writes the caller's bytes through untouched. The erase
// goes to stderr whichever stream is being written, so stdout's bytes are
// exactly what they would have been without it.
type spinWriter struct {
	s *spinner
	w io.Writer
}

func (sw spinWriter) Write(p []byte) (int, error) {
	sw.s.mu.Lock()
	defer sw.s.mu.Unlock()
	sw.s.bar.clear()
	if len(p) > 0 {
		sw.s.midLine = p[len(p)-1] != '\n'
	}
	return sw.w.Write(p)
}
