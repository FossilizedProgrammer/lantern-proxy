//go:build novpn

package main

// builtWithNovpn reports whether radiance was compiled in proxy-only mode.
// The build script always sets this tag.
const builtWithNovpn = true
