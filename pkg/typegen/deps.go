package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/mod/modfile"

	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/recipe"
)

// PackageJSON is what Holon reads of a package.json.
type PackageJSON struct {
	Name, Version, Main                                                   string
	Scripts                                                               map[string]string
	Dependencies, DevDependencies, PeerDependencies, OptionalDependencies map[string]string
}

// Launches reports whether the package starts itself, through main or a start script, so that
// Holon runs it instead of importing its server entry.
func (p PackageJSON) Launches() bool { return p.Main != "" || p.Scripts["start"] != "" }

func (p PackageJSON) Declares(pkg string) bool {
	return p.Dependencies[pkg] != "" || p.DevDependencies[pkg] != "" || p.PeerDependencies[pkg] != "" || p.OptionalDependencies[pkg] != ""
}

func ReadPackageJSON(dir string) (PackageJSON, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if errors.Is(err, os.ErrNotExist) {
		return PackageJSON{}, false, nil
	}
	var manifest PackageJSON
	if err == nil {
		err = json.Unmarshal(data, &manifest)
	}
	return manifest, err == nil, err
}

func MapClients(consumers []Consumer, options Options) error {
	o := options.defaults()
	for _, c := range consumers {
		for _, target := range c.Targets {
			if _, err := validateSlot(c.Dir, target); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
	}
	for _, c := range consumers {
		for _, target := range c.Targets {
			if _, ok := NodePackages[target]; ok {
				if err := mapClients(c.Dir, target, o); err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
			}
		}
	}
	return nil
}

// Install runs, in dir, the install of the project's recipe, and returns the commands that build it.
func Install(ctx context.Context, dir string, options Options) ([][]string, error) {
	steps, err := projectRecipe(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	o := options.defaults()
	return steps.Build, commandenv.RunEach(ctx, dir, filepath.Base(dir), steps.Install, commandenv.Environ(o.Env), o.Stderr)
}

func projectRecipe(dir string) (recipe.Recipe, error) {
	source, err := os.MkdirTemp("", "holon-install-")
	if err != nil {
		return recipe.Recipe{}, err
	}
	defer func() { _ = os.RemoveAll(source) }()
	root := filepath.Join(source, "source")
	resolved, err := filepath.EvalSymlinks(dir)
	if err == nil {
		_, err = SnapshotSource(filepath.Base(dir), resolved, root)
	}
	if err != nil {
		return recipe.Recipe{}, err
	}
	return recipe.Read(os.DirFS(root))
}

func mapClients(dir, target string, o Options) error {
	file := filepath.Join(dir, "package.json")
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	name := "#" + NodePackages[target]
	if data, err = AddPackageMember(data, "imports", name, "./"+slots[target].directory+"/"+typeScriptModule); err != nil || data == nil {
		return err
	}
	fmt.Fprintf(o.Stderr, "%s: mapped %s in package.json\n", filepath.Base(dir), name)
	return os.WriteFile(file, data, 0o644)
}

// AddPackageMember returns the package.json data with name set to value as the last member of its
// top-level object member object, which it adds last when absent, laid out as the file lays out its
// first member and leaving the rest as written; nil when object already has name.
func AddPackageMember(data []byte, object, name, value string) ([]byte, error) {
	entry, decoder := fmt.Sprintf("%q: %q", name, value), json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("package.json is not a JSON object")
	}
	open := int(decoder.InputOffset())
	newline, indent := " ", ""
	space := data[open : len(data)-len(bytes.TrimLeft(data[open:], " \t\r\n"))]
	if i := bytes.LastIndexByte(space, '\n'); i >= 0 {
		newline, indent = "\n", string(space[i+1:])
		if i > 0 && space[i-1] == '\r' {
			newline = "\r\n"
		}
	}
	member := func(start, end int, depth, text string) []byte {
		insert := "," + newline + depth + indent + text
		if end == start {
			insert = newline + depth + indent + text + newline + depth
		}
		return slices.Concat(data[:end], []byte(insert), data[end:])
	}
	skip := func() (int, error) {
		err := decoder.Decode(new(json.RawMessage))
		return int(decoder.InputOffset()), err
	}
	end := open
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		if key == object {
			if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
				return nil, fmt.Errorf("package.json %s is not a JSON object", object)
			}
			start := int(decoder.InputOffset())
			last := start
			for decoder.More() {
				if key, err = decoder.Token(); err != nil || key == name {
					return nil, err
				}
				if last, err = skip(); err != nil {
					return nil, err
				}
			}
			return member(start, last, indent, entry), nil
		}
		if end, err = skip(); err != nil {
			return nil, err
		}
	}
	return member(open, end, "", strconv.Quote(object)+": {"+newline+indent+indent+entry+newline+indent+"}"), nil
}

