package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func testJPEG(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := jpeg.Encode(&data, image.NewRGBA(image.Rect(0, 0, 16, 9)), nil); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestDigestAuthorizationRFC2617(t *testing.T) {
	challenge, err := parseDigest(`realm="testrealm@host.com", qop="auth,auth-int", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", opaque="5ccc069c403ebaf9f0171e9517f40e41"`)
	if err != nil {
		t.Fatal(err)
	}
	header, err := digestAuthorization(challenge, "/dir/index.html",
		credentials{"Mufasa", "Circle Of Life"}, "0a4f113b")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(header, `response="6629fae49393a05397450978507c4ef1"`) {
		t.Fatalf("RFC 2617 response mismatch: %s", header)
	}
	for _, required := range []string{`qop=auth`, `nc=00000001`, `cnonce="0a4f113b"`, `opaque="5ccc069c403ebaf9f0171e9517f40e41"`} {
		if !strings.Contains(header, required) {
			t.Fatalf("missing %s", required)
		}
	}
}

func TestSnapshotTrimsRecorderPadding(t *testing.T) {
	picture := testJPEG(t)
	// Random recorder padding can itself contain an EOI marker.
	padded := append(append([]byte{}, picture...), []byte("padding\xff\xd9more padding")...)
	got, err := trimJPEG(padded)
	if err != nil || !bytes.Equal(got, picture) {
		t.Fatalf("padded JPEG was not trimmed to the decoded image: size=%d err=%v", len(got), err)
	}
	if _, err := trimJPEG(picture[:len(picture)-2]); err == nil {
		t.Fatal("accepted an incomplete JPEG")
	}
}

func TestSnapshotAuthenticated(t *testing.T) {
	imageBytes := testJPEG(t)
	login := credentials{"fixture-user", `fixture@password:"\`}
	for _, scheme := range []string{"Digest", "Basic"} {
		t.Run(scheme, func(t *testing.T) {
			var requests atomic.Int32
			recorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/cgi-bin/snapshot.cgi" || r.URL.Query().Get("channel") != "4" {
					t.Error("wrong camera endpoint")
				}
				if r.URL.User != nil {
					t.Error("credentials entered URL")
				}
				auth := r.Header.Get("Authorization")
				if auth == "" {
					w.Header().Set("WWW-Authenticate", scheme+` realm="fixture", nonce="test-nonce", qop="auth,auth-int"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if scheme == "Basic" {
					user, pass, ok := r.BasicAuth()
					if !ok || user != login.Username || pass != login.Password {
						t.Error("incorrect Basic login")
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
				} else {
					values, err := parseDigest(strings.TrimPrefix(auth, "Digest "))
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					hash := func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) }
					ha1 := hash(login.Username + ":fixture:" + login.Password)
					ha2 := hash("GET:" + r.URL.RequestURI())
					want := hash(ha1 + ":test-nonce:00000001:" + values["cnonce"] + ":auth:" + ha2)
					if values["response"] != want || values["uri"] != r.URL.RequestURI() {
						t.Error("incorrect Digest response")
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
				}
				w.Header().Set("Content-Type", "image/jpeg")
				w.Write(imageBytes)
			}))
			defer recorder.Close()
			base, _ := url.Parse(recorder.URL)
			source := newSnapshotSource(base, login)
			defer source.client.CloseIdleConnections()
			got, err := source.fetch(context.Background(), 4)
			if err != nil || !bytes.Equal(got, imageBytes) || requests.Load() != 2 {
				t.Fatalf("authenticated capture: bytes=%d, requests=%d, err=%v", len(got), requests.Load(), err)
			}
		})
	}
}

func TestSnapshotRejectsRedirectsAndInvalidImages(t *testing.T) {
	var redirected atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
	}))
	defer trap.Close()
	for _, mode := range []string{"redirect", "html", "truncated", "unauthorized"} {
		t.Run(mode, func(t *testing.T) {
			jpegBytes := testJPEG(t)
			var requests atomic.Int32
			recorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch mode {
				case "redirect":
					http.Redirect(w, r, trap.URL, http.StatusFound)
				case "html":
					w.Write([]byte("<html>login required</html>"))
				case "truncated":
					w.Write(jpegBytes[:len(jpegBytes)-2])
				case "unauthorized":
					w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
					w.WriteHeader(http.StatusUnauthorized)
				}
			}))
			defer recorder.Close()
			base, _ := url.Parse(recorder.URL)
			source := newSnapshotSource(base, credentials{"fixture", "not-a-real-password"})
			defer source.client.CloseIdleConnections()
			if _, err := source.fetch(context.Background(), 1); err == nil {
				t.Fatalf("%s should fail", mode)
			}
			if redirected.Load() != 0 {
				t.Fatal("followed recorder redirect")
			}
			if mode == "unauthorized" {
				count := requests.Load()
				if _, err := source.fetch(context.Background(), 2); err != errRecorderLogin {
					t.Fatal("rejected login was not surfaced to the other cameras")
				}
				if requests.Load() != count {
					t.Fatal("kept retrying rejected credentials")
				}
			}
		})
	}
}

func TestUpstreamStaysLoopbackAndCredentialsStayPrivate(t *testing.T) {
	for _, input := range []string{
		"http://192.0.2.1:80", "http://localhost:80", "http://u:p@127.0.0.1:80",
		"http://127.0.0.1/path", "http://127.0.0.1?password=x", "https://127.0.0.1",
	} {
		if _, err := parseUpstream(input); err == nil {
			t.Errorf("accepted unsafe upstream %q", input)
		}
	}
	if _, err := parseUpstream("http://127.0.0.1:18080"); err != nil {
		t.Fatal(err)
	}
	login, err := readCredentials(strings.NewReader(`{"username":"fixture","password":"p@ssword"}`))
	if err != nil || login.Password != "p@ssword" {
		t.Fatal("stdin login did not preserve password")
	}
	for _, input := range []string{`{`, `{}`, `{"username":"fixture","password":""}`} {
		if _, err := readCredentials(strings.NewReader(input)); err == nil {
			t.Error("accepted missing credentials")
		}
	}
}
