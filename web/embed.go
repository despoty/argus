// Package web embeds the dashboard frontend (no external CDN: everything is served by argus-server).
package web

import "embed"

//go:embed index.html app.js style.css vendor
var FS embed.FS