// ErrNoRuntime identifies a project without a declared Holon SDK runtime.
var ErrNoRuntime = errors.New("declares no runtime: depend on holon-sh or holon-ui in package.json, on holon-sh in pyproject.toml, or on " + GoRuntimeModule + " in go.mod")

const (
	GoRuntimeModule = "github.com/holon-sh/sdk-go"
	PythonRuntime   = "holon-sh"
)

// DeclaredTargets are the slots a project's SDK dependencies declare.
func DeclaredTargets(dir string) ([]string, error) {
	var targets []string
	manifest, _, err := ReadPackageJSON(dir)
	if err != nil {
		return nil, err
	}
	for _, target := range []string{TargetTS, TargetUI} {
		if manifest.Declares(NodePackages[target]) {
			targets = append(targets, target)
		}
	}
	if ok, err := declaresPythonRuntime(dir); err != nil {
		return nil, err
	} else if ok {
		targets = append(targets, TargetPy)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
		if file, err := modfile.ParseLax("go.mod", data, nil); err == nil && slices.ContainsFunc(file.Require, func(r *modfile.Require) bool { return r.Mod.Path == GoRuntimeModule }) {
			targets = append(targets, TargetGo)
		}
	}
	return targets, nil
}

var (
	requirementName = regexp.MustCompile(`^\s*([A-Za-z0-9][A-Za-z0-9._-]*)`)
	nameSeparators  = regexp.MustCompile(`[-_.]+`)
)

func declaresPythonRuntime(dir string) (bool, error) {
	matches := func(requirements ...string) bool {
		return slices.ContainsFunc(requirements, func(r string) bool {
			m := requirementName.FindStringSubmatch(r)
			return m != nil && strings.ToLower(nameSeparators.ReplaceAllString(m[1], "-")) == PythonRuntime
		})
	}
	for _, name := range []string{"requirements.txt", "requirements.in"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil && matches(strings.Split(string(data), "\n")...) {
			return true, nil
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var p struct {
		Project struct {
			Dependencies         []string
			OptionalDependencies map[string][]string `toml:"optional-dependencies"`
		}
		Groups map[string][]any `toml:"dependency-groups"`
		Tool   struct {
			UV     struct{ Dev []string `toml:"dev-dependencies"` }
			PDM    struct{ Dev map[string][]string `toml:"dev-dependencies"` }
			Poetry struct {
				Dependencies map[string]any
				Dev          map[string]any `toml:"dev-dependencies"`
				Group        map[string]struct{ Dependencies map[string]any }
			}
		}
	}
	if err := toml.Unmarshal(data, &p); err != nil {
		return false, fmt.Errorf("%s: %w", filepath.Join(dir, "pyproject.toml"), err)
	}
	all := slices.Concat(p.Project.Dependencies, p.Tool.UV.Dev)
	for _, list := range slices.Concat(slices.Collect(maps.Values(p.Project.OptionalDependencies)), slices.Collect(maps.Values(p.Tool.PDM.Dev))) {
		all = append(all, list...)
	}
	for _, entries := range p.Groups {
		for _, entry := range entries {
			if requirement, ok := entry.(string); ok {
				all = append(all, requirement)
			}
		}
	}
	all = slices.AppendSeq(slices.AppendSeq(all, maps.Keys(p.Tool.Poetry.Dependencies)), maps.Keys(p.Tool.Poetry.Dev))
	for _, group := range p.Tool.Poetry.Group {
		all = slices.AppendSeq(all, maps.Keys(group.Dependencies))
	}
	return matches(all...), nil
}

// manifestIdentity is the name and version that the manifest of the project's first target with one
// names it by: package.json for Node slots, pyproject.toml's [project] table for Python and go.mod's
// module path, which has no version, for Go. It is zero when no manifest names the project.
func manifestIdentity(dir string, targets []string) (Identity, error) {
	for _, target := range targets {
		file := filepath.Join(dir, Manifests[target])
		var identity Identity
		var err error
		switch target {
		case TargetPy, TargetGo:
			data, readErr := os.ReadFile(file)
			if errors.Is(readErr, fs.ErrNotExist) {
				continue
			}
			if err = readErr; err == nil && target == TargetPy {
				var manifest struct{ Project Identity }
				err = toml.Unmarshal(data, &manifest)
				identity = manifest.Project
			} else if err == nil {
				identity.Name = modfile.ModulePath(data)
			}
		default:
			manifest, ok, readErr := ReadPackageJSON(dir)
			if !ok && readErr == nil {
				continue
			}
			identity, err = Identity{Name: manifest.Name, Version: manifest.Version}, readErr
		}
		if err != nil {
			return Identity{}, fmt.Errorf("%s: %w", file, err)
		}
		if identity.Name != "" {
			identity.Version = cmp.Or(identity.Version, unversioned)
			return identity, nil
		}
	}
	return Identity{}, nil
}
