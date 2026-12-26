package terminal

import (
	"io"
	"reflect"
	"sync"
	"testing"
	"time"
)

// recordingTerminal stands in for a real PTY while testing the close path.
type recordingTerminal struct {
	mu     sync.Mutex
	writes [][]byte
	closes int
}

func (r *recordingTerminal) Close() error {
	r.mu.Lock()
	r.closes++
	r.mu.Unlock()
	return nil
}

func (r *recordingTerminal) Read(p []byte) (int, error) { return 0, io.EOF }

func (r *recordingTerminal) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.writes = append(r.writes, append([]byte(nil), p...))
	r.mu.Unlock()
	return len(p), nil
}

func (r *recordingTerminal) Resize(cols, rows int) error { return nil }

func (r *recordingTerminal) Wait() error { return nil }

func (r *recordingTerminal) snapshot() ([][]byte, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.writes...), r.closes
}

func withExitKeystrokes(t *testing.T, enabled bool) {
	t.Helper()
	original := flags.WebSshKeystrokes
	flags.WebSshKeystrokes = enabled
	t.Cleanup(func() { flags.WebSshKeystrokes = original })
}

// Closing a Web SSH session must not type into the PTY: whatever owns the
// foreground (an editor, a pager, tmux/screen) would act on those keystrokes.
func TestGracefulCloseDoesNotInjectKeystrokesByDefault(t *testing.T) {
	withExitKeystrokes(t, false)

	term := &recordingTerminal{}
	start := time.Now()
	if err := gracefulClose(term); err != nil {
		t.Fatalf("gracefulClose: %v", err)
	}
	elapsed := time.Since(start)

	writes, closes := term.snapshot()
	if len(writes) != 0 {
		t.Fatalf("close must not type into the PTY by default, got %q", writes)
	}
	if closes != 1 {
		t.Fatalf("expected the terminal to be closed once, got %d", closes)
	}
	// The old path slept ~550ms per close while pretending to be graceful.
	if elapsed > 100*time.Millisecond {
		t.Fatalf("default close should not sleep, took %v", elapsed)
	}
}

func TestGracefulCloseInjectsKeystrokesOnlyWhenOptedIn(t *testing.T) {
	withExitKeystrokes(t, true)

	term := &recordingTerminal{}
	if err := gracefulClose(term); err != nil {
		t.Fatalf("gracefulClose: %v", err)
	}

	writes, closes := term.snapshot()
	want := [][]byte{{3}, {3}, {3}, {4}, []byte("exit\n")}
	if !reflect.DeepEqual(writes, want) {
		t.Fatalf("unexpected keystrokes:\nwant %q\n got %q", want, writes)
	}
	if closes != 1 {
		t.Fatalf("expected the terminal to be closed once, got %d", closes)
	}
}

// A failing write during the opt-in path must not stop the terminal closing.
func TestGracefulCloseClosesEvenIfKeystrokeWriteFails(t *testing.T) {
	withExitKeystrokes(t, true)

	term := &failingWriteTerminal{}
	if err := gracefulClose(term); err != nil {
		t.Fatalf("gracefulClose: %v", err)
	}
	if !term.closed {
		t.Fatal("expected the terminal to be closed after a failed keystroke write")
	}
}

type failingWriteTerminal struct {
	closed bool
}

func (f *failingWriteTerminal) Close() error {
	f.closed = true
	return nil
}

func (f *failingWriteTerminal) Read(p []byte) (int, error) { return 0, io.EOF }

func (f *failingWriteTerminal) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }

func (f *failingWriteTerminal) Resize(cols, rows int) error { return nil }

func (f *failingWriteTerminal) Wait() error { return nil }
