package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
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
	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/cli/pkg/recipe"
)

const (
	GoRuntimeModule = "github.com/holon-sh/sdk-go"
	PythonRuntime   = "holon-sh"
	generatedTemp   = ".holon-generated-"
)

var (
	ErrNoRuntime         = errors.New("declares no runtime: depend on holon-sh or holon-ui in package.json, on holon-sh in pyproject.toml, or on " + GoRuntimeModule + " in go.mod")
	pythonRuntimePattern = regexp.MustCompile(`(?i)^\s*holon[-_.]+sh(?:[^A-Za-z0-9._-]|$)`)
	slots                = map[string]struct {
		directory, comment string
		language           flong.Target
	}{
		TargetTS: {"generated/holon-sh", "//", flong.TargetTypeScript},
		TargetUI: {"generated/holon-ui", "//", flong.TargetTypeScript},
		TargetPy: {"holon/apps", "#", flong.TargetPython},
		TargetGo: {"holon", "//", flong.TargetGo},
	}
	TypeOnly = []string{
		slots[TargetTS].directory + "/**/" + typeScriptDeclarations,
		slots[TargetUI].directory + "/**/" + typeScriptDeclarations,
	}
)

// PackageJSON is what Holon reads of a package.json.
type PackageJSON struct {
	Name, Version, Main                                                   string
	Scripts                                                               map[string]string
	Dependencies, DevDependencies, PeerDependencies, OptionalDependencies map[string]string
}

func (p PackageJSON) Launches() bool { return p.Main != "" || p.Scripts["start"] != "" }
func (p PackageJSON) Declares(pkg string) bool {
	return p.Dependencies[pkg] != "" || p.DevDependencies[pkg] != "" || p.PeerDependencies[pkg] != "" || p.OptionalDependencies[pkg] != ""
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
			if pkg, ok := NodePackages[target]; ok {
				file := filepath.Join(c.Dir, "package.json")
				data, err := readOptional(file)
				if err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
				if data == nil {
					continue
				}
				name := "#" + pkg
				if data, err = AddPackageMember(data, "imports", name, "./"+slots[target].directory+"/"+typeScriptModule); err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
				if data != nil {
					fmt.Fprintf(o.Stderr, "%s: mapped %s in package.json\n", filepath.Base(c.Dir), name)
					if err = os.WriteFile(file, data, 0o644); err != nil {
						return fmt.Errorf("%s: %w", c.Name, err)
					}
				}
			}
		}
	}
	return nil
}

// Install runs, in dir, the install of the project's recipe, and returns the commands that build it.
func Install(ctx context.Context, dir string, options Options) ([][]string, error) {
	o := options.defaults()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	rules, err := ReadSourceRules(resolved)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	steps, err := recipe.Read(sourceFS{root: resolved, rules: rules})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return steps.Build, commandenv.RunEach(ctx, dir, filepath.Base(dir), steps.Install, commandenv.Environ(o.Env), o.Stderr)
}

