package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestFourCamerasRefreshEveryFiveSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls [4]atomic.Int32
		d := newDashboard(func(ctx context.Context, channel int) ([]byte, error) {
			calls[channel-1].Add(1)
			return []byte{byte(channel)}, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := d.start(ctx)
		synctest.Wait()
		for i := range calls {
			if calls[i].Load() != 1 {
				t.Fatalf("camera %d was not captured immediately", i+1)
			}
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		for i := range calls {
			if calls[i].Load() != 1 {
				t.Fatalf("camera %d refreshed before five seconds", i+1)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		for i := range calls {
			if calls[i].Load() != 2 {
				t.Fatalf("camera %d did not refresh at five seconds", i+1)
			}
		}
		cancel()
		<-done
	})
}

func TestSharedCaptureRateChangesWaitingWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls [4]atomic.Int32
		d := newDashboard(func(ctx context.Context, channel int) ([]byte, error) {
			calls[channel-1].Add(1)
			return []byte{byte(channel)}, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := d.start(ctx)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		if err := d.setRefresh(1); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		assertCalls := func(want int32) {
			t.Helper()
			for i := range calls {
				if got := calls[i].Load(); got != want {
					t.Fatalf("camera %d: got %d captures, want %d", i+1, got, want)
				}
			}
		}
		assertCalls(2)
		time.Sleep(time.Second)
		synctest.Wait()
		assertCalls(3)
		if err := d.setRefresh(5); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(4 * time.Second)
		synctest.Wait()
		assertCalls(3)
		time.Sleep(time.Second)
		synctest.Wait()
		assertCalls(4)
		cancel()
		<-done
	})
}

func TestSlowCapturesNeverOverlapOrQueueCatchup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active, calls [4]atomic.Int32
		d := newDashboard(func(ctx context.Context, channel int) ([]byte, error) {
			if active[channel-1].Add(1) != 1 {
				t.Error("overlapping capture")
			}
			defer active[channel-1].Add(-1)
			calls[channel-1].Add(1)
			select {
			case <-time.After(3 * time.Second):
				return []byte{byte(channel)}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		if err := d.setRefresh(1); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := d.start(ctx)
		synctest.Wait()
		time.Sleep(7 * time.Second)
		synctest.Wait()
		for i := range calls {
			if calls[i].Load() != 3 {
				t.Fatalf("camera %d should start at 0, 3 and 6 seconds", i+1)
			}
		}
		cancel()
		<-done
	})
}

func TestSharedRefreshAPI(t *testing.T) {
	d := newDashboard(nil)
	for _, tc := range []struct {
		name, origin, body string
		status             int
	}{
		{"valid", "http://viewer:8080", `{"seconds":1}`, 200},
		{"too fast", "http://viewer:8080", `{"seconds":0}`, 400},
		{"out of range", "http://viewer:8080", `{"seconds":6}`, 400},
		{"fraction", "http://viewer:8080", `{"seconds":1.5}`, 400},
		{"extra JSON", "http://viewer:8080", `{"seconds":2}{}`, 400},
		{"cross origin", "http://other.example", `{"seconds":2}`, 403},
		{"no origin", "", `{"seconds":2}`, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://viewer:8080/api/refresh", strings.NewReader(tc.body))
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			d.ServeHTTP(response, req)
			if response.Code != tc.status {
				t.Fatalf("got status %d: %s", response.Code, response.Body.String())
			}
			if d.refreshSeconds.Load() != 1 {
				t.Fatal("invalid request changed the shared rate")
			}
		})
	}
	status := httptest.NewRecorder()
	d.ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if !strings.Contains(status.Body.String(), `"refreshSeconds":1`) {
		t.Fatal("shared capture rate was not published to other viewers")
	}
}

func TestSnapshotFailureKeepsLastImageAndReportsStale(t *testing.T) {
	picture := testJPEG(t)
	fail := false
	d := newDashboard(func(ctx context.Context, channel int) ([]byte, error) {
		if fail {
			return nil, errors.New("recorder returned HTTP 401")
		}
		return picture, nil
	})
	d.capture(context.Background(), 1)
	captured := d.cameras[0].CapturedAt
	fail = true
	d.capture(context.Background(), 1)
	if !d.cameras[0].CapturedAt.Equal(captured) || d.cameras[0].Error == "" {
		t.Fatal("failed capture must retain timestamp and report error")
	}
	status := httptest.NewRecorder()
	d.ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var payload struct {
		RefreshSeconds int           `json:"refreshSeconds"`
		Cameras        []cameraState `json:"cameras"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Cameras) != 4 || payload.RefreshSeconds != 5 || payload.Cameras[0].Error == "" {
		t.Fatalf("incorrect status: %s", status.Body.String())
	}
	imageResponse := httptest.NewRecorder()
	d.ServeHTTP(imageResponse, httptest.NewRequest(http.MethodGet, "/camera/1.jpg", nil))
	if imageResponse.Code != 200 || !bytes.Equal(imageResponse.Body.Bytes(), picture) ||
		imageResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("last image must remain available without caching")
	}
	fail = false
	d.capture(context.Background(), 1)
	if d.cameras[0].Error != "" {
		t.Fatal("successful capture must clear the error")
	}
}

func TestViewerRoutes(t *testing.T) {
	d := newDashboard(nil)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/", 200}, {"GET", "/camera/1.jpg", 503},
		{"GET", "/camera/0.jpg", 404}, {"GET", "/camera/5.jpg", 404},
		{"GET", "/credentials", 404}, {"POST", "/", 405},
	} {
		w := httptest.NewRecorder()
		d.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, w.Code, tc.status)
		}
	}
}
