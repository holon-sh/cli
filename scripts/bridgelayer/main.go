// Command bridgelayer writes each mcp-bridge executable it is given as an image layer, with its digests, into the directory named first.
package main

import (
	"log"
	"os"

	"github.com/holon-sh/cli/pkg/ociimage"
)

func main() {
	for _, binary := range os.Args[2:] {
		if err := ociimage.WriteBridge(os.Args[1], binary); err != nil {
			log.Fatal(err)
		}
	}
}
