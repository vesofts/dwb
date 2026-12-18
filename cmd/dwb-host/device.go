package main

// Device identity sent with register and resume (see internal/proto/device.go):
// the id is the hashed OS machine id, the same for every OS user of the
// machine, so the relay can keep one account per computer. The Ed25519 key in
// ~/.dwb-host/device.key is per OS user and binds saved sessions to it.
//
// Not tamper-proof: a modified client, a reset machine id or a VM changes the id.

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

// machineIDSource is replaced in tests.
var machineIDSource = rawMachineID

// rawMachineID reads the OS machine id, readable by every user: IOPlatformUUID
// on macOS, /etc/machine-id on Linux, MachineGuid on Windows.
func rawMachineID() string {
	switch runtime.GOOS {
	case "darwin":
		out, _ := exec.Command("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
		return parseIoregUUID(string(out))
	case "windows":
		out, _ := exec.Command("reg", "query", `HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid").Output()
		return parseRegMachineGuid(string(out))
	default:
		for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
			if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
				id := strings.TrimSpace(string(b))
				// containers often share their image's machine-id: tell them apart
				if inContainer() {
					hn, _ := os.Hostname()
					id += "/" + hn
				}
				return id
			}
		}
		return ""
	}
}

func inContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

var ioregUUID = regexp.MustCompile(`"IOPlatformUUID"\s*=\s*"([^"]+)"`)

func parseIoregUUID(out string) string {
	if m := ioregUUID.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

func parseRegMachineGuid(out string) string {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "MachineGuid" {
			return f[2]
		}
	}
	return ""
}

func deviceHome() string { return filepath.Dir(sessionDir()) } // ~/.dwb-host

// loadDeviceIdentity returns the device id and this OS user's device key,
// creating the key (and, without an OS machine id, a random id) on first use.
func loadDeviceIdentity() (string, ed25519.PrivateKey, error) {
	dir := deviceHome()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	raw := machineIDSource()
	if raw == "" { // falls back to an id of this OS user only
		v, err := readOrCreate(filepath.Join(dir, "device-id"), func() string { return proto.RandHex(16) })
		if err != nil {
			return "", nil, err
		}
		raw = "fallback:" + v
	}
	seed, err := readOrCreate(filepath.Join(dir, "device.key"), func() string { return proto.RandHex(ed25519.SeedSize) })
	if err != nil {
		return "", nil, err
	}
	b, err := hex.DecodeString(seed)
	if err != nil || len(b) != ed25519.SeedSize {
		return "", nil, errors.New("corrupt " + filepath.Join(dir, "device.key") + "; delete it (your saved sessions will start anew)")
	}
	return proto.DeviceIDFromRaw(raw), ed25519.NewKeyFromSeed(b), nil
}

// readOrCreate reads a one-line private file, creating it with gen() if missing.
func readOrCreate(path string, gen func() string) (string, error) {
	if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b)), nil
	}
	v := gen()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) { // another dwb-host just created it
		time.Sleep(50 * time.Millisecond)
		b, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(b)) == "" {
			return "", errors.New("unreadable " + path)
		}
		return strings.TrimSpace(string(b)), nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(v + "\n"); err != nil {
		return "", err
	}
	return v, nil
}

var (
	devMu  sync.Mutex
	devID  string
	devKey ed25519.PrivateKey
)

// signDevice adds the device proof to a request to the relay's host API;
// body must be exactly the request body (nil for none). Each proof is bound
// to the method, endpoint and body and carries a fresh nonce. Without one the
// relay treats this dwb-host like an older version and refuses it for
// sessions bound to a device. The identity is loaded once per process.
func signDevice(req *http.Request, body []byte) error {
	devMu.Lock()
	if devKey == nil {
		id, key, err := loadDeviceIdentity()
		if err != nil {
			devMu.Unlock()
			return err
		}
		devID, devKey = id, key
	}
	id, key := devID, devKey
	devMu.Unlock()
	proto.SignDevice(req.Header, key, id, req.Method, req.URL.Path, body, time.Now())
	return nil
}

const (
	resumeOK      = "ok"
	resumeExpired = "expired" // the relay no longer has it: start a new one
	resumeKeep    = "keep"    // refused for now: keep the saved session, exit
)

// resumeAction maps the relay's answer to a resume. Only an unknown session
// (404, or 401/410) gives the saved session up.
func resumeAction(status int) string {
	switch {
	case status == http.StatusOK:
		return resumeOK
	case status == http.StatusNotFound || status == http.StatusUnauthorized || status == http.StatusGone:
		return resumeExpired
	default:
		return resumeKeep
	}
}

// Repair permissive modes left by older versions before loading credentials.
func secureHostState() error {
	root := deviceHome()
	if !filepath.IsAbs(root) {
		return errors.New("absolute home directory required")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if path != root && filepath.Dir(path) == root {
			switch d.Name() {
			case "key", "device-id", "device.key", "session.json", "logs", "app", "sessions":
			default:
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		mode := os.FileMode(0o600)
		if d.IsDir() {
			mode = 0o700
		} else if !d.Type().IsRegular() {
			if path == root || d.Type()&os.ModeSymlink != 0 {
				return os.ErrPermission
			}
			return nil
		}
		info, err := d.Info()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode().Perm() != mode {
			if err := os.Chmod(path, mode); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	})
}

// Resolve even the parents of new files. Fail closed on dangling links.
func resolvedPath(p string) (string, error) {
	for {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			return real, nil
		}
		if _, e := os.Lstat(p); !os.IsNotExist(e) || filepath.Dir(p) == p {
			return "", err
		}
		p = filepath.Dir(p)
	}
}

// Host state is never an agent file, even through a workspace alias.
func privatePath(p string) bool {
	root := deviceHome()
	if withinRoot(strings.ToLower(root), strings.ToLower(filepath.Clean(p))) {
		return true
	}
	real, err := resolvedPath(p)
	if err != nil {
		return true
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return !os.IsNotExist(err)
	}
	if withinRoot(strings.ToLower(canonical), strings.ToLower(real)) {
		return true
	}
	st, err := os.Stat(real)
	if err != nil {
		return true
	}
	if !st.Mode().IsRegular() || !mayHaveAliases(st) {
		return false
	}
	// Check every state file, including other sessions and future credentials.
	// WalkDir does not follow symlinks; fail closed if identity cannot be checked.
	err = filepath.WalkDir(canonical, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if os.SameFile(st, info) {
			return os.ErrPermission
		}
		return nil
	})
	return err != nil
}
