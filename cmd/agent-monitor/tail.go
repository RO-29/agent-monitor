package main

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const tailMaxChunk = 4 << 20

// TailFile invokes onLine for every newline-terminated chunk appended to path
// after the call returns. Survives truncation by detecting size shrink.
// Stops when the returned closer is invoked. All tails share one polling
// goroutine; a file that has been quiet is checked less often.
func TailFile(path string, onLine func(string)) func() {
	t := &tailEntry{path: path, onLine: onLine, lastGrow: time.Now()}
	if st, err := os.Stat(path); err == nil {
		t.pos = st.Size()
		t.lastGrow = st.ModTime()
	}
	tailer.mu.Lock()
	tailer.entries[t] = struct{}{}
	tailer.mu.Unlock()
	tailer.once.Do(func() { go tailLoop() })
	var once sync.Once
	return func() {
		once.Do(func() {
			tailer.mu.Lock()
			delete(tailer.entries, t)
			tailer.mu.Unlock()
		})
	}
}

type tailEntry struct {
	path     string
	onLine   func(string)
	pos      int64
	leftover string
	lastGrow time.Time
	next     time.Time
}

var tailer = struct {
	mu      sync.Mutex
	once    sync.Once
	entries map[*tailEntry]struct{}
	wakeCh  chan struct{}
}{entries: map[*tailEntry]struct{}{}, wakeCh: make(chan struct{}, 1)}

// tailInterval keeps live files at the original 1 s cadence and backs off to
// 30 s for files quiet for half an hour (a resumed session wakes within 30 s).
func tailInterval(quiet time.Duration) time.Duration {
	return min(max(quiet/60, time.Second), 30*time.Second)
}

func tailLoop() {
	tk := time.NewTicker(1 * time.Second)
	defer tk.Stop()
	for {
		var now time.Time
		select {
		case now = <-tk.C:
		case <-tailer.wakeCh:
			now = time.Now()
		}
		tailer.mu.Lock()
		due := make([]*tailEntry, 0, len(tailer.entries))
		for t := range tailer.entries {
			if !now.Before(t.next) {
				due = append(due, t)
			}
		}
		tailer.mu.Unlock()
		for _, t := range due {
			tailer.mu.Lock()
			_, live := tailer.entries[t]
			tailer.mu.Unlock()
			if live {
				t.poll(now)
			}
		}
	}
}

// WakeTail resets a tailed file's backoff and triggers an immediate poll.
func WakeTail(path string) {
	if path == "" {
		return
	}
	now := time.Now()
	woke := false
	tailer.mu.Lock()
	for t := range tailer.entries {
		if t.path == path {
			t.next = now
			t.lastGrow = now
			woke = true
		}
	}
	tailer.mu.Unlock()
	if woke {
		select {
		case tailer.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (t *tailEntry) poll(now time.Time) {
	defer func() {
		tailer.mu.Lock()
		t.next = now.Add(tailInterval(now.Sub(t.lastGrow)))
		tailer.mu.Unlock()
	}()
	st, err := os.Stat(t.path)
	if err != nil {
		return
	}
	if st.Size() < t.pos {
		t.pos = 0 // truncated/rotated
		t.leftover = ""
	}
	if st.Size() == t.pos {
		return
	}
	tailer.mu.Lock()
	t.lastGrow = now
	tailer.mu.Unlock()
	f, err := os.Open(t.path)
	if err != nil {
		return
	}
	if _, err := f.Seek(t.pos, 0); err != nil {
		f.Close()
		return
	}
	delta := st.Size() - t.pos
	if delta > tailMaxChunk {
		delta = tailMaxChunk
	}
	buf := make([]byte, delta)
	read, err := f.Read(buf)
	f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	if read == 0 {
		return
	}
	t.pos += int64(read)
	text := t.leftover + string(buf[:read])
	lines := strings.Split(text, "\n")
	// Last element is the partial line (no trailing newline yet) — save it.
	t.leftover = lines[len(lines)-1]
	for _, line := range lines[:len(lines)-1] {
		if line != "" {
			t.onLine(line)
		}
	}
}
