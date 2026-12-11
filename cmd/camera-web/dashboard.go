package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const refreshInterval = 5 * time.Second

//go:embed index.html
var indexHTML []byte

type cameraState struct {
	Channel    int       `json:"channel"`
	CapturedAt time.Time `json:"capturedAt"`
	Error      string    `json:"error,omitempty"`
	image      []byte
}

type dashboard struct {
	mu             sync.RWMutex
	cameras        [4]cameraState
	fetch          func(context.Context, int) ([]byte, error)
	refreshSeconds atomic.Int32
	rateChanged    [4]chan struct{}
}

func newDashboard(fetch func(context.Context, int) ([]byte, error)) *dashboard {
	d := &dashboard{fetch: fetch}
	d.refreshSeconds.Store(int32(refreshInterval / time.Second))
	for i := range d.cameras {
		d.cameras[i] = cameraState{Channel: i + 1, Error: "Waiting for the first snapshot"}
		d.rateChanged[i] = make(chan struct{}, 1)
	}
	return d
}

func (d *dashboard) capture(ctx context.Context, channel int) {
	image, err := d.fetch(ctx, channel)
	if ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	state := &d.cameras[channel-1]
	if err != nil {
		if state.Error != err.Error() {
			log.Printf("Camera %d: %s", channel, err)
		}
		state.Error = err.Error()
		return
	}
	if state.Error != "" {
		log.Printf("Camera %d: receiving snapshots", channel)
	}
	state.image, state.CapturedAt, state.Error = image, time.Now().UTC(), ""
}

func (d *dashboard) setRefresh(seconds int) error {
	if seconds < 1 || seconds > 5 {
		return errors.New("refresh seconds must be an integer from 1 to 5")
	}
	if d.refreshSeconds.Swap(int32(seconds)) != int32(seconds) {
		for _, wake := range d.rateChanged {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
	return nil
}

func (d *dashboard) waitForCapture(ctx context.Context, channel int, started time.Time) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		delay := time.Until(started.Add(time.Duration(d.refreshSeconds.Load()) * time.Second))
		if delay <= 0 {
			return true
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-d.rateChanged[channel-1]:
			timer.Stop()
		case <-timer.C:
			return true
		}
	}
}

func (d *dashboard) start(ctx context.Context) <-chan struct{} {
	var wg sync.WaitGroup
	for channel := 1; channel <= len(d.cameras); channel++ {
		wg.Add(1)
		go func(channel int) {
			defer wg.Done()
			for {
				started := time.Now()
				d.capture(ctx, channel)
				if !d.waitForCapture(ctx, channel, started) {
					return
				}
			}
		}(channel)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	return done
}

func (d *dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	if r.URL.Path == "/api/refresh" {
		d.changeRefresh(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	case "/api/status":
		d.mu.RLock()
		states := d.cameras
		d.mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			RefreshSeconds int            `json:"refreshSeconds"`
			Cameras        [4]cameraState `json:"cameras"`
		}{int(d.refreshSeconds.Load()), states})
	default:
		if !strings.HasPrefix(r.URL.Path, "/camera/") || !strings.HasSuffix(r.URL.Path, ".jpg") {
			http.NotFound(w, r)
			return
		}
		channel, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/camera/"), ".jpg"))
		if err != nil || channel < 1 || channel > len(d.cameras) {
			http.NotFound(w, r)
			return
		}
		d.mu.RLock()
		state := d.cameras[channel-1]
		d.mu.RUnlock()
		if len(state.image) == 0 {
			http.Error(w, "Snapshot not available yet", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("X-Captured-At", state.CapturedAt.Format(time.RFC3339Nano))
		w.Write(state.image)
	}
}

func (d *dashboard) changeRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "http://"+r.Host {
		http.Error(w, "Change the rate from the viewer page", http.StatusForbidden)
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		http.Error(w, "Expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var setting struct {
		Seconds int `json:"seconds"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&setting); err != nil {
		http.Error(w, "Expected one JSON object with integer seconds", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "Expected one JSON object", http.StatusBadRequest)
		return
	}
	if err := d.setRefresh(setting.Seconds); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		RefreshSeconds int `json:"refreshSeconds"`
	}{int(d.refreshSeconds.Load())})
}
