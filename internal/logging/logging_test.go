package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hehe.log")
	w, err := newRotatingWriter(path, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 40) + "\n"
	for i := 0; i < 10; i++ {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	w.file.Close()
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}
	info, _ := os.Stat(path)
	if info.Size() > 100 {
		t.Fatalf("current log size = %d, want <= 100", info.Size())
	}
}

func TestManagerFileAndRing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "hehe.log")
	m, err := NewWithFile("info", map[string]string{"noisy": "error"}, path)
	if err != nil {
		t.Fatal(err)
	}
	m.Logger("main").Info("hello world")
	m.Logger("noisy").Info("should be filtered")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "hello world") || strings.Contains(string(data), "should be filtered") {
		t.Fatalf("log file content wrong: %s", data)
	}
	recent := m.Recent("", "", 10)
	if len(recent) != 1 || recent[0].Message != "hello world" {
		t.Fatalf("ring = %+v", recent)
	}
	if m.LogFilePath() != path {
		t.Fatalf("LogFilePath = %q", m.LogFilePath())
	}
}
