// Package debuglog provides opt-in, bounded, asynchronous diagnostic logging.
// Payloads must contain metadata only: never prompts, messages, or credentials.
package debuglog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const maxBytes = 16 << 20

type record struct {
	Time   time.Time `json:"time"`
	PID    int       `json:"pid"`
	Event  string    `json:"event"`
	Fields []any     `json:"fields,omitempty"`
}
type logger struct {
	queue   chan record
	done    chan struct{}
	dropped atomic.Uint64
}

var active atomic.Pointer[logger]
var gate sync.RWMutex
var sequence atomic.Uint64

// Start opens path before enabling logging. Close drains queued records.
// Call once at process startup, with no concurrent Start or Close calls.
func Start(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	l := &logger{queue: make(chan record, 1024), done: make(chan struct{})}
	active.Store(l)
	go func() {
		defer close(l.done)
		defer func() {
			if f != nil {
				f.Close()
			}
		}()
		info, _ := f.Stat()
		var size int64
		if info != nil {
			size = info.Size()
		}
		for r := range l.queue {
			if n := l.dropped.Swap(0); n > 0 {
				r.Fields = append(r.Fields, "dropped", n)
			}
			b, err := json.Marshal(r)
			if err != nil {
				continue
			}
			b = append(b, '\n')
			if size+int64(len(b)) > maxBytes {
				f.Close()
				// One backup bounds disk use to approximately 32 MiB.
				if err := os.Rename(path, path+".1"); err != nil {
					return
				}
				f, err = os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
				if err != nil {
					return
				}
				size = 0
			}
			n, err := f.Write(b)
			size += int64(n)
			if err != nil {
				return
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { gate.Lock(); active.Store(nil); close(l.queue); gate.Unlock(); <-l.done }) }, nil
}

// Event never waits for disk I/O. Overflow is reported on the next record.
func Event(event string, fields ...any) {
	gate.RLock()
	defer gate.RUnlock()
	l := active.Load()
	if l == nil {
		return
	}
	select {
	case l.queue <- record{time.Now().UTC(), os.Getpid(), event, append([]any(nil), fields...)}:
	default:
		l.dropped.Add(1)
	}
}

// Span records both entry and elapsed time, including time spent waiting.
func Span(event string, fields ...any) func() {
	if active.Load() == nil {
		return func() {}
	}
	fields = append(append([]any(nil), fields...), "span", sequence.Add(1))
	start := time.Now()
	Event(event+".start", fields...)
	return func() {
		Event(event+".end", append(fields, "duration_ms", float64(time.Since(start).Microseconds())/1000)...)
	}
}
