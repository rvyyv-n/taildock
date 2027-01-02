// Package ui contains the self-contained dashboard served by the local API.
package ui

import "embed"

//go:embed index.html dashboard.css dashboard.js logo.svg
var Assets embed.FS
