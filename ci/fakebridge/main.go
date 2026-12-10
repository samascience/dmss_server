// Command fakebridge stands in for the real recorder bridge in the container
// validation. It takes the bridge's private JSON on standard input, as the real
// bridge does, and then serves a recorder-like snapshot endpoint on the
// loopback forward port, so the real supervisor and viewer can run end to end
// without a recorder or the vendor cloud. It never prints credential values.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

type config struct {
	Serial   string `json:"serial"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// snapshot returns a small JPEG and the same image followed by padding. Real
// recorders pad snapshots with arbitrary bytes after the image, including a
// stray end-of-image marker; the viewer must trim to what the decoder consumed.
func snapshot(channel int) (clean, padded []byte) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := 0; y < 36; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x*4 + channel*30), G: uint8(y*7 + channel*10), B: uint8(channel * 40), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		log.Fatal(err)
	}
	clean = append([]byte(nil), buf.Bytes()...)
	buf.Write(bytes.Repeat([]byte{0x00, 0xab, 0xff, 0xd9}, 50))
	return clean, buf.Bytes()
}

func main() {
	listen := flag.String("listen", "127.0.0.1:18080", "loopback forward address")
	flag.Parse()
	log.SetFlags(log.Ltime)
	log.SetPrefix("fakebridge: ")

	data, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<10))
	var c config
	if err != nil || json.Unmarshal(data, &c) != nil || c.Serial == "" || c.Username == "" || c.Password == "" {
		log.Print("valid serial, username and password required")
		os.Exit(78)
	}
	log.Printf("configuration accepted (%d bytes on stdin, %d arguments)", len(data), flag.NArg())

	frames := map[string][]byte{}
	for channel := 1; channel <= 4; channel++ {
		clean, padded := snapshot(channel)
		frames[strconv.Itoa(channel)] = padded
		log.Printf("serving channel=%d jpeg=%d padded=%d", channel, len(clean), len(padded))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/cgi-bin/snapshot.cgi", func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != c.Username || pass != c.Password {
			w.Header().Set("WWW-Authenticate", `Basic realm="ci recorder"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		frame, found := frames[r.URL.Query().Get("channel")]
		if !found {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(frame)
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	log.Printf("listening on %s", *listen)

	select {
	case err := <-failed:
		log.Print(err)
		os.Exit(1)
	case <-ctx.Done():
	}
	log.Print("stopping")
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdown)
}
