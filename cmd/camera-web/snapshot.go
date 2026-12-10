package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const maxSnapshotBytes = 8 * 1024 * 1024

var errRecorderLogin = errors.New("recorder rejected login; correct credentials and restart the viewer")

type snapshotSource struct {
	client       *http.Client
	base         *url.URL
	login        credentials
	authRejected atomic.Bool
}

func newSnapshotSource(base *url.URL, login credentials) *snapshotSource {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	// The bridge gates recorder HTTP connections with three realm slots.
	transport.MaxConnsPerHost = 3
	transport.MaxIdleConnsPerHost = 3
	return &snapshotSource{
		base: base, login: login,
		client: &http.Client{
			Transport: transport, Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (s *snapshotSource) fetch(ctx context.Context, channel int) ([]byte, error) {
	if s.authRejected.Load() {
		return nil, errRecorderLogin
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u := *s.base
	u.Path = "/cgi-bin/snapshot.cgi"
	u.RawQuery = url.Values{"channel": {strconv.Itoa(channel)}}.Encode()
	auth := ""
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, errors.New("invalid recorder request")
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := s.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("recorder connection failed or timed out")
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			challenges := resp.Header.Values("WWW-Authenticate")
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			auth, err = authorization(challenges, req.URL.RequestURI(), s.login)
			if err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				s.authRejected.Store(true)
				return nil, errRecorderLogin
			}
			return nil, fmt.Errorf("recorder returned HTTP %d", resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshotBytes+1))
		resp.Body.Close()
		if err != nil {
			return nil, errors.New("snapshot download was interrupted")
		}
		if len(data) > maxSnapshotBytes {
			return nil, errors.New("snapshot exceeds 8 MiB")
		}
		return trimJPEG(data)
	}
	return nil, errRecorderLogin
}

// The recorder can pad snapshots with unrelated bytes, even additional EOI
// markers. Decode without read-ahead to identify the end of the actual image.
type exactJPEGReader struct {
	data []byte
	pos  int
}

func (r *exactJPEGReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.pos == len(r.data) {
		return 0, io.EOF
	}
	p[0] = r.data[r.pos]
	r.pos++
	return 1, nil
}

func trimJPEG(data []byte) ([]byte, error) {
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || !bytes.HasPrefix(data, []byte{0xff, 0xd8}) {
		return nil, errors.New("recorder did not return a valid JPEG snapshot")
	}
	if int64(config.Width)*int64(config.Height) > 16*1024*1024 {
		return nil, errors.New("snapshot exceeds the 16-megapixel limit")
	}
	reader := &exactJPEGReader{data: data}
	if _, err := jpeg.Decode(reader); err != nil {
		return nil, errors.New("recorder did not return a complete JPEG snapshot")
	}
	return data[:reader.pos], nil
}

func authorization(headers []string, uri string, login credentials) (string, error) {
	basic := false
	for _, header := range headers {
		scheme, fields, _ := strings.Cut(strings.TrimSpace(header), " ")
		if strings.EqualFold(scheme, "Basic") {
			basic = true
		}
		if !strings.EqualFold(scheme, "Digest") {
			continue
		}
		challenge, err := parseDigest(fields)
		if err != nil {
			return "", err
		}
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", errors.New("could not generate authentication nonce")
		}
		return digestAuthorization(challenge, uri, login, hex.EncodeToString(random[:]))
	}
	if basic {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(login.Username+":"+login.Password)), nil
	}
	return "", errors.New("recorder offered no supported HTTP authentication")
}

func parseDigest(fields string) (map[string]string, error) {
	// MIME's parameter parser handles quoted values and escapes; Digest uses
	// commas instead of semicolons between parameters.
	var params strings.Builder
	params.WriteString("digest;")
	quoted, escaped := false, false
	for _, c := range fields {
		switch {
		case escaped:
			escaped = false
		case c == '\\' && quoted:
			escaped = true
		case c == '"':
			quoted = !quoted
		case c == ',' && !quoted:
			c = ';'
		}
		params.WriteRune(c)
	}
	_, values, err := mime.ParseMediaType(params.String())
	if err != nil || values["nonce"] == "" {
		return nil, errors.New("recorder sent an invalid Digest challenge")
	}
	return values, nil
}

func digestAuthorization(ch map[string]string, uri string, login credentials, cnonce string) (string, error) {
	algorithm := ch["algorithm"]
	if algorithm == "" {
		algorithm = "MD5"
	}
	var hash func(string) string
	switch strings.ToUpper(algorithm) {
	case "MD5", "MD5-SESS":
		hash = func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) }
	case "SHA-256", "SHA-256-SESS":
		hash = func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	default:
		return "", errors.New("recorder requires an unsupported Digest algorithm")
	}
	qop := ""
	if ch["qop"] != "" {
		for _, value := range strings.Split(ch["qop"], ",") {
			if strings.EqualFold(strings.TrimSpace(value), "auth") {
				qop = "auth"
			}
		}
		if qop == "" {
			return "", errors.New("recorder requires an unsupported Digest quality of protection")
		}
	}
	ha1 := hash(login.Username + ":" + ch["realm"] + ":" + login.Password)
	session := strings.HasSuffix(strings.ToUpper(algorithm), "-SESS")
	if session {
		ha1 = hash(ha1 + ":" + ch["nonce"] + ":" + cnonce)
	}
	ha2 := hash("GET:" + uri)
	response := hash(ha1 + ":" + ch["nonce"] + ":" + ha2)
	if qop != "" {
		response = hash(ha1 + ":" + ch["nonce"] + ":00000001:" + cnonce + ":" + qop + ":" + ha2)
	}
	quote := func(s string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	value := "Digest username=" + quote(login.Username) + ", realm=" + quote(ch["realm"]) +
		", nonce=" + quote(ch["nonce"]) + ", uri=" + quote(uri) +
		", response=" + quote(response) + ", algorithm=" + algorithm
	if ch["opaque"] != "" {
		value += ", opaque=" + quote(ch["opaque"])
	}
	if qop != "" {
		value += ", qop=auth, nc=00000001"
	}
	if qop != "" || session {
		value += ", cnonce=" + quote(cnonce)
	}
	return value, nil
}
