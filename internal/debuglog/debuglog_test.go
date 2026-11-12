package debuglog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestDrainAndDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "debug.jsonl")
	Event("disabled")
	closeLog, err := Start(path)
	if err != nil {
		t.Fatal(err)
	}
	end := Span("operation", "item", "abc")
	end()
	closeLog()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []record
	for _, line := range splitLines(data) {
		var r record
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	if len(records) != 2 || records[0].Event != "operation.start" || records[1].Event != "operation.end" {
		t.Fatalf("records: %s", data)
	}
	Event("disabled")
	after, _ := os.ReadFile(path)
	if string(after) != string(data) {
		t.Fatal("disabled logger wrote data")
	}
}

func splitLines(b []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			lines = append(lines, b[start:i])
			start = i + 1
		}
	}
	return lines
}

func TestRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "debug.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxBytes); err != nil {
		t.Fatal(err)
	}
	f.Close()
	closeLog, err := Start(path)
	if err != nil {
		t.Fatal(err)
	}
	Event("rotate")
	closeLog()
	backup, err := os.Stat(path + ".1")
	if err != nil || backup.Size() != maxBytes {
		t.Fatalf("backup: %v %v", backup, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r record
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	if r.Event != "rotate" {
		t.Fatalf("%s", data)
	}
}

func TestConcurrentShutdown(t *testing.T) {
	closeLog, err := Start(filepath.Join(t.TempDir(), "debug.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				Event("busy")
			}
		}()
	}
	closeLog()
	wg.Wait()
}
