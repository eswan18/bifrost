package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/eswan18/bifrost/internal/commitlog"
	"github.com/eswan18/bifrost/internal/kube"
)

// ---- the two kinds of frame clock ---------------------------------------

// manualSpin is a terminal whose clock never ticks on its own: the animation
// goroutine runs (so wait and stop are exercised for real) but draws nothing
// until the test calls onTick itself. That makes the bytes exact — a ticker
// channel can only say a frame was RECEIVED, not that it finished drawing.
var manualSpin = spinEnv{isTTY: true, tick: func() (<-chan time.Time, func()) { return nil, func() {} }}

// chanSpin is a terminal whose clock is a channel the test sends on. Sends are
// unbuffered, so the code under test advances exactly as far as the test
// pushes it; used where the frames must come from the real goroutine while a
// network call blocks.
func chanSpin() (spinEnv, chan time.Time) {
	ch := make(chan time.Time)
	return spinEnv{isTTY: true, tick: func() (<-chan time.Time, func()) { return ch, func() {} }}, ch
}

// sendTicks pushes n frames into a chanSpin clock.
func sendTicks(ch chan<- time.Time, n int) {
	for range n {
		ch <- time.Time{}
	}
}

// screen renders bytes the way a terminal shows them: '\r' returns to column
// 0, '\n' starts a new line, anything else overwrites the cell under the
// cursor. Trailing blanks are dropped, since erasing a line writes spaces.
//
// It is how the end-to-end tests below ask the question that matters — would
// the operator see anything different from a run with no spinner at all? — in
// a way that holds whichever order the animation and the command's own writes
// happened to interleave in.
func screen(raw string) string {
	lines := [][]rune{nil}
	row, col := 0, 0
	for _, r := range raw {
		switch r {
		case '\r':
			col = 0
		case '\n':
			row, col = row+1, 0
			if row == len(lines) {
				lines = append(lines, nil)
			}
		default:
			for len(lines[row]) <= col {
				lines[row] = append(lines[row], ' ')
			}
			lines[row][col] = r
			col++
		}
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.TrimRight(string(l), " ")
	}
	return strings.Join(out, "\n")
}

// erase is what stop and the wrappers write over a drawn line of text.
func erase(text string) string {
	return "\r" + strings.Repeat(" ", utf8.RuneCountInString(text)) + "\r"
}

// ---- the indicator itself -----------------------------------------------

// TestSpinnerOffATerminalIsInert is the piped-output contract, and it is
// structural: the wrappers are the very writers the command was given, wait
// never starts a clock, and so there is no path from here to a '\r' in a pipe,
// a CI log or `bif status -v > file`.
func TestSpinnerOffATerminalIsInert(t *testing.T) {
	var out, errb bytes.Buffer
	s := newSpinner(&out, &errb, spinEnv{isTTY: false, tick: func() (<-chan time.Time, func()) {
		t.Fatal("a spinner off a terminal started a clock")
		return nil, nil
	}})
	if s.stdout() != io.Writer(&out) || s.stderr() != io.Writer(&errb) {
		t.Fatal("off a terminal, the wrappers must be the original writers")
	}
	s.wait("reading cluster")
	outln(s.stdout(), "table")
	outln(s.stderr(), "Warning: x")
	s.stop()
	s.stop()
	if out.String() != "table\n" || errb.String() != "Warning: x\n" {
		t.Errorf("stdout %q, stderr %q; want exactly what was written", out.String(), errb.String())
	}
}

// TestSpinnerDelaysFirstPaint: a command that finishes inside the delay never
// draws, so it never flickers — and stop then has nothing to erase, so it
// writes nothing either.
func TestSpinnerDelaysFirstPaint(t *testing.T) {
	var errb bytes.Buffer
	s := newSpinner(io.Discard, &errb, manualSpin)
	s.wait("reading cluster")
	for range spinDelayTicks - 1 {
		s.onTick()
	}
	s.stop()
	if errb.String() != "" {
		t.Errorf("stderr = %q, want nothing before the first-paint delay", errb.String())
	}
}

