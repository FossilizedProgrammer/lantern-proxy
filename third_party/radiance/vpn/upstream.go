package vpn

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
)

const (
	// UpstreamProxyEnv names the environment variable that makes the tunnel
	// reach Lantern's servers through another proxy instead of dialing them
	// directly. It holds a proxy URL:
	//
	//	socks5://[user:pass@]host:port
	//	http://[user:pass@]host:port
	//	https://[user:pass@]host:port
	//
	// Empty means no upstream proxy, which is the default.
	UpstreamProxyEnv = "RADIANCE_UPSTREAM_PROXY"

	// UpstreamProxyTag is the tag of the outbound injected for the upstream
	// proxy. It is added after the selectable tags are collected, so it is
	// never offered as a server.
	UpstreamProxyTag = "upstream"
)

// UpstreamProxy is the proxy the tunnel dials Lantern's servers through.
type UpstreamProxy struct {
	scheme   string
	host     string
	port     uint16
	username string
	password string
}

// ParseUpstreamProxy parses a proxy URL such as socks5://127.0.0.1:1080 or
// http://user:pass@proxy.example:8080. A URL without a scheme is read as
// SOCKS5, and "socks", "socks5" and "socks5h" all mean SOCKS5.
func ParseUpstreamProxy(raw string) (*UpstreamProxy, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty proxy URL")
	}
	if !strings.Contains(raw, "://") {
		raw = "socks5://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%q is not a proxy URL: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "socks", "socks5", "socks5h":
		scheme = "socks5"
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q; use socks5, http or https", u.Scheme)
	}
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("proxy URL %q must not have a path", raw)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("proxy URL %q has no host", raw)
	}
	portText := u.Port()
	if portText == "" {
		return nil, fmt.Errorf("proxy URL %q has no port", raw)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("proxy URL %q has an invalid port", raw)
	}
	proxy := &UpstreamProxy{scheme: scheme, host: host, port: uint16(port)}
	if u.User != nil {
		proxy.username = u.User.Username()
		proxy.password, _ = u.User.Password()
	}
	return proxy, nil
}

// String renders the proxy for logs with the password masked.
func (p *UpstreamProxy) String() string {
	return p.render(true)
}

// URL renders the proxy for the environment, credentials included.
func (p *UpstreamProxy) URL() string {
	return p.render(false)
}

func (p *UpstreamProxy) render(maskPassword bool) string {
	u := url.URL{
		Scheme: p.scheme,
		Host:   net.JoinHostPort(p.host, strconv.Itoa(int(p.port))),
	}
	switch {
	case p.username == "":
	case p.password == "":
		u.User = url.User(p.username)
	case maskPassword:
		u.User = url.UserPassword(p.username, "****")
	default:
		u.User = url.UserPassword(p.username, p.password)
	}
	return u.String()
}

// outbound builds the sing-box outbound for the proxy.
func (p *UpstreamProxy) outbound() (O.Outbound, error) {
	server := O.ServerOptions{Server: p.host, ServerPort: p.port}
	switch p.scheme {
	case "socks5":
		return O.Outbound{
			Type: C.TypeSOCKS,
			Tag:  UpstreamProxyTag,
			Options: &O.SOCKSOutboundOptions{
				ServerOptions: server,
				Version:       "5",
				Username:      p.username,
				Password:      p.password,
			},
		}, nil
	case "http", "https":
		options := &O.HTTPOutboundOptions{
			ServerOptions: server,
			Username:      p.username,
			Password:      p.password,
		}
		if p.scheme == "https" {
			options.TLS = &O.OutboundTLSOptions{Enabled: true, ServerName: p.host}
		}
		return O.Outbound{Type: C.TypeHTTP, Tag: UpstreamProxyTag, Options: options}, nil
	}
	return O.Outbound{}, fmt.Errorf("unsupported proxy scheme %q", p.scheme)
}

// upstreamProxyFromEnv returns the configured upstream proxy, or nil when none
// is set.
func upstreamProxyFromEnv() (*UpstreamProxy, error) {
	raw := strings.TrimSpace(os.Getenv(UpstreamProxyEnv))
	if raw == "" {
		return nil, nil
	}
	proxy, err := ParseUpstreamProxy(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", UpstreamProxyEnv, err)
	}
	return proxy, nil
}

