package mcp

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"amai-agent/internal/app/home"
)

// AmaiName is the name of Amai's server as backends see it.
const AmaiName = "amai"

// AmaiTools are for the user's personal memory. They only read and are safe to
// approve without asking.
var AmaiTools = []string{"search_memory", "get_timeline", "get_memory", "get_evidence", "search_observations", "get_observation"}

// AmaiDeviceTools are for seeing and using the user's devices. Amai offers them
// to clients that were given access to a device, checks every call, and asks the
// user where they want to be asked. We do not ask a second time. On a device
// where the user wants the agent to have the permissions it has on its own
// computer, Amai leaves the decision to us instead, see link.decided.
var AmaiDeviceTools = []string{"list_devices", "get_current_context", "get_current_screen", "open_on_device", "run_command", "control_screen"}

// How Amai and we agree on who decides. It is in the _meta of calls and results,
// which the model neither sees nor writes.
const (
	decisionKey = "amai/decision"
	deviceKey   = "amai/device" // the name of the device that a result is about

	offered = "offered" // in a call: we can decide
	needed  = "needed"  // in a result: nothing was done, decide and call again
	given   = "given"   // in a call: it may be done, and the user was asked if they had to be
)

// amai is Amai's own MCP server: the user's personal memory and their devices.
// Amai decides what this client may see and do; nothing is copied or cached
// here, and everything else works without it.
func amai(h home.Home, cfg home.AmaiConfig) (*Upstream, error) {
	u := &Upstream{name: "Amai", decides: true, command: cfg.Command, url: cfg.URL, header: http.Header{}, wait: 3 * time.Second,
		only: slices.Concat(AmaiTools, AmaiDeviceTools)}
	if cfg.URL != "" && cfg.TokenFile != "" {
		token, err := secret(h, cfg.TokenFile)
		if err != nil {
			return nil, err
		}
		u.header.Set("Authorization", "Bearer "+token)
	}
	if cfg.URL != "" && cfg.Fingerprint != "" {
		var err error
		if u.http, err = pinned(cfg.Fingerprint); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// pinned accepts the one certificate that Amai was set up with and no other.
// Amai signs it itself, so there is nobody else who could vouch for it.
func pinned(fingerprint string) (http.RoundTripper, error) {
	want, err := hex.DecodeString(strings.ReplaceAll(fingerprint, ":", ""))
	if err != nil || len(want) != sha256.Size {
		return nil, errors.New("[amai] fingerprint: want the SHA-256 of a certificate as 64 hexadecimal digits")
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	// A machine that went to sleep does not say goodbye.
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
		if got := sha256.Sum256(s.PeerCertificates[0].Raw); !bytes.Equal(got[:], want) {
			return errors.New("this is not the Amai that was set up here: its certificate is another one")
		}
		return nil
	}}
	return t, nil
}