// AddPackageMember inserts name: value into object in package.json, preserving layout; nil when present.
func AddPackageMember(data []byte, object, name, value string) ([]byte, error) {
	entry := fmt.Sprintf("%q: %q", name, value)
	d := jsontext.NewDecoder(bytes.NewReader(data))
	if tok, err := d.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil, errors.New("package.json is not a JSON object")
	}
	open := int(d.InputOffset())
	newline, indent := " ", ""
	space := data[open : len(data)-len(bytes.TrimLeft(data[open:], " \t\r\n"))]
	if i := bytes.LastIndexByte(space, '\n'); i >= 0 {
		newline, indent = "\n", string(space[i+1:])
		if i > 0 && space[i-1] == '\r' {
			newline = "\r\n"
		}
	}
	member := func(start, end int, depth, text string) []byte {
		if end == start {
			return slices.Concat(data[:end], []byte(newline+depth+indent+text+newline+depth), data[end:])
		}
		return slices.Concat(data[:end], []byte(","+newline+depth+indent+text), data[end:])
	}
	scan := func(target string) (start, end int, found bool, err error) {
		start = int(d.InputOffset())
		end = start
		for d.PeekKind() != '}' {
			key, err := d.ReadToken()
			if err != nil {
				return 0, 0, false, err
			}
			if key.String() == target {
				return start, end, true, nil
			}
			if err = d.SkipValue(); err != nil {
				return 0, 0, false, err
			}
			end = int(d.InputOffset())
		}
		return start, end, false, nil
	}
	_, end, found, err := scan(object)
	if err != nil {
		return nil, err
	}
	if found {
		if tok, err := d.ReadToken(); err != nil || tok.Kind() != '{' {
			return nil, fmt.Errorf("package.json %s is not a JSON object", object)
		}
		start, last, exists, err := scan(name)
		if err != nil || exists {
			return nil, err
		}
		return member(start, last, indent, entry), nil
	}
	return member(open, end, "", strconv.Quote(object)+": {"+newline+indent+indent+entry+newline+indent+"}"), nil
}

// DeclaredTargets are the slots a project's SDK dependencies declare.
func DeclaredTargets(dir string) ([]string, error) {
	var targets []string
	var manifest PackageJSON
	if data, err := readOptional(filepath.Join(dir, "package.json")); err != nil {
		return nil, err
	} else if data != nil {
		if err = json.Unmarshal(data, &manifest); err != nil {
			return nil, err
		}
	}
	for _, target := range []string{TargetTS, TargetUI} {
		if manifest.Declares(NodePackages[target]) {
			targets = append(targets, target)
		}
	}
	if declared, err := declaresPythonRuntime(dir); err != nil {
		return nil, err
	} else if declared {
		targets = append(targets, TargetPy)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
		if file, err := modfile.ParseLax("go.mod", data, nil); err == nil && slices.ContainsFunc(file.Require, func(r *modfile.Require) bool { return r.Mod.Path == GoRuntimeModule }) {
			targets = append(targets, TargetGo)
		}
	}
	return targets, nil
}

func declaresPythonRuntime(dir string) (bool, error) {
	found := false
	for _, name := range []string{"requirements.txt", "requirements.in"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			for line := range strings.Lines(string(data)) {
				if pythonRuntimePattern.MatchString(line) {
					found = true
				}
			}
		}
	}
	data, err := readOptional(filepath.Join(dir, "pyproject.toml"))
	if err != nil || data == nil {
		return found, err
	}
	var doc map[string]any
	if err := toml.Unmarshal(data, &doc); err != nil {
		return false, fmt.Errorf("%s: %w", filepath.Join(dir, "pyproject.toml"), err)
	}
	if found {
		return true, nil
	}
	var has func(v any, keys bool) bool
	has = func(v any, keys bool) bool {
		switch v := v.(type) {
		case string:
			return pythonRuntimePattern.MatchString(v)
		case []any:
			return slices.ContainsFunc(v, func(item any) bool { s, _ := item.(string); return pythonRuntimePattern.MatchString(s) })
		case map[string]any:
			for k, item := range v {
				if keys && pythonRuntimePattern.MatchString(k) || !keys && has(item, false) {
					return true
				}
			}
		}
		return false
	}
	at := func(path ...string) any {
		var cur any = doc
		for _, k := range path {
			m, _ := cur.(map[string]any)
			cur = m[k]
		}
		return cur
	}
	for _, p := range [][]string{{"project", "dependencies"}, {"project", "optional-dependencies"}, {"dependency-groups"}, {"tool", "uv", "dev-dependencies"}, {"tool", "pdm", "dev-dependencies"}} {
		if has(at(p...), false) {
			return true, nil
		}
	}
	if has(at("tool", "poetry", "dependencies"), true) || has(at("tool", "poetry", "dev-dependencies"), true) {
		return true, nil
	}
	if groups, ok := at("tool", "poetry", "group").(map[string]any); ok {
		for _, g := range groups {
			if m, ok := g.(map[string]any); ok && has(m["dependencies"], true) {
				return true, nil
			}
		}
	}
	return false, nil
}

