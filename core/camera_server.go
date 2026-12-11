package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"dh-fwd/internal/exitcode"
)

// statusError carries the process exit status that tells a supervisor whether
// restarting the bridge can help.
type statusError struct {
	status int
	err    error
}

func (e *statusError) Error() string { return e.err.Error() }
func (e *statusError) Unwrap() error { return e.err }

func withStatus(status int, err error) error { return &statusError{status, err} }

func exitStatus(err error) int {
	var s *statusError
	if errors.As(err, &s) {
		return s.status
	}
	return exitcode.Failure
}

type privateConfig struct {
	Serial    string `json:"serial"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	CloudUser string `json:"cloud_username"`
	CloudKey  string `json:"cloud_user_key"`
	RandSalt  string `json:"randsalt,omitempty"`
	DeviceKey string `json:"device_info_key,omitempty"`
	DeviceIV  string `json:"device_info_iv,omitempty"`
}

var serialPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func readPrivateConfig(input io.Reader) (privateConfig, error) {
	const limit = 16 << 10
	var c privateConfig
	data, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || len(data) > limit {
		return c, errors.New("cannot read private configuration (limit 16 KiB)")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil || d.Decode(new(any)) != io.EOF {
		return privateConfig{}, errors.New("private configuration must be one JSON object with known fields")
	}
	if !serialPattern.MatchString(c.Serial) || c.Username == "" || c.Password == "" {
		return privateConfig{}, errors.New("valid serial, username and password required")
	}
	if c.CloudUser == "" || c.CloudKey == "" {
		return privateConfig{}, errors.New("cloud_username and cloud_user_key required; there are no built-in credentials")
	}
	// These fields appear in quoted protocol headers or XML rather than solely in digests.
	for _, field := range []string{c.CloudUser, c.Username, c.RandSalt} {
		if strings.ContainsAny(field, "\"\\<>&") || strings.ContainsFunc(field, func(r rune) bool { return r < 32 || r == 127 }) {
			return privateConfig{}, errors.New("invalid characters in a protocol identifier")
		}
	}
	if (c.DeviceKey != "" || c.DeviceIV != "") && (len(c.DeviceKey) != 32 || len(c.DeviceIV) != 16) {
		return privateConfig{}, errors.New("device_info_key and device_info_iv must be supplied together (32 and 16 bytes)")
	}
	return c, nil
}

func (c privateConfig) cameraTunnel() *Tunnel {
	profile := *smartpssProfile
	profile.wsseUser, profile.wsseUserKey = c.CloudUser, c.CloudKey
	g := specGroup{idxs: []int{0}, specs: []PortSpec{{Local: 18080, Remote: 80}}}
	return newTunnel(c.Serial, &profile, 1, c.Username, c.Password, c.RandSalt, false, false, false, 0, true, g, nil)
}

func runCameraBridge(args []string, input io.Reader, status io.Writer) error {
	if len(args) != 0 {
		return withStatus(exitcode.Config, errors.New("this bridge takes private JSON on stdin, not command-line arguments"))
	}
	config, err := readPrivateConfig(input)
	if err != nil {
		return withStatus(exitcode.Config, err)
	}
	devInfoKey, devInfoIV = config.DeviceKey, config.DeviceIV
	t := config.cameraTunnel()
	fmt.Fprintln(status, "Connecting authenticated recorder HTTP bridge on loopback")
	for {
		err := t.Run()
		switch {
		case err == nil:
			return nil
		case isAuthError(err) || strings.Contains(err.Error(), "code=401"):
			return withStatus(exitcode.Auth, errors.New("bridge authentication rejected; check private configuration before restarting"))
		case errors.Is(err, errDeviceNotFound):
			return withStatus(exitcode.NotFound, errors.New("recorder not found"))
		case !t.hasServed:
			return withStatus(exitcode.Retry, errors.New("bridge did not start; check cloud provisioning, connectivity and the local port"))
		default:
			fmt.Fprintln(status, "Bridge disconnected; retrying in 5 seconds")
			time.Sleep(5 * time.Second)
			t.reset()
		}
	}
}

func Execute() {
	if err := runCameraBridge(os.Args[1:], os.Stdin, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitStatus(err))
	}
}
