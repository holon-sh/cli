// Package selfupdate keeps the holon that install.sh installed at the newest release.
package selfupdate

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/holon-sh/cli/internal/clientutil"
)

const (
	script    = "https://holonlabs.ai/install.sh"
	releases  = "https://api.github.com/repos/holon-sh/cli/releases?per_page=1"
	downloads = "https://github.com/holon-sh/cli/releases/download"
	interval  = time.Hour
	maxBytes  = 256 << 20
)

var client = &http.Client{Timeout: 10 * time.Minute}

// Command returns holon update, which replaces the holon that install.sh installed with the newest release.
func Command(version string) *cobra.Command {
	return &cobra.Command{Use: "update", Short: "Update holon to the newest release", Long: "Update holon to the newest release.\n\nA holon that " + script + " installed also updates itself in the background, at most once an hour. One installed with npm or pip keeps the version its project pins.", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		path, err := installed()
		if err != nil {
			return err
		}
		newest, err := newestRelease(cmd.Context())
		if err != nil {
			return err
		}
		if newest == version {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "holon %s is the newest release\n", version)
			return err
		}
		if err := install(cmd.Context(), downloads, newest, path); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Updated holon %s to %s\n", version, newest)
		return err
	}}
}

// Start runs holon update in the background when install.sh installed this holon and the last check is
// over an hour old. The update takes effect from the next run.
func Start() {
	path, err := installed()
	if err != nil {
		return
	}
	checked := filepath.Join(filepath.Dir(path), "checked")
	if info, err := os.Stat(checked); err == nil && time.Since(info.ModTime()) < interval {
		return
	}
	if os.WriteFile(checked, nil, 0o644) != nil {
		return
	}
	cmd := exec.Command(path, "update")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

func installed() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return "", err
	}
	if path, err := filepath.EvalSymlinks(filepath.Join(home, ".local", "share", "holon", "holon")); err != nil || path != exe {
		return "", fmt.Errorf("%s was not installed by %s; update it the way you installed it", exe, script)
	}
	return exe, nil
}

func newestRelease(ctx context.Context) (string, error) {
	body, err := clientutil.Get(ctx, client, releases, maxBytes)
	if err != nil {
		return "", err
	}
	var list []struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return "", fmt.Errorf("%s: %w", releases, err)
	}
	if len(list) == 0 {
		return "", fmt.Errorf("%s lists no release", releases)
	}
	return strings.TrimPrefix(list[0].TagName, "v"), nil
}

func install(ctx context.Context, base, version, path string) error {
	archive := fmt.Sprintf("holon_%s_%s_%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	download, err := os.CreateTemp("", ".holon-download-")
	if err != nil {
		return err
	}
	defer os.Remove(download.Name())
	defer download.Close()

	base += "/v" + version + "/"
	sumsSize, err := clientutil.GetTo(ctx, client, base+"SHA256SUMS", download, maxBytes)
	if err != nil {
		return err
	}
	digest := sha256.New()
	archiveSize, err := clientutil.GetTo(ctx, client, base+archive, io.MultiWriter(download, digest), maxBytes)
	if err != nil {
		return err
	}
	sums := io.NewSectionReader(download, 0, sumsSize)
	matches, err := matchesChecksum(sums, fmt.Sprintf("%x  %s", digest.Sum(nil), archive))
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%s does not match its SHA256SUMS entry", archive)
	}
	gz, err := gzip.NewReader(io.NewSectionReader(download, sumsSize, archiveSize))
	if err != nil {
		return fmt.Errorf("%s: %w", archive, err)
	}
	defer gz.Close()
	files := tar.NewReader(gz)
	for {
		header, err := files.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s has no holon", archive)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", archive, err)
		}
		if header.Name == "holon" {
			return replace(path, files)
		}
	}
}

func matchesChecksum(sums io.Reader, entry string) (bool, error) {
	reader := bufio.NewReaderSize(sums, max(32<<10, len(entry)+1))
	for {
		line, err := reader.ReadSlice('\n')
		if err == nil || err == io.EOF {
			if string(bytes.TrimSuffix(line, []byte("\n"))) == entry {
				return true, nil
			}
		}
		for err == bufio.ErrBufferFull {
			_, err = reader.ReadSlice('\n')
		}
		switch err {
		case io.EOF:
			return false, nil
		case nil:
		default:
			return false, err
		}
	}
}

func replace(path string, binary io.Reader) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".holon-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = io.Copy(file, binary)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(file.Name(), 0o755)
	}
	if err == nil {
		err = os.Rename(file.Name(), path)
	}
	return err
}