func manifestIdentity(dir string, targets []string) (Identity, error) {
	for _, target := range targets {
		file := filepath.Join(dir, Manifests[target])
		data, err := readOptional(file)
		if err != nil {
			return Identity{}, fmt.Errorf("%s: %w", file, err)
		}
		if data == nil {
			continue
		}
		var identity Identity
		switch target {
		case TargetPy:
			var manifest struct{ Project Identity }
			err = toml.Unmarshal(data, &manifest)
			identity = manifest.Project
		case TargetGo:
			identity.Name = modfile.ModulePath(data)
		default:
			var manifest PackageJSON
			err = json.Unmarshal(data, &manifest)
			identity = Identity{Name: manifest.Name, Version: manifest.Version}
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

func findUp(dir string, rels ...string) string {
	for {
		for _, rel := range rels {
			if path := filepath.Join(dir, rel); IsFile(path) {
				return path
			}
		}
		if parent := filepath.Dir(dir); parent != dir {
			dir = parent
		} else {
			return ""
		}
	}
}

func installedRuntime(root, pkg string) error {
	if findUp(root, filepath.Join("node_modules", pkg, "package.json")) == "" {
		return fmt.Errorf("%s is not installed for %s; install it before generating types", pkg, root)
	}
	return nil
}

func slotDirectory(dir, target string) string {
	return filepath.Join(dir, filepath.FromSlash(slots[target].directory))
}

func readSlot(dir, target string) (map[string][]byte, error) {
	directory, files := slotDirectory(dir, target), map[string][]byte{}
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && entry.Name() == "__pycache__":
			return fs.SkipDir
		case entry.IsDir():
			return nil
		}
		var text []byte
		if entry.Type().IsRegular() {
			if text, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		line, _, _ := bytes.Cut(text, []byte("\n"))
		if by, ok := strings.CutPrefix(string(line), slots[target].comment+" "); !ok || by != header && by != flongHeader {
			return fmt.Errorf("refusing to overwrite %s, which has no generated-code header; move or delete it", path)
		}
		name, _ := filepath.Rel(directory, path)
		files[filepath.ToSlash(name)] = text
		return nil
	})
	return files, err
}

func generatedSlot(dir, target string) bool {
	files, err := readSlot(dir, target)
	return err == nil && len(files) != 0
}

func validateSlot(dir, target string) (map[string][]byte, error) {
	if target == TargetPy {
		for _, name := range []string{"holon.py", filepath.Join("holon", "__init__.py")} {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				return nil, fmt.Errorf("%s shadows the holon namespace package; remove it before generating types", name)
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	path := dir
	for _, name := range strings.Split(slots[target].directory, "/") {
		path = filepath.Join(path, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("refusing to write generated clients through %s, which is not a directory", path)
		}
	}
	return readSlot(dir, target)
}

func writeSlot(dir, target string, files map[string][]byte) error {
	written, err := validateSlot(dir, target)
	if err != nil || maps.EqualFunc(written, files, bytes.Equal) {
		return err
	}
	directory := slotDirectory(dir, target)
	parent := filepath.Dir(directory)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(parent, generatedTemp)
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := os.Chmod(temp, 0o755); err != nil {
		return err
	}
	for name, content := range files {
		file := filepath.Join(temp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, content, 0o644); err != nil {
			return err
		}
	}
	backup, moved := temp+".bak", false
	if err = os.Rename(directory, backup); err == nil {
		moved = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = os.Rename(temp, directory); err != nil {
		if moved {
			err = errors.Join(err, os.Rename(backup, directory))
		}
		return err
	}
	return os.RemoveAll(backup)
}
