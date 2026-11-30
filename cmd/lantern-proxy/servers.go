package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/getlantern/radiance/backend"
	"github.com/getlantern/radiance/events"
	"github.com/getlantern/radiance/servers"
	"github.com/getlantern/radiance/vpn"
)

const (
	// serverLoadTimeout bounds how long a listing waits for the backend to
	// fetch its config and populate the server list.
	serverLoadTimeout = 60 * time.Second
	// urlTestEventGrace is how long to wait for the URL-test event after our
	// own probe run returns. The event is delivered asynchronously; no event
	// means every server failed.
	urlTestEventGrace = 10 * time.Second
	// urlTestAdoptedTimeout is how long to wait for a test the backend already
	// had running (it pre-warms these tests right after a config update).
	urlTestAdoptedTimeout = 45 * time.Second
)

// runServers prints the servers Lantern's config offers. With probe it also
// tests every server and sorts the reachable ones by latency. selectTag, when
// set, is the server the user asked to pin, so it is validated and marked.
func runServers(ctx context.Context, be *backend.LocalBackend, probe bool, selectTag string) error {
	svrs, err := waitForServers(ctx, be)
	if err != nil {
		return err
	}
	selected := ""
	if selectTag != "" {
		resolved, err := resolveServerTag(svrs, selectTag)
		if err != nil {
			return err
		}
		selected = resolved
	} else if srv, ok, err := be.SelectedServer(); err == nil && ok && srv != nil {
		selected = srv.Tag
	}
	if !probe {
		printServerList(svrs, selected)
	} else {
		results, err := probeServers(ctx, be)
		if err != nil {
			return err
		}
		printSpeedTest(svrs, selected, results)
	}
	if selectTag != "" {
		fmt.Printf("\nPinned server: %s\n", selected)
	}
	return nil
}

// resolveServerTag turns what the user typed into a server tag. A full tag
// works, and so does any part of one that only a single server matches, since
// the real tags are long hashes ("ams", "vless", "shadowsocks-out-...-lon").
func resolveServerTag(svrs []*servers.Server, query string) (string, error) {
	var matches []string
	for _, srv := range svrs {
		if srv.Tag == query {
			return srv.Tag, nil
		}
		if strings.Contains(strings.ToLower(srv.Tag), strings.ToLower(query)) {
			matches = append(matches, srv.Tag)
		}
	}
	switch len(matches) {
	case 0:
		return "", unknownServerError(query, svrs)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("%q matches %d servers; use a longer part of the tag: %s", query, len(matches), strings.Join(matches, ", "))
	}
}

// unknownServerError names the requested tag and lists the ones that exist, so
// a typo does not leave the user guessing.
func unknownServerError(tag string, svrs []*servers.Server) error {
	tags := make([]string, 0, len(svrs))
	for _, srv := range sortServers(svrs) {
		tags = append(tags, srv.Tag)
	}
	return fmt.Errorf("no server with tag %q; available: %s", tag, strings.Join(tags, ", "))
}

