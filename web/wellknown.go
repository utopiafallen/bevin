package web

import "embed"

// WellKnownFS holds the Digital Asset Links file for the Bubblewrap-built
// TWA (com.utopiafallen.bevin). The `//go:embed static` pattern skips
// dot-directories, so .well-known needs this explicit embed; the server
// registers it at /.well-known/assetlinks.json.
//go:embed static/.well-known/assetlinks.json
var WellKnownFS embed.FS
