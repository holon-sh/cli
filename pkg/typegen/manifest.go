package typegen

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/holon-sh/typ"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/mod/modfile"
)

// manifestIdentity is the name and version that the manifest of the project's first target with one
// names it by: package.json for Node slots, pyproject.toml's [project] table for Python and go.mod's
// module path, which has no version, for Go. It is zero when no manifest names the project.
func manifestIdentity(dir string, targets []string) (typ.Identity, error) {
	for _, target := range targets {
		file := filepath.Join(dir, Manifests[target])
		data, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var identity typ.Identity
		if err == nil {
			switch target {
			case TargetPy:
				var manifest struct{ Project typ.Identity }
				err = toml.Unmarshal(data, &manifest)
				identity = manifest.Project
			case TargetGo:
				identity.Name = modfile.ModulePath(data)
			default:
				var manifest PackageJSON
				err = json.Unmarshal(data, &manifest)
				identity = typ.Identity{Name: manifest.Name, Version: manifest.Version}
			}
		}
		if err != nil {
			return typ.Identity{}, fmt.Errorf("%s: %w", file, err)
		}
		if identity.Name != "" {
			identity.Version = cmp.Or(identity.Version, unversioned)
			return identity, nil
		}
	}
	return typ.Identity{}, nil
}