// waitForServers waits until the backend has servers, which arrive from the
// config fetch Start kicks off (or from servers.json on an existing data path).
func waitForServers(ctx context.Context, be *backend.LocalBackend) ([]*servers.Server, error) {
	deadline := time.Now().Add(serverLoadTimeout)
	for {
		if svrs := be.AllServers(); len(svrs) > 0 {
			return svrs, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no servers available after %s; check the connection and --data-path", serverLoadTimeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// probeServers runs Lantern's offline URL test over every server and returns
// the latency in milliseconds for the ones that answered. The backend reports
// results through the URL-test event, so subscribe before starting the test.
func probeServers(ctx context.Context, be *backend.LocalBackend) (map[string]uint16, error) {
	results := make(chan map[string]uint16, 1)
	isOffline := func(evt vpn.URLTestCompleteEvent) bool {
		return evt.Source == vpn.URLTestSourceOffline
	}
	sub := events.SubscribeUntil(func(evt vpn.URLTestCompleteEvent) {
		if !isOffline(evt) {
			return
		}
		select {
		case results <- evt.Results:
		default:
		}
	}, isOffline)
	defer events.Unsubscribe(sub)

	fmt.Fprintln(os.Stderr, "Testing servers (this can take up to 45s)...")
	grace := urlTestEventGrace
	if err := be.RunOfflineURLTests(); err != nil {
		if errors.Is(err, vpn.ErrTunnelAlreadyConnected) {
			return nil, errors.New("the tunnel is connected; stop it before testing servers")
		}
		if !strings.Contains(err.Error(), "already running") {
			return nil, fmt.Errorf("test servers: %w", err)
		}
		// The backend started its own probe run when the config arrived; adopt
		// it and wait for its results instead of failing.
		grace = urlTestAdoptedTimeout
	}
	select {
	case r := <-results:
		return r, nil
	case <-time.After(grace):
		// No results event: every probe failed.
		return map[string]uint16{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// printServerList writes the servers as a table, marking the saved selection.
func printServerList(svrs []*servers.Server, selected string) {
	sorted := sortServers(svrs)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "#\tTAG\tTYPE\tLOCATION\n")
	for i, srv := range sorted {
		fmt.Fprintf(w, "%s%d\t%s\t%s\t%s\n", selectedMark(srv.Tag, selected), i+1, srv.Tag, srv.Type, serverLocation(srv))
	}
	_ = w.Flush()
	fmt.Printf("\n%d servers\n", len(sorted))
}

// printSpeedTest writes the reachable servers fastest first, then the ones
// that did not answer.
func printSpeedTest(svrs []*servers.Server, selected string, results map[string]uint16) {
	var reachable, unreachable []*servers.Server
	for _, srv := range svrs {
		if _, ok := results[srv.Tag]; ok {
			reachable = append(reachable, srv)
		} else {
			unreachable = append(unreachable, srv)
		}
	}
	sort.Slice(reachable, func(i, j int) bool {
		a, b := results[reachable[i].Tag], results[reachable[j].Tag]
		if a != b {
			return a < b
		}
		return reachable[i].Tag < reachable[j].Tag
	})
	unreachable = sortServers(unreachable)

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "REACHABLE (%d of %d), fastest first\n", len(reachable), len(svrs))
	fmt.Fprintf(w, "#\tLATENCY\tTAG\tTYPE\tLOCATION\n")
	for i, srv := range reachable {
		fmt.Fprintf(w, "%s%d\t%d ms\t%s\t%s\t%s\n", selectedMark(srv.Tag, selected), i+1, results[srv.Tag], srv.Tag, srv.Type, serverLocation(srv))
	}
	if len(unreachable) > 0 {
		fmt.Fprintf(w, "\nUNREACHABLE (%d)\n", len(unreachable))
		fmt.Fprintf(w, "#\tTAG\tTYPE\tLOCATION\n")
		for i, srv := range unreachable {
			fmt.Fprintf(w, "%s%d\t%s\t%s\t%s\n", selectedMark(srv.Tag, selected), i+1, srv.Tag, srv.Type, serverLocation(srv))
		}
	}
	_ = w.Flush()
}

func sortServers(svrs []*servers.Server) []*servers.Server {
	sorted := make([]*servers.Server, len(svrs))
	copy(sorted, svrs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Tag < sorted[j].Tag })
	return sorted
}

// selectedMark prefixes the saved selection with "*" so it stands out in a
// list sorted by name or latency.
func selectedMark(tag, selected string) string {
	if selected != "" && tag == selected {
		return "* "
	}
	return "  "
}

// serverLocation renders a server's location as "City, CC".
func serverLocation(srv *servers.Server) string {
	var parts []string
	if srv.Location.City != "" {
		parts = append(parts, srv.Location.City)
	}
	if srv.Location.CountryCode != "" {
		parts = append(parts, srv.Location.CountryCode)
	}
	if len(parts) == 0 {
		if srv.Location.Country != "" {
			return srv.Location.Country
		}
		return "-"
	}
	return strings.Join(parts, ", ")
}
