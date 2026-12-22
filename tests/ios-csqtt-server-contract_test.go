// SPDX-License-Identifier: MIT

// Injected into the current iOS client's pkg/csqtt25 by ios-contract-ci.yml.
package csqtt25

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"
)

// Use the server's published literals, not copies from the client under test.
func serverContractString(t *testing.T, path, name string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(os.Getenv("CSQTT_SERVER_ROOT"), path))
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`\bconst\s+` + regexp.QuoteMeta(name) + `\s*:\s*&str\s*=\s*"([^"]+)"`)
	match := pattern.FindSubmatch(src)
	if match == nil {
		t.Fatalf("missing server constant %s in %s", name, path)
	}
	return string(match[1])
}

func TestServerCompatibilityControlPlane(t *testing.T) {
	if rev := serverContractString(t, "rust-server/main.rs", "WIRE_PROTOCOL_REVISION"); rev != "CSQTT-WIRE-3" {
		t.Fatalf("unexpected server wire revision %q", rev)
	}
	if MinWorkers != 3 || MaxWorkers != 100 {
		t.Errorf("worker range = %d..%d, want 3..100", MinWorkers, MaxWorkers)
	}
	if ReadyRequest != "READY" || ReadyOK != "READY_OK" || DisconnectedResponse != "OK:disconnected" {
		t.Errorf("unexpected control messages: %q, %q, %q", ReadyRequest, ReadyOK, DisconnectedResponse)
	}
	if got := ConfigRequest("46000", "wire-password", 7, "wire-salt", 1, 27); got != "GETCONF:46000|wire-password|7|wire-salt|1|27" {
		t.Errorf("GETCONF = %q", got)
	}
	if got := DisconnectRequest("wire-password", "wire-salt"); got != "DISCONNECT:wire-password|wire-salt" {
		t.Errorf("DISCONNECT = %q", got)
	}
	if got := WorkersRequest("wire-password", 100); got != "GETWORKERS:wire-password|100" {
		t.Errorf("GETWORKERS = %q", got)
	}
	agreed, limit, ok := ParseWorkers([]byte("TUNWORKERS:27:100"))
	if !ok || agreed != 27 || limit != 100 {
		t.Errorf("TUNWORKERS: agreed=%d limit=%d ok=%v", agreed, limit, ok)
	}

	reply := []byte("TUNCONF:10.66.67.2:1.1.1.1,8.8.8.8:46000:stream-v1:workers=27")
	cfg, err := ParseConfigResponse(reply)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TunnelIP != "10.66.67.2" || cfg.DNS != "1.1.1.1,8.8.8.8" ||
		cfg.Port != "46000" || cfg.Stream != "stream-v1" || cfg.Workers != 27 {
		t.Errorf("parsed TUNCONF = %+v", cfg)
	}
	if _, err := ParseConfigResponse([]byte("NOCONF")); !errors.Is(err, ErrNoConfig) {
		t.Errorf("NOCONF error = %v", err)
	}
	_, err = ParseConfigResponse([]byte("DENIED:expired"))
	var denied *DeniedError
	if !errors.As(err, &denied) || denied.Reason != "expired" {
		t.Errorf("DENIED error = %v", err)
	}

	restart := []byte("\xffCSQTT_PANEL_RESTART_V1\x00\x91\x7d\x03\xa8")
	if !IsPanelRestart(restart) {
		t.Error("panel restart notice was rejected")
	}
	for _, msg := range [][]byte{
		reply, restart, []byte("READY_OK"), []byte("NOCONF"), []byte("DENIED:expired"),
		[]byte("OK:disconnected"), []byte("TUNWORKERS:27:100"), []byte("\xffCSQTT_PATH_ECHO_V1"),
	} {
		if !IsControl(msg) {
			t.Errorf("not classified as control: %q", msg)
		}
	}
}

