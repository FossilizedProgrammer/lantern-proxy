// Command lantern-proxy is this fork's command-line client.
//
// It runs the same Lantern engine as the official app
// (github.com/getlantern/radiance/backend) but never creates a VPN/TUN device:
// the binary is built with the "novpn" tag, which makes radiance replace its
// TUN inbound with a local mixed SOCKS5/HTTP inbound. This command binds that
// inbound to the SOCKS port, connects the tunnel through Lantern's servers,
// and serves a separate HTTP proxy port that forwards through the SOCKS
// inbound. Ports are configurable; the defaults are SOCKS 18071 and HTTP 18070.
//
// --list-servers prints the servers Lantern's config offers, and --speed-test
// probes them and prints the reachable ones fastest first; both exit without
// starting the tunnel. --upstream makes the tunnel reach Lantern's servers
// through another SOCKS5, HTTP or HTTPS proxy, and --select pins the tunnel to
// one server from that list instead of Lantern's automatic choice.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/getlantern/radiance/backend"
	"github.com/getlantern/radiance/vpn"

	"github.com/FossilizedProgrammer/lantern-proxy/internal/localproxy"
)

const (
	defaultSocksPort = 18071
	defaultHTTPPort  = 18070
	defaultListen    = "127.0.0.1"

	// socksAddressEnv is read by radiance's novpn inbound to decide where the
	// mixed SOCKS/HTTP listener binds.
	socksAddressEnv = "RADIANCE_SOCKS_ADDRESS"

	// disableStdoutLogEnv keeps the engine's console logging off when stdout
	// carries a server listing instead. Logs still go to --log-path.
	disableStdoutLogEnv = "RADIANCE_DISABLE_STDOUT_LOG"

	// reconnectDelay is how long to wait before retrying a failed connect or
	// reconnecting after the tunnel drops.
	reconnectDelay = 5 * time.Second
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "lantern-proxy: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("lantern-proxy", flag.ContinueOnError)
	listen := fs.String("listen", defaultListen, "local address for the proxy listeners")
	socks := fs.String("socks", strconv.Itoa(defaultSocksPort), "SOCKS5 port, or host:port")
	httpAddr := fs.String("http", strconv.Itoa(defaultHTTPPort), "HTTP proxy port, or host:port")
	dataPath := fs.String("data-path", defaultDataPath(), "directory for Lantern account and config data")
	logPath := fs.String("log-path", defaultLogPath(), "directory for Lantern logs")
	logLevel := fs.String("log-level", "info", "log level: trace, debug, info, warn or error")
	listServers := fs.Bool("list-servers", false, "list the available servers and exit")
	speedTest := fs.Bool("speed-test", false, "test every server, then list the reachable ones fastest first and exit")
	upstream := fs.String("upstream", "", "reach Lantern's servers through a proxy: socks5://[user:pass@]host:port or http(s)://[user:pass@]host:port")
	selectTag := fs.String("select", "", "server to connect to: its full tag or any part that only one server matches, e.g. ams (default: automatic selection)")
	showVersion := fs.Bool("version", false, "print the version and exit")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: lantern-proxy [flags]\n\n")
		fmt.Fprintf(fs.Output(), "Runs Lantern as a local SOCKS5 and HTTP proxy (no VPN).\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	// "auto" is the natural opposite of a tag and means the default choice.
	tag := strings.TrimSpace(*selectTag)
	if strings.EqualFold(tag, "auto") {
		tag = ""
	}
	// Without the tag radiance builds its TUN inbound and this command would
	// try to bring up a system VPN, which this fork must never do.
	if !builtWithNovpn {
		return errors.New("built without the novpn tag; rebuild with ./build.sh (see build.sh for the required tags)")
	}
	// Listing and testing servers never binds a port or starts the tunnel, so
	// they work while a proxy instance is running.
	listMode := *listServers || *speedTest

	var upstreamProxy *vpn.UpstreamProxy
	if strings.TrimSpace(*upstream) != "" {
		proxy, err := vpn.ParseUpstreamProxy(*upstream)
		if err != nil {
			return fmt.Errorf("invalid --upstream: %w", err)
		}
		upstreamProxy = proxy
		// radiance reads RADIANCE_UPSTREAM_PROXY when it builds the tunnel and
		// the URL tests; the standard Go HTTP clients that fetch the config and
		// reach the account API read the *_PROXY variables. Setting both keeps
		// the whole app on the proxy.
		proxyURL := proxy.URL()
		for _, key := range []string{vpn.UpstreamProxyEnv, "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			if err := os.Setenv(key, proxyURL); err != nil {
				return fmt.Errorf("set %s: %w", key, err)
			}
		}
	}

	socksAddr, err := resolveListenAddr(*listen, *socks)
	if err != nil {
		return fmt.Errorf("invalid --socks: %w", err)
	}
	httpListenAddr, err := resolveListenAddr(*listen, *httpAddr)
	if err != nil {
		return fmt.Errorf("invalid --http: %w", err)
	}
	if socksAddr == httpListenAddr {
		return fmt.Errorf("--socks and --http must use different addresses (both resolved to %s)", socksAddr)
	}
	// Fail before the engine starts rather than after it has fetched config.
	if !listMode {
		for _, addr := range []string{socksAddr, httpListenAddr} {
			if err := checkAvailable(addr); err != nil {
				return err
			}
		}
	}

	// radiance's novpn inbound reads this when the tunnel starts.
	if err := os.Setenv(socksAddressEnv, socksAddr); err != nil {
		return fmt.Errorf("set %s: %w", socksAddressEnv, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Listings print a table on stdout, so the engine's console logging goes to
	// the log file only and the usual banner is skipped.
	var restoreStdout func()
	if listMode {
		if upstreamProxy != nil {
			fmt.Fprintf(os.Stderr, "Using upstream proxy %s\n", upstreamProxy)
		}
		if err := os.Setenv(disableStdoutLogEnv, "true"); err != nil {
			return fmt.Errorf("set %s: %w", disableStdoutLogEnv, err)
		}
		// The engine also announces its log destination on stdout; keep stdout
		// for the table while it initializes.
		stdout := os.Stdout
		os.Stdout = os.Stderr
		restoreStdout = func() { os.Stdout = stdout }
	} else {
		fmt.Printf("lantern-proxy %s\n", version)
		fmt.Printf("SOCKS5 proxy: %s\n", socksAddr)
		fmt.Printf("HTTP proxy:   %s\n", httpListenAddr)
		serverLabel := tag
		if serverLabel == "" {
			serverLabel = "auto"
		}
		fmt.Printf("Server:       %s\n", serverLabel)
		if upstreamProxy != nil {
			fmt.Printf("Upstream:     %s\n", upstreamProxy)
		}
	}

	be, err := backend.NewLocalBackend(ctx, backend.Options{
		DataDir:                  *dataPath,
		LogDir:                   *logPath,
		LogLevel:                 *logLevel,
		PreserveTelemetryConsent: true,
	})
	if restoreStdout != nil {
		restoreStdout()
	}
	if err != nil {
		return fmt.Errorf("start Lantern backend: %w", err)
	}
	defer be.Close()

	// The official daemon creates an anonymous device user on first run; the
	// free Lantern servers are reachable without signing in.
	if user, err := be.UserData(); err != nil {
		slog.Warn("Could not read existing user data", "error", err)
	} else if user == nil {
		if _, err := be.NewUser(ctx); err != nil {
			slog.Warn("Could not create a new user; continuing anonymously", "error", err)
		}
	}
	be.Start()

	// Listing and testing servers never needs the tunnel, and radiance's URL
	// test refuses to run while one is up, so both modes exit before the
	// proxies and the tunnel supervisor start.
	if listMode {
		return runServers(ctx, be, *speedTest, tag)
	}

	// Validate the requested server before the supervisor starts retrying a
	// connect that could never succeed. The config fetch Start kicked off is
	// usually what has to finish first.
	if tag != "" {
		fmt.Fprintf(os.Stderr, "Looking up server %q...\n", tag)
		svrs, err := waitForServers(ctx, be)
		if err != nil {
			return err
		}
		resolved, err := resolveServerTag(svrs, tag)
		if err != nil {
			return err
		}
		tag = resolved
		fmt.Printf("Pinned server: %s\n", tag)
	}

	// Serve the HTTP port immediately so it is bound while the tunnel comes up.
	proxyErr := make(chan error, 1)
	go func() { proxyErr <- localproxy.ServeHTTP(ctx, httpListenAddr, socksAddr) }()
	go superviseTunnel(ctx, be, tag, httpListenAddr)

	select {
	case err := <-proxyErr:
		if err != nil {
			return fmt.Errorf("HTTP proxy: %w", err)
		}
		return nil
	case <-ctx.Done():
		fmt.Println("\nShutting down")
		return nil
	}
}

// superviseTunnel keeps the tunnel connected: it retries the initial connect
// until Lantern's config and servers are available, and reconnects if the
// tunnel drops. With a pinned server every reconnect goes back to it; with an
// empty tag radiance picks automatically and handles server failover itself.
func superviseTunnel(ctx context.Context, be *backend.LocalBackend, connectTag, httpAddr string) {
	target := connectTag
	if target == "" {
		target = vpn.AutoSelectTag
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if status := be.VPNStatus(); status != vpn.Disconnected {
			select {
			case <-ctx.Done():
				return
			case <-time.After(reconnectDelay):
			}
			continue
		}
		if err := be.ConnectVPN(ctx, target); err != nil {
			if ctx.Err() != nil {
				return
			}
			if !errors.Is(err, backend.ErrConnectInProgress) {
				slog.Warn("Connect attempt failed; retrying", "error", err)
			}
		} else {
			slog.Info("Tunnel connected; local proxies are ready")
			if connectTag != "" {
				// A pinned server has no failover behind it; make sure it can
				// actually carry traffic instead of letting requests hang.
				go checkPinnedServer(ctx, httpAddr, connectTag)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconnectDelay):
		}
	}
}

// resolveListenAddr turns either a bare port ("18071") or a host:port into a
// dialable listen address, filling in the default host when only a port is given.
func resolveListenAddr(host, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("empty address")
	}
	if port, err := strconv.Atoi(value); err == nil {
		return joinPort(host, port)
	}
	valueHost, valuePort, err := net.SplitHostPort(value)
	if err != nil {
		return "", fmt.Errorf("%q is not a port or host:port: %w", value, err)
	}
	port, err := strconv.Atoi(valuePort)
	if err != nil {
		return "", fmt.Errorf("%q has a non-numeric port", value)
	}
	if valueHost == "" {
		valueHost = host
	}
	return joinPort(valueHost, port)
}

func joinPort(host string, port int) (string, error) {
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("port %d is outside 1-65535", port)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// checkAvailable reports whether addr can be bound right now.
func checkAvailable(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w", addr, err)
	}
	return ln.Close()
}

func defaultDataPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "lantern-proxy-data"
	}
	return filepath.Join(dir, "lantern-proxy")
}

func defaultLogPath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "lantern-proxy-logs"
	}
	return filepath.Join(dir, "lantern-proxy", "logs")
}