// TestSpinnerDrawsFramesThenErases: frames redraw one line in place, advance
// through the braille glyphs, carry the label, and stop leaves the line blank
// with the cursor back at column 0.
func TestSpinnerDrawsFramesThenErases(t *testing.T) {
	var errb bytes.Buffer
	s := newSpinner(io.Discard, &errb, manualSpin)
	s.wait("reading cluster")
	for range spinDelayTicks + 1 {
		s.onTick()
	}
	s.stop()

	want := "\r⠋ reading cluster…" + "\r⠙ reading cluster…" + erase("⠙ reading cluster…")
	if errb.String() != want {
		t.Errorf("stderr:\n%q\nwant:\n%q", errb.String(), want)
	}
}

// TestSpinnerRelabelsAndPadsByRunes: a phase change shows on the next frame,
// and a shorter label blanks the tail of a longer one, counted in runes — the
// glyph and the ellipsis are three bytes each.
func TestSpinnerRelabelsAndPadsByRunes(t *testing.T) {
	var errb bytes.Buffer
	s := newSpinner(io.Discard, &errb, manualSpin)
	s.wait("reading commits from GitHub")
	for range spinDelayTicks {
		s.onTick()
	}
	s.wait("promoting x")
	s.onTick()
	s.stop()

	long, short := "⠋ reading commits from GitHub…", "⠙ promoting x…"
	pad := strings.Repeat(" ", utf8.RuneCountInString(long)-utf8.RuneCountInString(short))
	want := "\r" + long + "\r" + short + pad + erase(short)
	if errb.String() != want {
		t.Errorf("stderr:\n%q\nwant:\n%q", errb.String(), want)
	}
}

// TestSpinnerWritesEraseTheLineFirst: anything a command prints while the
// indicator is up — a warning on stderr, a row on stdout — lands on a clean
// line, and stdout's bytes are exactly the command's own.
func TestSpinnerWritesEraseTheLineFirst(t *testing.T) {
	var out, errb bytes.Buffer
	s := newSpinner(&out, &errb, manualSpin)
	s.wait("reading cluster")
	for range spinDelayTicks {
		s.onTick()
	}
	outln(s.stderr(), "Warning: could not read Cloud Build status")
	s.onTick()
	outln(s.stdout(), "bifrost")
	s.stop()

	frame0, frame1 := "⠋ reading cluster…", "⠙ reading cluster…"
	wantErr := "\r" + frame0 + erase(frame0) + "Warning: could not read Cloud Build status\n" +
		"\r" + frame1 + erase(frame1)
	if errb.String() != wantErr {
		t.Errorf("stderr:\n%q\nwant:\n%q", errb.String(), wantErr)
	}
	if out.String() != "bifrost\n" {
		t.Errorf("stdout = %q, want only the command's own bytes", out.String())
	}
}

// TestSpinnerHoldsOffOverAPartialLine: a '\r' after a write with no newline
// would return over that write and draw on top of it, so the animation waits
// for the line to be finished.
func TestSpinnerHoldsOffOverAPartialLine(t *testing.T) {
	var term bytes.Buffer
	s := newSpinner(&term, &term, manualSpin)
	s.wait("reading cluster")
	outf(s.stdout(), "half a line")
	for range spinDelayTicks + 3 {
		s.onTick()
	}
	if strings.Contains(term.String(), "\r") {
		t.Fatalf("drew over a partial line: %q", term.String())
	}
	outln(s.stdout(), " and the rest")
	s.onTick()
	s.stop()
	if got := screen(term.String()); got != "half a line and the rest\n" {
		t.Errorf("screen = %q", got)
	}
}

// TestSpinnerStopIsIdempotentAndRestartable: stop with nothing running is a
// no-op, a second stop is a no-op, and wait after stop starts over — with the
// first-paint delay again, which is how promote resumes after its prompt.
func TestSpinnerStopIsIdempotentAndRestartable(t *testing.T) {
	var errb bytes.Buffer
	s := newSpinner(io.Discard, &errb, manualSpin)
	s.stop()
	s.wait("reading cluster")
	for range spinDelayTicks {
		s.onTick()
	}
	s.stop()
	s.stop()
	first := errb.String()
	if first != "\r⠋ reading cluster…"+erase("⠋ reading cluster…") {
		t.Fatalf("first run wrote %q", first)
	}

	s.wait("promoting bifrost")
	s.onTick()
	if errb.String() != first {
		t.Fatalf("restart drew before the delay: %q", strings.TrimPrefix(errb.String(), first))
	}
	s.onTick()
	s.stop()
	want := first + "\r⠋ promoting bifrost…" + erase("⠋ promoting bifrost…")
	if errb.String() != want {
		t.Errorf("stderr:\n%q\nwant:\n%q", errb.String(), want)
	}
}

