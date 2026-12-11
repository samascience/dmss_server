package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func readCredentials(r io.Reader) (credentials, error) {
	var login credentials
	decoder := json.NewDecoder(io.LimitReader(r, 16*1024))
	if err := decoder.Decode(&login); err != nil || login.Username == "" || login.Password == "" {
		return credentials{}, errors.New("provide nonempty username and password as JSON on stdin")
	}
	for _, c := range login.Username {
		if c < 32 || c == 127 {
			return credentials{}, errors.New("username contains a control character")
		}
	}
	return login, nil
}

func parseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("upstream must be an HTTP loopback address without credentials or a path")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return nil, errors.New("upstream must use a loopback IP; forward the recorder HTTP port locally")
	}
	return u, nil
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8080", "viewer address; use 0.0.0.0:8080 for anonymous LAN viewing")
	upstream := flag.String("upstream", "http://127.0.0.1:18080", "loopback forward to the recorder HTTP port, not RTSP")
	flag.Parse()
	if len(flag.Args()) != 0 {
		return errors.New("unexpected arguments; provide recorder credentials through stdin, not arguments")
	}
	u, err := parseUpstream(*upstream)
	if err != nil {
		return err
	}
	login, err := readCredentials(os.Stdin)
	if err != nil {
		return err
	}
	source := newSnapshotSource(u, login)
	defer source.client.CloseIdleConnections()
	d := newDashboard(source.fetch)
	ln, err := net.Listen("tcp4", *listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer ln.Close()
	if host, _, _ := net.SplitHostPort(ln.Addr().String()); !net.ParseIP(host).IsLoopback() {
		log.Print("LAN viewing is enabled without a login. Do not expose this port to the internet.")
	}
	log.Printf("Four-camera viewer listening on %s; refresh every 5 seconds", ln.Addr())
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	done := d.start(ctx)
	server := &http.Server{
		Handler: d, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
	}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(ln) }()
	select {
	case <-ctx.Done():
	case err = <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
		log.Print("viewer shutdown timed out")
		server.Close()
	}
	<-done
	return err
}

func main() {
	log.SetFlags(log.Ltime)
	if err := run(); err != nil {
		log.Print(strings.TrimSpace(err.Error()))
		os.Exit(1)
	}
}
