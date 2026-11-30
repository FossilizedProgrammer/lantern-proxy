package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// pinnedProbeURLs are small, widely reachable endpoints used to check that the
// pinned server carries real traffic. Lantern's own URL test can pass on a
// server that still stalls user connections, so the check goes out through the
// local proxies the user is about to use.
var pinnedProbeURLs = []string{
	"https://example.com",
	"https://api.ipify.org",
}

const (
	// pinnedProbeSettle lets the tunnel finish wiring the first connection
	// before the probe races it.
	pinnedProbeSettle = 2 * time.Second
	// pinnedProbeTimeout bounds each probe request.
	pinnedProbeTimeout = 8 * time.Second
)

// checkPinnedServer probes the pinned server through the local HTTP proxy (which
// forwards to the SOCKS inbound) and warns when nothing gets through. Pinning
// turns off Lantern's automatic failover, so without this a dead or flaky
// server looks like a working proxy that never answers a request.
func checkPinnedServer(ctx context.Context, httpAddr, tag string) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(pinnedProbeSettle):
	}
	proxyURL, err := url.Parse("http://" + httpAddr)
	if err != nil {
		return
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DisableKeepAlives: true,
		},
		Timeout: pinnedProbeTimeout,
	}
	var lastErr error
	for _, target := range pinnedProbeURLs {
		if ctx.Err() != nil {
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		_ = resp.Body.Close()
		return
	}
	if ctx.Err() != nil {
		return
	}
	fmt.Printf("\nWarning: the pinned server is not passing traffic (%v).\n", lastErr)
	fmt.Printf("  Server: %s\n", tag)
	fmt.Printf("Pinned mode turns off Lantern's automatic failover, so requests through the\n")
	fmt.Printf("pinned server just hang while other servers would work. Pick another server\n")
	fmt.Printf("from --speed-test (shadowsocks and vless are the reliable types), or run\n")
	fmt.Printf("without --select to let Lantern fail over automatically.\n")
}