// TestAnimateStopWaitsForTheLastFrame: every tick the goroutine took is drawn
// before stop returns, so a caller erasing after stop cannot be overdrawn.
func TestAnimateStopWaitsForTheLastFrame(t *testing.T) {
	env, ch := chanSpin()
	var mu sync.Mutex
	frames := 0
	stop := animate(env.tick, func() {
		time.Sleep(time.Millisecond) // a slow draw, to give a racing stop its chance
		mu.Lock()
		frames++
		mu.Unlock()
	})
	sendTicks(ch, 5)
	stop()
	mu.Lock()
	defer mu.Unlock()
	if frames != 5 {
		t.Errorf("frames drawn by the time stop returned = %d, want 5", frames)
	}
}

func TestWantsSpinner(t *testing.T) {
	for _, tc := range []struct {
		tty  bool
		term string
		want bool
	}{
		{true, "xterm-256color", true},
		{true, "", true},
		{true, "dumb", false},
		{false, "xterm-256color", false},
	} {
		if got := wantsSpinner(tc.tty, tc.term); got != tc.want {
			t.Errorf("wantsSpinner(%v, %q) = %v, want %v", tc.tty, tc.term, got, tc.want)
		}
	}
}

// TestDefaultSpinEnvIsWired: the real command gets a real clock, and a buffer
// — what every test drives run() with — is not a terminal, which is why the
// rest of this package's tests see none of this.
func TestDefaultSpinEnvIsWired(t *testing.T) {
	env := defaultSpinEnv(&bytes.Buffer{})
	if env.isTTY {
		t.Error("a bytes.Buffer was reported as a terminal")
	}
	if env.tick == nil {
		t.Fatal("defaultSpinEnv left the clock nil")
	}
}

// ---- end to end ---------------------------------------------------------

// tickingCluster is a fakeCluster whose every call blocks long enough for the
// indicator to draw: each one pushes frames through the clock before
// answering, the way a slow API server would hold the call open.
type tickingCluster struct {
	*fakeCluster
	ticks chan<- time.Time
}

func (c tickingCluster) ListPods(ctx context.Context, ns string) ([]kube.PodInfo, error) {
	sendTicks(c.ticks, spinDelayTicks+2)
	return c.fakeCluster.ListPods(ctx, ns)
}

func (c tickingCluster) PatchAppImage(ctx context.Context, app, env, image string) error {
	sendTicks(c.ticks, spinDelayTicks+2)
	return c.fakeCluster.PatchAppImage(ctx, app, env, image)
}

// slowGitHub holds every commit read open the same way, then fails it, so the
// run prints the one GitHub warning in the middle of the indicator. ticks is
// nil for the plain run, which must not block.
type slowGitHub struct{ ticks chan<- time.Time }

func (g slowGitHub) Between(context.Context, string, string, string, string) (commitlog.Range, error) {
	if g.ticks != nil {
		sendTicks(g.ticks, spinDelayTicks+2)
	}
	return commitlog.Range{}, errors.New("GitHub is slow today")
}

func (g slowGitHub) MarkRead(context.Context, string, string, int) error { return nil }

func (g slowGitHub) dial(context.Context) (commitReader, error) { return g, nil }

// spinRun is one command run twice — on a terminal with the clock ticking
// through every cluster and GitHub call, and plainly — each time with stdout
// and stderr interleaved into one buffer as they are on a real terminal, and
// once more on the terminal with the streams kept apart.
type spinRun struct {
	term, plain      string // the interleaved transcripts
	stdout, plainOut string // stdout alone
}

func runSpinning(t *testing.T, newCluster func() *fakeCluster, stdin string, cmd func(env spinEnv, cluster promoter, commits func(context.Context) (commitReader, error), stdin io.Reader, stdout, stderr io.Writer) int) spinRun {
	t.Helper()
	exec := func(env spinEnv, ticks chan time.Time, stdout, stderr io.Writer) {
		fake := newCluster()
		var cluster promoter = fake
		if ticks != nil {
			cluster = tickingCluster{fakeCluster: fake, ticks: ticks}
		}
		cmd(env, cluster, slowGitHub{ticks: ticks}.dial, strings.NewReader(stdin), stdout, stderr)
	}

	var term, plain, out, plainOut bytes.Buffer
	env, ch := chanSpin()
	exec(env, ch, &term, &term)
	exec(spinEnv{}, nil, &plain, &plain)
	env, ch = chanSpin()
	exec(env, ch, &out, io.Discard)
	exec(spinEnv{}, nil, &plainOut, io.Discard)
	return spinRun{term: term.String(), plain: plain.String(), stdout: out.String(), plainOut: plainOut.String()}
}