// withUpstreamProxy points every server outbound in opts at the upstream proxy
// from the environment and appends the proxy outbound itself. Outbounds without
// a detour dialer option (groups, direct and block) are left alone.
func withUpstreamProxy(opts *O.Options) error {
	proxy, err := upstreamProxyFromEnv()
	if err != nil || proxy == nil {
		opts.Outbounds = clearUpstreamDetour(opts.Outbounds)
		return err
	}
	outbounds, err := proxy.applyTo(opts.Outbounds)
	if err != nil {
		return err
	}
	opts.Outbounds = outbounds
	slog.Info("Routing server connections through the upstream proxy", "proxy", proxy.String())
	return nil
}

// withUpstreamOutbounds is withUpstreamProxy for a bare outbound list, as the
// offline URL tests build their box from one.
func withUpstreamOutbounds(outbounds []O.Outbound) ([]O.Outbound, error) {
	proxy, err := upstreamProxyFromEnv()
	if err != nil {
		return outbounds, err
	}
	if proxy == nil {
		return clearUpstreamDetour(outbounds), nil
	}
	return proxy.applyTo(outbounds)
}

// applyTo detours every outbound that dials a server through the proxy and
// returns the list with the proxy outbound appended. The outbounds are copied
// before their detour changes: the options come from the server list radiance
// persists, and writing through them would store "detour: upstream" in it and
// break later runs that have no upstream proxy.
func (p *UpstreamProxy) applyTo(outbounds []O.Outbound) ([]O.Outbound, error) {
	upstream, err := p.outbound()
	if err != nil {
		return nil, err
	}
	result := make([]O.Outbound, 0, len(outbounds)+1)
	result = append(result, outbounds...)
	for i := range result {
		if detourExcluded(result[i]) {
			continue
		}
		if options := copyWithDetour(result[i].Options, UpstreamProxyTag); options != nil {
			result[i].Options = options
		}
	}
	return append(result, upstream), nil
}

// clearUpstreamDetour removes a detour left behind by an earlier run that had
// an upstream proxy, so options already saved with it do not fail to build
// with "dependency[upstream] not found".
func clearUpstreamDetour(outbounds []O.Outbound) []O.Outbound {
	for i := range outbounds {
		if detourOf(outbounds[i].Options) != UpstreamProxyTag {
			continue
		}
		if options := copyWithDetour(outbounds[i].Options, ""); options != nil {
			outbounds[i].Options = options
		}
	}
	return outbounds
}

// detourExcluded reports whether an outbound must not be pointed at the
// upstream proxy. sing-box rejects a detour on the direct and block outbounds,
// and outbound groups dial nothing themselves.
func detourExcluded(outbound O.Outbound) bool {
	switch outbound.Type {
	case C.TypeDirect, C.TypeBlock, "selector", "urltest", "mutable-selector", "mutable-urltest":
		return true
	}
	return outbound.Tag == UpstreamProxyTag
}

// copyWithDetour returns a copy of the outbound options with sing-box's
// "detour" dialer option set to tag, or nil when the options carry no such
// field. The copy keeps the original struct, which the server list also holds,
// untouched.
func copyWithDetour(options any, tag string) any {
	value := reflect.ValueOf(options)
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return nil
	}
	field := value.FieldByName("Detour")
	if !field.IsValid() || field.Kind() != reflect.String || !field.CanSet() {
		return nil
	}
	copy := reflect.New(value.Type()).Elem()
	copy.Set(value)
	copy.FieldByName("Detour").SetString(tag)
	return copy.Addr().Interface()
}

// detourOf reads the "detour" dialer option, or "" when the options carry
// none.
func detourOf(options any) string {
	value := reflect.ValueOf(options)
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return ""
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return ""
	}
	field := value.FieldByName("Detour")
	if !field.IsValid() || field.Kind() != reflect.String {
		return ""
	}
	return field.String()
}
