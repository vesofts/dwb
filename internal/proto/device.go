package proto

// Device identity: dwb-host sends a stable, hashed machine id plus an Ed25519
// key that it keeps per OS user, and signs each register/resume with it. The
// relay uses the id to let only one account at a time hold a device online.
//
// This is a fair-use measure, not tamper-proof: the id comes from the client,
// so a modified client, a reset machine id or a virtual machine can change it.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	HdrDeviceID    = "X-DWB-Device"
	HdrDeviceKey   = "X-DWB-Device-Key"   // base64 Ed25519 public key
	HdrDeviceTS    = "X-DWB-Device-TS"    // unix seconds
	HdrDeviceNonce = "X-DWB-Device-Nonce" // random, single use (the relay remembers it for DeviceSkew)
	HdrDeviceSig   = "X-DWB-Device-Sig"   // base64 signature of DeviceMessage

	// DeviceSkew is how far the signed timestamp may be from the relay's clock.
	DeviceSkew = 5 * time.Minute
)

// HostEndpoint is the canonical "/v1/host/..." part of a request path, so a
// relay behind a path prefix (…/ack/dwb/v1/host/next) checks the same string
// dwb-host signed.
func HostEndpoint(path string) string {
	if i := strings.LastIndex(path, "/v1/host/"); i >= 0 {
		return path[i:]
	}
	return path
}

// DeviceIDFromRaw hashes an OS machine id, so the raw value never leaves the machine.
func DeviceIDFromRaw(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("dwb-bridge/device/v1\x00" + raw))
	return hex.EncodeToString(sum[:16])
}

// ValidDeviceID: 32 lowercase hex characters.
func ValidDeviceID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// DeviceMessage is what is signed: the device, the time, a nonce, and the
// request itself (method, endpoint, body hash), so a signature fits one request.
func DeviceMessage(id string, ts int64, nonce, method, endpoint string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte("dwb-device-v2\n" + id + "\n" + strconv.FormatInt(ts, 10) + "\n" + nonce + "\n" +
		strings.ToUpper(method) + "\n" + HostEndpoint(endpoint) + "\n" + hex.EncodeToString(sum[:]))
}

// SignDevice sets the device headers of a host request (body: its exact bytes).
func SignDevice(h http.Header, priv ed25519.PrivateKey, id, method, endpoint string, body []byte, now time.Time) {
	ts, nonce := now.Unix(), RandHex(16)
	h.Set(HdrDeviceID, id)
	h.Set(HdrDeviceKey, base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)))
	h.Set(HdrDeviceTS, strconv.FormatInt(ts, 10))
	h.Set(HdrDeviceNonce, nonce)
	h.Set(HdrDeviceSig, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, DeviceMessage(id, ts, nonce, method, endpoint, body))))
}

// DeviceProof is a verified device identity. The caller must reject a Nonce
// it has seen within DeviceSkew (replay).
type DeviceProof struct {
	ID    string
	Key   string // base64 public key
	Nonce string
	TS    time.Time
}

// ParseDevice checks the device headers without the signature: format,
// timestamp window. It is cheap, so a relay can refuse a request before
// reading its body. No headers at all (an older dwb-host) gives nil, nil.
func ParseDevice(h http.Header, now time.Time) (*DeviceProof, error) {
	id, key, tss, nonce, sig := h.Get(HdrDeviceID), h.Get(HdrDeviceKey), h.Get(HdrDeviceTS), h.Get(HdrDeviceNonce), h.Get(HdrDeviceSig)
	if id == "" && key == "" && tss == "" && nonce == "" && sig == "" {
		return nil, nil
	}
	if !ValidDeviceID(id) {
		return nil, errors.New("invalid device id")
	}
	if len(nonce) < 16 || len(nonce) > 64 {
		return nil, errors.New("invalid device nonce")
	}
	if pub, err := base64.StdEncoding.DecodeString(key); err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("invalid device key")
	}
	if s, err := base64.StdEncoding.DecodeString(sig); err != nil || len(s) != ed25519.SignatureSize {
		return nil, errors.New("invalid device signature")
	}
	ts, err := strconv.ParseInt(tss, 10, 64)
	if err != nil {
		return nil, errors.New("invalid device timestamp")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > DeviceSkew || d < -DeviceSkew {
		return nil, errors.New("device proof expired: check this computer's clock")
	}
	return &DeviceProof{ID: id, Key: key, Nonce: nonce, TS: time.Unix(ts, 0)}, nil
}

// Verify checks the signature of a parsed proof against the request.
func (p *DeviceProof) Verify(h http.Header, method, endpoint string, body []byte) error {
	pub, _ := base64.StdEncoding.DecodeString(p.Key)
	sig, _ := base64.StdEncoding.DecodeString(h.Get(HdrDeviceSig))
	if !ed25519.Verify(ed25519.PublicKey(pub), DeviceMessage(p.ID, p.TS.Unix(), p.Nonce, method, endpoint, body), sig) {
		return errors.New("invalid device signature")
	}
	return nil
}

// VerifyDevice is ParseDevice and Verify: nil, nil without headers, an error
// for partial or invalid ones.
func VerifyDevice(h http.Header, method, endpoint string, body []byte, now time.Time) (*DeviceProof, error) {
	p, err := ParseDevice(h, now)
	if p == nil || err != nil {
		return nil, err
	}
	if err := p.Verify(h, method, endpoint, body); err != nil {
		return nil, err
	}
	return p, nil
}
