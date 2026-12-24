package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const maxHostBytes = 128 << 20

func (h *host) updatesEnabled() bool {
	u, err := url.Parse(h.relay)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	release := dateVersion.MatchString(version) || randomVersion.MatchString(version) || semanticParts(version) != nil
	return release && platformName() != "" && os.Getenv("DWB_NO_UPDATE") == ""
}

// Only the session's HTTPS relay supplies code. Its digest checks transfer
// integrity; it does not authenticate the publisher independently.
func releaseGet(ctx context.Context, client *http.Client, endpoint string, limit int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		resp.Body.Close()
		return nil, fmt.Errorf("invalid update response: %s, length %d", resp.Status, resp.ContentLength)
	}
	return resp.Body, nil
}

func (h *host) syncRelease(want string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return h.updateFromRelay(exe, want, http.DefaultTransport)
}

// Serialize checks and atomic replacement across all processes using this
// executable. A long-running daemon can be older than the installed file.
func (h *host) updateFromRelay(exe, want string, transport http.RoundTripper) (string, error) {
	if !h.updatesEnabled() {
		return "", errors.New("host updates require an enabled HTTPS relay")
	}
	if !h.updateMu.TryLock() {
		return "", errors.New("host update in progress")
	}
	defer h.updateMu.Unlock()
	st, err := os.Stat(filepath.Dir(exe))
	if err != nil || st.Mode().Perm()&0022 != 0 {
		return "", errors.New("unsafe host installation directory")
	}
	lock, err := os.OpenFile(exe+".update.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if busy, err := tryLockFile(lock); busy || err != nil {
		return "", errors.New("host update locked")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	const limit = 64 << 10
	body, err := releaseGet(ctx, client, h.relay+"/v1/host/release", limit)
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	body.Close()
	if err != nil {
		return "", err
	}
	var info struct {
		Version string            `json:"version"`
		SHA256  map[string]string `json:"sha256"`
	}
	if len(raw) > limit || json.Unmarshal(raw, &info) != nil || info.Version == "" || len(info.Version) > 128 || (want != "" && want != info.Version) {
		return "", errors.New("unexpected relay version")
	}
	latest := info.Version
	if latest == version && want == "" {
		return "", nil
	}
	if latest != version && !needsUpdate(version, latest) {
		return "", errors.New("refusing older or unknown version")
	}
	name := "dwb-host-" + platformName()
	digest := info.SHA256[name]
	if b, err := hex.DecodeString(digest); err != nil || len(b) != sha256.Size {
		return "", errors.New("missing platform checksum")
	}
	disk, err := probeVersion(exe)
	if err != nil {
		return "", err
	}
	if disk == latest {
		h.failedVersion = ""
		f, err := os.Open(exe)
		if err != nil {
			return "", err
		}
		defer f.Close()
		sum := sha256.New()
		n, err := io.Copy(sum, io.LimitReader(f, maxHostBytes+1))
		if err != nil || n > maxHostBytes || hex.EncodeToString(sum.Sum(nil)) != digest {
			return "", errors.New("installed host checksum mismatch")
		}
		return latest, nil
	}
	if latest == version || !needsUpdate(disk, latest) || (want != "" && !h.daemon) {
		return "", errors.New("installed version is newer or not prepared")
	}
	if h.failedVersion == latest && time.Now().Before(h.retryAfter) {
		return "", errors.New("host update in backoff")
	}
	body, err = releaseGet(ctx, client, h.relay+"/dl/"+name, maxHostBytes)
	if err == nil {
		defer body.Close()
		err = installUpdate(exe, body, digest, latest, probeVersion)
	}
	if err != nil {
		h.failedVersion = latest
		h.retryAfter = time.Now().Add(10 * time.Minute)
		return "", err
	}
	h.failedVersion = ""
	return latest, nil
}

func (h *host) watchRelease() {
	for {
		delay := time.Minute
		if h.daemon || h.updateRefusal() == "" {
			target, err := h.syncRelease("")
			if err != nil {
				dbg("host update deferred: %v", err)
			} else {
				delay = 5 * time.Minute
				if target == "" {
					h.updateTarget.Store(nil)
				} else if old := h.updateTarget.Swap(&target); old == nil || *old != target {
					// A managed session normally exits before this timer fires. If the
					// daemon is missing or the restart was refused, report the real state.
					wait := time.Duration(0)
					if !h.daemon && h.ui.headless {
						wait = 2 * time.Minute
					}
					time.AfterFunc(wait, func() {
						if pending := h.updateTarget.Load(); pending != nil && *pending == target {
							fmt.Fprintf(os.Stderr, "[dwb-host] %s installed; running process still %s. Restart when idle to activate.\n", target, version)
						}
					})
				}
			}
		}
		time.Sleep(delay)
	}
}

func (h *host) readyToRestart(want string) bool {
	if !h.updatesEnabled() || h.daemon || !h.ui.headless || h.runLock == nil || h.ending.Load() || !needsUpdate(version, want) || h.updateRefusal() != "" {
		return false
	}
	ss, ok := readSaved()
	if !ok || ss.Code == "" || ss.Code != h.code || ss.HostToken != h.token || ss.Relay != h.relay {
		return false
	}
	got, err := h.syncRelease(want)
	return err == nil && got == want
}

func (h *host) advertiseUpdate(req *http.Request) {
	if !h.updatesEnabled() {
		return
	}
	if h.daemon {
		req.Header.Set("X-DWB-Auto-Capable", "1")
		return
	}
	if target := h.updateTarget.Load(); target != nil && h.ui.headless && h.runLock != nil && !h.ending.Load() && h.updateRefusal() == "" {
		req.Header.Set("X-DWB-Auto-Update", *target)
	}
}
