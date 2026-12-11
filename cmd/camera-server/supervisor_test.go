package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dh-fwd/internal/exitcode"
)

func TestBackoff(t *testing.T) {
	b := backoff{min: 5 * time.Second, max: 5 * time.Minute, stable: time.Minute}
	for i, want := range []time.Duration{5, 10, 20, 40, 80, 160, 300, 300} {
		if got := b.next(time.Second); got != want*time.Second {
			t.Fatalf("delay %d = %s, want %s", i, got, want*time.Second)
		}
	}
	if got := b.next(time.Minute); got != 5*time.Second {
		t.Errorf("after a stable run the delay is %s, want 5s", got)
	}
	if got := b.next(time.Second); got != 10*time.Second {
		t.Errorf("the delay after a restart that did not last is %s, want 10s", got)
	}
}

func TestClassifyBridge(t *testing.T) {
	cases := []struct {
		status int
		want   outcome
	}{
		{exitcode.Auth, halt},
		{exitcode.Config, halt},
		{exitcode.NotFound, retry},
		{exitcode.Retry, retry},
		{0, crash},
		{exitcode.Failure, crash},
		{2, crash},
		{137, crash},
		{-1, crash},
	}
	for _, tc := range cases {
		if got := classifyBridge(tc.status); got != tc.want {
			t.Errorf("classifyBridge(%d) = %d, want %d", tc.status, got, tc.want)
		}
	}
}

func TestOpenConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	f, err := openConfig("viewer", write("good.json", `{"a":1}`))
	if err != nil {
		t.Fatalf("a regular file with content must open: %v", err)
	}
	content, _ := io.ReadAll(f)
	f.Close()
	if string(content) != `{"a":1}` {
		t.Errorf("read %q", content)
	}

	missing := filepath.Join(dir, "missing.json")
	if _, err := openConfig("viewer", missing); !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "Compose secret") {
		t.Errorf("a missing file must say how to provide it, got: %v", err)
	}

	for name, path := range map[string]string{"empty file": write("empty.json", ""), "directory": dir} {
		if _, err := openConfig("bridge", path); err == nil || !strings.Contains(err.Error(), "non-empty file") {
			t.Errorf("%s: got %v, want a non-empty file error", name, err)
		}
	}
}
