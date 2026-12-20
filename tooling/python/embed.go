// Package python embeds the Python contract runner that pkg/tooling unpacks.
package python

import "embed"

// Files holds the contract extractor.
//
//go:embed extract.py
var Files embed.FS
