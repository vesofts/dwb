package main

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// setupProxy makes every relay request go through the first reachable proxy
// of DWB_PROXIES (comma separated, e.g. "http://127.0.0.1:17890,http://192.168.22.3:7890").
// Reachability is re-checked per new connection (cached for a few seconds), so
// a proxy that dies mid-session is skipped on the next reconnect. If none is
// reachable the request goes direct. Without DWB_PROXIES the standard
// HTTP(S)_PROXY environment variables apply as usual.
func setupProxy() {
	var proxies []*url.URL
	for _, p := range strings.Split(os.Getenv("DWB_PROXIES"), ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if !strings.Contains(p, "://") {
			p = "http://" + p
		}
		if u, err := url.Parse(p); err == nil {
			proxies = append(proxies, u)
		}
	}
	if len(proxies) == 0 {
		return
	}
	var mu sync.Mutex
	type probe struct {
		ok bool
		at time.Time
	}
	cache := map[string]probe{}
	alive := func(u *url.URL) bool {
		mu.Lock()
		defer mu.Unlock()
		if p, ok := cache[u.Host]; ok && time.Since(p.at) < 5*time.Second {
			return p.ok
		}
		c, err := net.DialTimeout("tcp", u.Host, 1500*time.Millisecond)
		if err == nil {
			c.Close()
		}
		cache[u.Host] = probe{err == nil, time.Now()}
		return err == nil
	}
	http.DefaultTransport.(*http.Transport).Proxy = func(*http.Request) (*url.URL, error) {
		for _, u := range proxies {
			if alive(u) {
				return u, nil
			}
		}
		return nil, nil
	}
}