// check asserts the three things a spinner run owes the operator: it was
// visible, it left the screen exactly as a run without it would have, and
// stdout never knew it was there.
func (r spinRun) check(t *testing.T, labels ...string) {
	t.Helper()
	for _, label := range labels {
		if !strings.Contains(r.term, label+"…") {
			t.Errorf("terminal run never showed %q:\n%q", label+"…", r.term)
		}
	}
	if got, want := screen(r.term), screen(r.plain); got != want {
		t.Errorf("the spinner changed what is left on screen:\n%s\n--- want ---\n%s\n--- raw ---\n%q", got, want, r.term)
	}
	if r.stdout != r.plainOut {
		t.Errorf("stdout differs on a terminal:\n%q\nwant:\n%q", r.stdout, r.plainOut)
	}
	if strings.ContainsAny(r.plainOut+r.plain, "\r\x1b") {
		t.Errorf("a run off a terminal wrote control bytes: %q", r.plain)
	}
}

// TestStatusSpinnerOnATerminal: every form of `bif status` that reads the
// cluster shows the indicator while it does, a pod-list error and the Cloud
// Build warning both print on clean lines in the middle of it, and the table
// lands on a screen with no trace of it.
func TestStatusSpinnerOnATerminal(t *testing.T) {
	newCluster := func() *fakeCluster {
		return &fakeCluster{
			images: map[string][]string{
				"bifrost-staging": {image("bifrost", "abc1234")},
				"bifrost-prod":    {image("bifrost", "def5678")},
				"comms-staging":   {image("comms", "abc1234")},
			},
			errs: map[string]error{"comms-prod": errors.New("forbidden")},
		}
	}
	for _, tc := range []struct {
		args   []string
		labels []string
	}{
		{[]string{"bifrost", "comms"}, []string{"reading cluster"}},
		{[]string{"bifrost", "comms", "-v"}, []string{"reading cluster", "reading commits from GitHub"}},
		{[]string{"bifrost", "comms", "-vv"}, []string{"reading cluster", "reading commits from GitHub"}},
		{[]string{"bifrost", "comms", "-a"}, []string{"reading cluster"}},
		{[]string{"bifrost"}, []string{"reading cluster"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			r := runSpinning(t, newCluster, "", func(env spinEnv, cluster promoter, commits func(context.Context) (commitReader, error), _ io.Reader, stdout, stderr io.Writer) int {
				return statusCmd(context.Background(), tc.args, stdout, stderr, env,
					readOnly(func() (promoter, error) { return cluster, nil }),
					unreachableBuilds, unreachableDigests, readOnlyCommits(commits))
			})
			r.check(t, tc.labels...)
		})
	}
}

// TestPromoteSpinnerStopsForThePrompt: the plan reads show the indicator, it
// is gone before the plan and the prompt print, and — on a yes — it comes back
// for the patch and is gone again before the result.
func TestPromoteSpinnerStopsForThePrompt(t *testing.T) {
	newCluster := func() *fakeCluster {
		return &fakeCluster{images: map[string][]string{
			"bifrost-staging": {image("bifrost", "abc1234")},
			"bifrost-prod":    {image("bifrost", "def5678")},
			"comms-staging":   {image("comms", "abc1234")},
			"comms-prod":      {image("comms", "def5678")},
		}}
	}
	for _, tc := range []struct {
		name   string
		args   []string
		stdin  string
		labels []string
	}{
		{"declined", []string{"bifrost"}, "n\n", []string{"reading cluster", "reading commits from GitHub"}},
		{"confirmed", []string{"bifrost"}, "y\n", []string{"reading cluster", "promoting bifrost"}},
		{"several, confirmed", []string{"bifrost", "comms"}, "y\n", []string{"reading cluster", "promoting bifrost", "promoting comms"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runSpinning(t, newCluster, tc.stdin, func(env spinEnv, cluster promoter, commits func(context.Context) (commitReader, error), stdin io.Reader, stdout, stderr io.Writer) int {
				return promoteCmd(context.Background(), tc.args, stdin, stdout, stderr, env,
					func() (promoter, error) { return cluster, nil }, commits)
			})
			r.check(t, tc.labels...)
			if !strings.Contains(r.term, "[y/N] ") {
				t.Fatalf("no prompt in %q", r.term)
			}
			// On a terminal the prompt is the last thing written before the
			// answer is read; nothing may be drawn after it on that line.
			before, _, _ := strings.Cut(r.term, "[y/N] ")
			if i := strings.LastIndex(before, "\n"); strings.ContainsAny(before[i+1:], string(spinnerFrames)+"\r") {
				t.Errorf("the prompt's line carries spinner output: %q", before[i+1:])
			}
		})
	}
}

