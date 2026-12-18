package installation

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/protocol"
)

var errNoInstallation = errors.New("no Holon installation selected; run holon login <team>.holon.tools")

type clientConfig struct {
	Origin string `json:"origin"`
}

func clientConfigDir(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate Holon configuration: %w", err)
	}
	return filepath.Join(dir, "holon"), nil
}

// canonicalOrigin reads an installation origin, where the scheme defaults to
// https and one trailing slash is ignored.
func canonicalOrigin(raw string) (string, error) {
	origin := strings.TrimSuffix(raw, "/")
	if !strings.Contains(origin, "://") {
		origin = protocol.HTTPSPrefix + origin
	}
	canonical, err := protocol.CanonicalOrigin(origin)
	if err != nil {
		return "", fmt.Errorf("origin %q is invalid: expected HOST[:PORT] or https://HOST[:PORT]", raw)
	}
	return canonical, nil
}

func resolveOrigin(auth ClientConfig, dir string, env []string) (string, error) {
	origin := cmp.Or(auth.Origin, commandenv.Value(env, "HOLON_ORIGIN"))
	if origin == "" {
		manifest, err := resolveManifestFile(auth.file)
		if err != nil {
			return "", err
		}
		if manifest.Origin != "" {
			for _, credential := range []string{"HOLON_CLIENT_SECRET", "HOLON_ID_TOKEN"} {
				if commandenv.Value(env, credential) != "" {
					return "", errors.New(credential + " goes only to the installation HOLON_ORIGIN or --origin names, not to the origin in holon.yaml; set HOLON_ORIGIN")
				}
			}
		}
		origin = manifest.Origin
	}
	if origin != "" {
		return canonicalOrigin(origin)
	}
	path := filepath.Join(dir, "config.json")
	data, err := readPrivateFile(path)
	if errors.Is(err, errNotAuthenticated) {
		return "", errNoInstallation
	}
	if err != nil {
		return "", fmt.Errorf("read Holon configuration %s: %w", path, err)
	}
	var config clientConfig
	if err := protocol.DecodeJSONNonNull(data, &config); err != nil {
		return "", fmt.Errorf("read Holon configuration %s: %w", path, err)
	}
	if config.Origin == "" {
		return "", errNoInstallation
	}
	return canonicalOrigin(config.Origin)
}

func saveOrigin(config ClientConfig, origin string) error {
	dir, err := clientConfigDir(config.ConfigDir)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "config.json")
	data, _ := json.Marshal(clientConfig{Origin: origin})
	if err := writePrivateFile(path, data); err != nil {
		return fmt.Errorf("save Holon configuration %s: %w", path, err)
	}
	return nil
}
