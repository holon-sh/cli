// Command bridgelayer writes the mcp-bridge executables in the directory named second as the image layers the CLI embeds, into the directory named first.
package main

import (
	"log"
	"os"

	"github.com/holon-sh/cli/pkg/ociimage"
)

func main() {
	if err := ociimage.WriteBridges(os.Args[1], os.DirFS(os.Args[2])); err != nil {
		log.Fatal(err)
	}
}
