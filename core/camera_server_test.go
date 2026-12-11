package core

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"dh-fwd/internal/exitcode"
)

// Protocol regression tests use only synthetic identities and local peers.
const (
	WSSE_USERNAME      = "test-wsse-username"
	WSSE_USERKEY       = "test-wsse-userkey"
	DMSS_WSSE_USERNAME = "test-dmss-wsse-username"
	DMSS_WSSE_USERKEY  = "test-dmss-wsse-userkey"
	DEVINFO_KEY        = "0123456789abcdef0123456789abcdef"
	DEVINFO_IV         = "0123456789abcdef"
)

func TestMain(m *testing.M) {
	smartpssProfile.wsseUser, smartpssProfile.wsseUserKey = WSSE_USERNAME, WSSE_USERKEY
	dmssProfile.wsseUser, dmssProfile.wsseUserKey = DMSS_WSSE_USERNAME, DMSS_WSSE_USERKEY
	devInfoKey, devInfoIV = DEVINFO_KEY, DEVINFO_IV
	os.Exit(m.Run())
}

func TestCameraBridgePrivateProfile(t *testing.T) {
	c, err := readPrivateConfig(strings.NewReader(`{"serial":"RECORDER_TEST","username":"viewer","password":"fixture","cloud_username":"local-app","cloud_user_key":"fixture-app-key"}`))
	if err != nil {
		t.Fatal(err)
	}

	bridge := c.cameraTunnel()
	defer bridge.close()
	if bridge.dtype != 1 || bridge.profile == smartpssProfile || bridge.profile.wsseUser != c.CloudUser ||
		bridge.profile.wsseUserKey != c.CloudKey || bridge.username != c.Username || bridge.password != c.Password ||
		len(bridge.specs) != 1 || bridge.specs[0] != (PortSpec{Local: 18080, Remote: 80}) {
		t.Fatal("private config did not configure a separate authenticated recorder HTTP bridge")
	}
}

func TestPrivateCloudLoginRejected(t *testing.T) {
	peer := newDHTestPeer(t)
	base := smartpssProfile
	previousKey, previousIV := devInfoKey, devInfoIV
	smartpssProfile = localProfile(peer, base)
	t.Cleanup(func() {
		smartpssProfile = base
		devInfoKey, devInfoIV = previousKey, previousIV
	})
	peer.setRespFn(func(raw string) (string, bool) {
		return "HTTP/1.1 403 Forbidden\r\n\r\n", strings.Contains(raw, "/online/p2psrv/")
	})
	input := `{"serial":"RECORDER_TEST","username":"fixture-user","password":"fixture-password","cloud_username":"fixture-app","cloud_user_key":"fixture-app-key"}`
	var status bytes.Buffer
	err := runCameraBridge(nil, strings.NewReader(input), &status)
	if err == nil || !strings.Contains(err.Error(), "authentication rejected") || exitStatus(err) != exitcode.Auth {
		t.Fatal("expected a terminal authentication error")
	}
	for _, private := range []string{"RECORDER_TEST", "fixture-"} {
		if strings.Contains(status.String()+err.Error(), private) {
			t.Fatal("private details in bridge status")
		}
	}
	count := 0
	for _, req := range peer.requests() {
		if strings.Contains(req, "/online/p2psrv/") {
			count++
			got := headerField(t, req, "PasswordDigest")
			want := wsseDigest(headerField(t, req, "Nonce"), headerField(t, req, "Created"), "fixture-app", "fixture-app-key")
			if got != want || headerField(t, req, "Username") != "fixture-app" {
				t.Fatal("cloud request was not signed with the runtime identity")
			}
		}
		if strings.Contains(req, "/p2p-channel") {
			t.Fatal("attempted a tunnel after cloud authorization failed")
		}
	}
	if count != 1 {
		t.Fatalf("got %d cloud lookups, want exactly one", count)
	}
}

func TestCameraBridgeRejectsInvalidInputBeforeConnecting(t *testing.T) {
	const private = "private-fixture-do-not-echo"
	valid := privateConfig{Serial: "TEST", Username: "viewer", Password: private, CloudUser: "fixture-app", CloudKey: private}
	for _, mutate := range []func(*privateConfig){
		func(c *privateConfig) { c.CloudKey = "" }, func(c *privateConfig) { c.CloudUser = "" },
		func(c *privateConfig) { c.Password = "" }, func(c *privateConfig) { c.Serial += "/other" },
		func(c *privateConfig) { c.CloudUser += "\r\n" }, func(c *privateConfig) { c.DeviceIV = private },
	} {
		c := valid
		mutate(&c)
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var status bytes.Buffer
		err = runCameraBridge(nil, bytes.NewReader(raw), &status)
		if err == nil || strings.Contains(err.Error(), private) || status.Len() != 0 || exitStatus(err) != exitcode.Config {
			t.Fatal("invalid configuration must fail privately before connection")
		}
	}
	for _, raw := range []string{`{"unknown":"` + private + `"}`, `{} {}`, strings.Repeat("x", 16385)} {
		if _, err := readPrivateConfig(strings.NewReader(raw)); err == nil || strings.Contains(err.Error(), private) {
			t.Fatal("unexpected response to malformed input")
		}
	}
	if err := runCameraBridge([]string{private}, nil, nil); err == nil || strings.Contains(err.Error(), private) || exitStatus(err) != exitcode.Config {
		t.Fatal("arguments must be rejected without echoing them")
	}
}

// The supervisor decides whether to restart the bridge from its exit status.
func TestCameraBridgeExitStatus(t *testing.T) {
	const input = `{"serial":"RECORDER_TEST","username":"fixture-user","password":"fixture-password","cloud_username":"fixture-app","cloud_user_key":"fixture-app-key"}`
	for _, tc := range []struct {
		name, lookup string
		want         int
	}{
		{"cloud login forbidden", "HTTP/1.1 403 Forbidden\r\n\r\n", exitcode.Auth},
		{"cloud login unauthorized", "HTTP/1.1 401 Unauthorized\r\n\r\n", exitcode.Auth},
		{"recorder unknown to the cloud", "HTTP/1.1 404 Not Found\r\n\r\n", exitcode.NotFound},
		{"lookup without a server address", "HTTP/1.1 200 OK\r\n\r\n", exitcode.Retry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newDHTestPeer(t)
			base := smartpssProfile
			previousKey, previousIV := devInfoKey, devInfoIV
			smartpssProfile = localProfile(peer, base)
			t.Cleanup(func() {
				smartpssProfile = base
				devInfoKey, devInfoIV = previousKey, previousIV
			})
			peer.setRespFn(func(raw string) (string, bool) {
				return tc.lookup, strings.Contains(raw, "/online/p2psrv/")
			})
			var status bytes.Buffer
			err := runCameraBridge(nil, strings.NewReader(input), &status)
			if err == nil || exitStatus(err) != tc.want {
				t.Fatalf("exit status = %d (%v), want %d", exitStatus(err), err, tc.want)
			}
			for _, private := range []string{"RECORDER_TEST", "fixture-"} {
				if strings.Contains(status.String()+err.Error(), private) {
					t.Fatal("private details in bridge status")
				}
			}
		})
	}
}
