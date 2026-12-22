// Package web holds the portal SPA, embedded into the gateway binary.
package web

import "embed"

// FS serves /platform: the SPA shell, its script and styles, the client guide
// and the icon.
//
//go:embed index.html app.js style.css docs.md icon.svg
var FS embed.FS
