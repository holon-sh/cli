// Package python embeds the Python contract runner that pkg/tooling unpacks.
package python

import "embed"

// Files holds the contract extractor and runner.
//
//go:embed extract.py
var Files embed.FS

// Functions is the program that prints an application's functions for holon check.
//
//go:embed functions.py
var Functions string