// TestPreviewListSpinnerOnATerminal: the indicator runs while bifrost holds
// the request open, and the table prints on a clean screen.
func TestPreviewListSpinnerOnATerminal(t *testing.T) {
	exec := func(env spinEnv, ticks chan time.Time, stdout, stderr io.Writer) {
		f := newFakeBifrost(t, func(w http.ResponseWriter, _ *http.Request) {
			if ticks != nil {
				sendTicks(ticks, spinDelayTicks+2)
			}
			jsonHandler(http.StatusOK, listFixture)(w, nil)
		})
		if code := previewCmd(context.Background(), []string{"list"}, strings.NewReader(""), stdout, stderr, env, f.dial()); code != 0 {
			t.Fatalf("exit = %d", code)
		}
	}
	var term, plain, out, plainOut bytes.Buffer
	env, ch := chanSpin()
	exec(env, ch, &term, &term)
	exec(spinEnv{}, nil, &plain, &plain)
	env, ch = chanSpin()
	exec(env, ch, &out, io.Discard)
	exec(spinEnv{}, nil, &plainOut, io.Discard)
	spinRun{term: term.String(), plain: plain.String(), stdout: out.String(), plainOut: plainOut.String()}.check(t, "reading previews")
}

// ---- `bif preview up`'s poll loop ---------------------------------------

// lockedClock is fakeClock made safe to read from the animation goroutine
// while the loop's sleep advances it, and its sleep pushes frames through the
// animation's clock first — which is the three seconds the loop spends
// sleeping, compressed.
type lockedClock struct {
	mu    sync.Mutex
	c     *fakeClock
	ticks chan<- time.Time
}

func (l *lockedClock) now() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.now()
}

func (l *lockedClock) sleep(d time.Duration) {
	sendTicks(l.ticks, 3)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.c.sleep(d)
}

// TestPreviewUpProgressAnimatesBetweenPolls: on the real ticker the live line
// moves between polls, and what ends up on screen — the finalised steps in the
// scrollback, the URLs, no half-drawn spinner — is exactly what the
// one-frame-per-poll rendering pinned by TestPreviewUpTTYProgressRedrawsOneLine
// leaves.
func TestPreviewUpProgressAnimatesBetweenPolls(t *testing.T) {
	still, stderr, code := execUp(newUp(t, &upScript{polls: pollSequence()}), ttyEnv(newClock()), "feat/x")
	if code != 0 {
		t.Fatalf("exit = %d (stderr %q)", code, stderr)
	}

	ch := make(chan time.Time)
	clock := &lockedClock{c: newClock(), ticks: ch}
	env := previewEnv{now: clock.now, sleep: clock.sleep, isTTY: true,
		tick: func() (<-chan time.Time, func()) { return ch, func() {} }}
	moving, stderr, code := execUp(newUp(t, &upScript{polls: pollSequence()}), env, "feat/x")
	if code != 0 {
		t.Fatalf("exit = %d (stderr %q)", code, stderr)
	}

	// The per-poll rendering only ever shows ⠋ and ⠙. Frames past those can
	// only have come from the animation, during the sleep after the first
	// step appeared.
	if !strings.Contains(moving, "⠹ resolving membership") {
		t.Errorf("the line did not animate between polls:\n%q", moving)
	}
	if screen(moving) != screen(still) {
		t.Errorf("animation changed the final screen:\n%s\n--- want ---\n%s", screen(moving), screen(still))
	}
}