func TestServerCompatibilityStreamCommands(t *testing.T) {
	// Big-endian sequence 42, desired count 12, three worker IDs.
	body := []byte{0, 0, 0, 0, 0, 0, 0, 42, 0, 12, 3, 0, 1, 0, 4, 0, 12}
	for _, tc := range []struct {
		prefix string
		parse  func([]byte) (StreamCommand, bool)
	}{
		{"\xffCSQTT_STREAM_REPAIR_V1", ParseStreamRepair},
		{"\xffCSQTT_STREAM_ALIVE_V1", ParseStreamAlive},
	} {
		msg := append([]byte(tc.prefix), body...)
		cmd, ok := tc.parse(msg)
		if !ok || !IsControl(msg) || cmd.Sequence != 42 || cmd.Desired != 12 || !slices.Equal(cmd.Workers, []int{1, 4, 12}) {
			t.Errorf("%q: parsed %+v, ok=%v", tc.prefix, cmd, ok)
		}
		msg[len(tc.prefix)+9] = 101
		if _, ok := tc.parse(msg); ok {
			t.Errorf("%q accepted more than 100 workers", tc.prefix)
		}
	}
}

func TestServerCompatibilityFragments(t *testing.T) {
	// Same packet and headers as the Rust upstream contract.
	packet := make([]byte, 1500)
	for i := range packet {
		packet[i] = byte(i % 251)
	}
	want := [][]byte{
		append([]byte{0xcf, 0, 2, 0, 0x12, 0x34, 0x05, 0xdc}, packet[:1272]...),
		append([]byte{0xcf, 1, 2, 0, 0x12, 0x34, 0x05, 0xdc}, packet[1272:]...),
	}
	if got := Fragment(0x1234, packet); !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatal("client fragments differ from the server wire format")
	}
	if MaxPacket != 2048 || Fragment(1, make([]byte, 2049)) != nil {
		t.Error("unexpected maximum packet size")
	}
	r := NewReassembler()
	now := time.Unix(1, 0)
	for range 2 {
		if _, ok := r.Push(want[1], now); ok {
			t.Fatal("incomplete or duplicate fragment completed a packet")
		}
	}
	if got, ok := r.Push(want[0], now); !ok || !bytes.Equal(got, packet) {
		t.Fatal("failed to reassemble out-of-order server fragments")
	}
}

func TestServerCompatibilityWrapVector(t *testing.T) {
	vector := serverContractString(t, "shared/wire_protocol.rs", "CLIENT_GETCONF_AUDIO_FIXTURE")
	wire, err := hex.DecodeString(vector)
	if err != nil {
		t.Fatal(err)
	}
	key, err := WrapKey("wire-password")
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	plain, seq, err := c.Unwrap(wire)
	if err != nil {
		t.Fatal(err)
	}
	// The published audio vector carries a historical payload, not a live GETCONF.
	const want = "GETCONF:46000|wire-device|wire-password|7|wire-salt|1|27|CSQTT-WIRE-2"
	if seq != 0x7788 || string(plain) != want {
		t.Fatalf("audio vector: sequence=%#x payload=%q", seq, plain)
	}
}

func TestServerCompatibilityLink(t *testing.T) {
	// Reproduce encrypt_csqtt_link with the server's test payload.
	seed := serverContractString(t, "rust-server/web_panel.rs", "CSQTT_CIPHER_KEY_SEED")
	key := sha256.Sum256([]byte(seed))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("connect?v=2&host=1.2.3.4&peer=46000&password=testpass")
	mac := hmac.New(sha256.New, key[:])
	mac.Write(plain)
	iv := mac.Sum(nil)[:12]
	blob := append(iv, gcm.Seal(nil, iv, plain, nil)...)
	link, err := DecodeLink("csqtt://" + base64.RawURLEncoding.EncodeToString(blob))
	if err != nil {
		t.Fatal(err)
	}
	if link.Host != "1.2.3.4" || link.Port != 46000 || link.Password != "testpass" {
		t.Fatalf("unexpected decoded link: %+v", link)
	}
}
