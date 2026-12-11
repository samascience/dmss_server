package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

const defaultStatusURL = "http://127.0.0.1:8080/api/status"

// probeClient talks only to the local viewer: no proxy, no redirects.
var probeClient = &http.Client{
	Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       4 * time.Second,
}

// viewerStatus is the part of the viewer's /api/status that the checks use.
type viewerStatus struct {
	Cameras []struct {
		CapturedAt time.Time `json:"capturedAt"`
	} `json:"cameras"`
}

func fetchStatus(ctx context.Context, url string) (viewerStatus, error) {
	var status viewerStatus
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return status, err
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		return status, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return status, fmt.Errorf("the viewer answered %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&status); err != nil {
		return status, fmt.Errorf("the viewer status is not valid JSON: %w", err)
	}
	return status, nil
}

// viewerReady is the supervisor's startup probe: the viewer answers.
func viewerReady(url string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := fetchStatus(ctx, url)
		return err
	}
}

// checkFresh requires a snapshot from at least one camera no older than maxAge.
func checkFresh(status viewerStatus, now time.Time, maxAge time.Duration) error {
	for _, camera := range status.Cameras {
		if !camera.CapturedAt.IsZero() && now.Sub(camera.CapturedAt) <= maxAge {
			return nil
		}
	}
	return fmt.Errorf("no camera has delivered a snapshot in the last %s", maxAge)
}

// healthcheckCommand backs the image's HEALTHCHECK. It reads only the viewer's
// cached status, so it never contacts the recorder.
func healthcheckCommand(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("camera-server healthcheck", flag.ContinueOnError)
	flags.SetOutput(stderr)
	url := flags.String("url", defaultStatusURL, "viewer status endpoint")
	maxAge := flags.Duration("max-age", 90*time.Second, "oldest acceptable snapshot")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := fetchStatus(ctx, *url)
	if err == nil {
		err = checkFresh(status, time.Now(), *maxAge)
	}
	if err != nil {
		fmt.Fprintln(stderr, "unhealthy:", err)
		return 1
	}
	return 0
}

// probeAddr returns the loopback address at which a viewer listening on
// listen can be reached from inside the container.
func probeAddr(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("invalid -listen address: %w", err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("invalid -listen port %q", port)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}
