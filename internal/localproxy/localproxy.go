// Package localproxy serves the fork's HTTP proxy port.
//
// radiance's novpn build exposes a single mixed SOCKS5/HTTP inbound, so the
// SOCKS port already speaks HTTP as well. The fork asks for the two proxies on
// separate ports, so this listener accepts HTTP proxy traffic on its own port
// and forwards it through the SOCKS inbound.
package localproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"time"

	xproxy "golang.org/x/net/proxy"
)

// dialTimeout bounds a single proxy dial. radiance's SOCKS inbound answers a
// CONNECT only after its outbound handshake finishes, so a server that accepts
// TCP but never completes the handshake would otherwise leave the client
// hanging for as long as it waits.
const dialTimeout = 30 * time.Second

// ServeHTTP serves an HTTP proxy on addr that forwards every request through
// the SOCKS5 proxy at socksAddr. It blocks until ctx is cancelled or the
// listener fails.
func ServeHTTP(ctx context.Context, addr, socksAddr string) error {
	dialer, err := xproxy.SOCKS5("tcp", socksAddr, nil, xproxy.Direct)
	if err != nil {
		return fmt.Errorf("create SOCKS5 dialer for %s: %w", socksAddr, err)
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return dial(ctx, dialer, network, address)
		},
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	defer transport.CloseIdleConnections()

	reverse := &httputil.ReverseProxy{
		// Proxy requests arrive in absolute form (GET http://host/path), so the
		// outbound request keeps the target from the inbound URL.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = pr.In.URL.Host
			pr.Out.Host = pr.In.URL.Host
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("HTTP proxy request failed", "url", r.URL.String(), "error", err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			slog.Debug("CONNECT request", "target", r.Host)
			handleConnect(w, r, dialer)
			return
		}
		if !r.URL.IsAbs() || r.URL.Host == "" {
			http.Error(w, "lantern-proxy: this port is an HTTP proxy; use an absolute URL or CONNECT", http.StatusBadRequest)
			return
		}
		slog.Debug("HTTP proxy request", "method", r.Method, "url", r.URL.String())
		reverse.ServeHTTP(w, r)
	})

	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	slog.Info("HTTP proxy listening", "addr", ln.Addr().String(), "via", socksAddr)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	err = server.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		return nil
	}
	return err
}

// handleConnect opens a CONNECT tunnel to r.Host through the SOCKS inbound and
// hands the raw connection back to the client.
func handleConnect(w http.ResponseWriter, r *http.Request, dialer xproxy.Dialer) {
	target := r.Host
	if target == "" {
		http.Error(w, "missing CONNECT target", http.StatusBadRequest)
		return
	}
	upstream, err := dial(r.Context(), dialer, "tcp", target)
	if err != nil {
		slog.Warn("CONNECT dial failed", "target", target, "error", err)
		http.Error(w, "cannot reach "+target, http.StatusBadGateway)
		return
	}
	slog.Debug("CONNECT established", "target", target)

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "connection cannot be hijacked", http.StatusInternalServerError)
		return
	}
	client, rw, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		slog.Warn("CONNECT hijack failed", "target", target, "error", err)
		return
	}
	if _, err := io.WriteString(rw, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	relay(client, upstream, rw.Reader)
}

// relay copies bytes in both directions until either side is done, then closes
// both connections so the other copy unblocks.
func relay(client, upstream net.Conn, clientReader io.Reader) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, clientReader)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	<-done
	client.Close()
	upstream.Close()
	<-done
}

// dial dials through dialer, honouring ctx even when the dialer is not
// context-aware. Dials without a deadline get dialTimeout.
func dial(ctx context.Context, dialer xproxy.Dialer, network, address string) (net.Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dialTimeout)
		defer cancel()
	}
	if contextDialer, ok := dialer.(xproxy.ContextDialer); ok {
		return contextDialer.DialContext(ctx, network, address)
	}
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result, 1)
	go func() {
		conn, err := dialer.Dial(network, address)
		results <- result{conn: conn, err: err}
	}()
	select {
	case res := <-results:
		return res.conn, res.err
	case <-ctx.Done():
		go func() {
			if res := <-results; res.conn != nil {
				res.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
}
