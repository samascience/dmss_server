package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func statusJSON(capturedAt ...time.Time) string {
	cameras := make([]string, len(capturedAt))
	for i, at := range capturedAt {
		cameras[i] = fmt.Sprintf(`{"channel":%d,"capturedAt":%q}`, i+1, at.UTC().Format(time.RFC3339))
	}
	return `{"refreshSeconds":5,"cameras":[` + strings.Join(cameras, ",") + `]}`
}

func serve(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL + "/api/status"
}

func TestProbeAddr(t *testing.T) {
	cases := []struct {
		listen  string
		want    string
		wantErr bool
	}{
		{listen: "0.0.0.0:8080", want: "127.0.0.1:8080"},
		{listen: ":8080", want: "127.0.0.1:8080"},
		{listen: "[::]:8080", want: "127.0.0.1:8080"},
		{listen: "127.0.0.1:9000", want: "127.0.0.1:9000"},
		{listen: "192.168.1.5:8080", want: "192.168.1.5:8080"},
		{listen: "8080", wantErr: true},
		{listen: "0.0.0.0:", wantErr: true},
		{listen: "0.0.0.0:0", wantErr: true},
		{listen: "0.0.0.0:65536", wantErr: true},
		{listen: "0.0.0.0:http", wantErr: true},
	}
	for _, tc := range cases {
		got, err := probeAddr(tc.listen)
		if tc.wantErr != (err != nil) || got != tc.want {
			t.Errorf("probeAddr(%q) = %q, %v; want %q, error %v", tc.listen, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestCheckFresh(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	maxAge := time.Minute
	cases := []struct {
		name  string
		times []time.Time
		ok    bool
	}{
		{"one fresh camera is enough", []time.Time{{}, now.Add(-time.Hour), now.Add(-10 * time.Second)}, true},
		{"exactly at the limit", []time.Time{now.Add(-maxAge)}, true},
		{"all stale", []time.Time{now.Add(-2 * time.Minute), now.Add(-time.Hour)}, false},
		{"never captured", []time.Time{{}, {}, {}, {}}, false},
		{"no cameras", nil, false},
	}
	for _, tc := range cases {
		var status viewerStatus
		for _, at := range tc.times {
			status.Cameras = append(status.Cameras, struct {
				CapturedAt time.Time `json:"capturedAt"`
			}{at})
		}
		if err := checkFresh(status, now, maxAge); (err == nil) != tc.ok {
			t.Errorf("%s: checkFresh error = %v, want ok = %v", tc.name, err, tc.ok)
		}
	}
}

func TestHealthcheckCommand(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    int
	}{
		{"fresh snapshot", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, statusJSON(time.Time{}, now, time.Time{}, time.Time{}))
		}, 0},
		{"stale snapshots", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, statusJSON(now.Add(-time.Hour), now.Add(-time.Hour)))
		}, 1},
		{"nothing captured yet", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, statusJSON(time.Time{}, time.Time{}, time.Time{}, time.Time{}))
		}, 1},
		{"server error", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", http.StatusInternalServerError)
		}, 1},
		{"redirect is not followed", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}, 1},
		{"not JSON", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "<html>")
		}, 1},
	}
	for _, tc := range cases {
		var stderr bytes.Buffer
		url := serve(t, tc.handler)
		if got := healthcheckCommand([]string{"-url", url}, &stderr); got != tc.want {
			t.Errorf("%s: exit status %d, want %d (stderr %q)", tc.name, got, tc.want, stderr.String())
		}
		if tc.want == 1 && !strings.HasPrefix(stderr.String(), "unhealthy: ") {
			t.Errorf("%s: stderr %q does not explain the failure", tc.name, stderr.String())
		}
	}

	t.Run("nothing is listening", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		url := server.URL + "/api/status"
		server.Close()
		var stderr bytes.Buffer
		if got := healthcheckCommand([]string{"-url", url}, &stderr); got != 1 {
			t.Errorf("exit status %d, want 1", got)
		}
	})

	t.Run("max-age is honoured", func(t *testing.T) {
		url := serve(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, statusJSON(time.Now().Add(-30*time.Second)))
		})
		var stderr bytes.Buffer
		if got := healthcheckCommand([]string{"-url", url, "-max-age", "1m"}, &stderr); got != 0 {
			t.Errorf("30s old snapshot with -max-age 1m: exit status %d, want 0", got)
		}
		if got := healthcheckCommand([]string{"-url", url, "-max-age", "10s"}, &stderr); got != 1 {
			t.Errorf("30s old snapshot with -max-age 10s: exit status %d, want 1", got)
		}
	})
}

func TestViewerReadyDoesNotNeedFreshSnapshots(t *testing.T) {
	waiting := serve(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, statusJSON(time.Time{}, time.Time{}, time.Time{}, time.Time{}))
	})
	if err := viewerReady(waiting)(context.Background()); err != nil {
		t.Errorf("a viewer that has not captured anything yet must count as ready: %v", err)
	}
	broken := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusServiceUnavailable)
	})
	if err := viewerReady(broken)(context.Background()); err == nil {
		t.Error("a viewer answering 503 must not count as ready")
	}
}

func TestRunArguments(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		want   int
		stderr string
	}{
		{"help", []string{"-h"}, 0, "-viewer-config"},
		{"unknown flag", []string{"-nope"}, 2, "flag provided but not defined"},
		{"positional argument", []string{"extra"}, 2, "never from arguments"},
		{"malformed listen address", []string{"-listen", "8080"}, 2, "invalid -listen"},
		{"healthcheck unknown flag", []string{"healthcheck", "-nope"}, 2, "flag provided but not defined"},
	}
	for _, tc := range cases {
		var stderr bytes.Buffer
		if got := run(tc.args, &stderr); got != tc.want {
			t.Errorf("%s: exit status %d, want %d", tc.name, got, tc.want)
		}
		if !strings.Contains(stderr.String(), tc.stderr) {
			t.Errorf("%s: stderr %q does not mention %q", tc.name, stderr.String(), tc.stderr)
		}
	}
}
