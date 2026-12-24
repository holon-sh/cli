package scaffold

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
)

//go:embed all:templates
var templates embed.FS

type Project struct {
	Dir, Language, Name, CLIVersion string
}

const (
	build        = "vite build"
	cliPackage   = "holon-types"
	minMCPServer = "v2.6.0"
	minHolonSH   = "v0.0.1-dev.64"
)

var (
	Languages = []string{typegen.TargetGo, typegen.TargetPy, typegen.TargetTS}
	shared    = []string{"package.json", ".gitignore", ".dockerignore", "tsconfig.json", "pyproject.toml", "go.mod", ".python-version"}
)

func AppName(dir string) string { return typegen.ServerKey(filepath.Base(dir)) }

func Relative(p string) string {
	if working, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(working, p); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return p
}

func Detect(dir string) (languages []string, existing bool, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return Languages, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	hasOther := false
	for _, entry := range entries {
		name := entry.Name()
		if (name == "holon.yaml" || name == "holon.yml") && !entry.IsDir() {
			continue
		}
		hasOther = true
		break
	}
	if !hasOther {
		return Languages, false, nil
	}
	for _, language := range Languages {
		if typegen.IsFile(filepath.Join(dir, typegen.Manifests[language])) {
			languages = append(languages, language)
		}
	}
	return languages, true, nil
}

func (p Project) Check() error {
	_, existing, err := Detect(p.Dir)
	if err != nil || !existing {
		return err
	}
	base, beside := filepath.Base(p.Dir), Relative(filepath.Join(p.Dir, "mcp"))
	manifest := filepath.Join(p.Dir, typegen.Manifests[p.Language])
	if !typegen.IsFile(manifest) {
		return fmt.Errorf("%s has no %s: holon init adds a %s app beside one, or creates the app in an empty directory", base, filepath.Base(manifest), p.Language)
	}
	switch p.Language {
	case typegen.TargetPy:
		for _, lock := range []string{"poetry.lock", "pdm.lock"} {
			if typegen.IsFile(filepath.Join(p.Dir, lock)) {
				return fmt.Errorf("%s has %s: holon init adds Python dependencies with uv, so create the app in its own directory instead, such as holon init %s", base, lock, beside)
			}
		}
	case typegen.TargetTS:
		var pkg typegen.PackageJSON
		data, err := os.ReadFile(manifest)
		if err == nil {
			err = json.Unmarshal(data, &pkg)
		}
		if err != nil {
			return err
		}
		if pkg.Launches() {
			return fmt.Errorf("%s's package.json has main or a start script, which Holon would run instead of server.ts; create the app in its own directory instead, such as holon init %s", base, beside)
		}
		for _, requirement := range []struct{ name, min string }{
			{"@modelcontextprotocol/server", minMCPServer},
			{typegen.NodePackages[typegen.TargetTS], minHolonSH},
		} {
			if spec := declaredVersion(pkg, requirement.name); spec != "" && versionBelow(spec, requirement.min) {
				return fmt.Errorf("%s's package.json declares %s %q, which is older than %s required by the TypeScript scaffold; upgrade it or create the app in its own directory instead, such as holon init %s", base, requirement.name, spec, strings.TrimPrefix(requirement.min, "v"), beside)
			}
		}
	}
	files, err := p.templates()
	if err != nil {
		return err
	}
	var conflicts []string
	if entry, err := typegen.SourceEntry(p.Dir); err != nil || entry != "" {
		conflicts = append(conflicts, cmp.Or(entry, "server entries"))
	}
	patterns := []string{"vite.config.*"}
	if p.Language == typegen.TargetGo {
		patterns = append(patterns, "*.go")
	}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(filepath.Join(p.Dir, pattern))
		for _, match := range matches {
			conflicts = append(conflicts, filepath.Base(match))
		}
	}
	for name := range files {
		if top, _, _ := strings.Cut(name, "/"); !slices.Contains(shared, name) {
			if _, err := os.Lstat(filepath.Join(p.Dir, top)); err == nil {
				conflicts = append(conflicts, top)
			}
		}
	}
	slices.Sort(conflicts)
	if conflicts = slices.Compact(conflicts); len(conflicts) > 0 {
		return fmt.Errorf("%s already has %s; create the app in its own directory instead, such as holon init %s", base, strings.Join(conflicts, ", "), beside)
	}
	return nil
}

func (p Project) Write() (created, changed, notes []string, err error) {
	existing := typegen.IsFile(filepath.Join(p.Dir, typegen.Manifests[p.Language]))
	files, err := p.templates()
	if err != nil {
		return nil, nil, nil, err
	}
	nodeInstall := "COPY . .\nRUN if [ -f package-lock.json ]; then npm ci; else npm install; fi"
	nodeBuild := "npm run build"
	if p.nodePackageManager() == "pnpm" {
		nodeInstall = "RUN npm install -g pnpm\nCOPY . .\nRUN if [ -f pnpm-lock.yaml ]; then pnpm install --frozen-lockfile; else pnpm install; fi"
		nodeBuild = "pnpm run build"
	}
	fill := strings.NewReplacer(
		"{{.App}}", AppName(p.Dir),
		"{{.Name}}", p.Name,
		"{{.Key}}", typegen.ServerKey(p.Name),
		"{{.NodeInstall}}", nodeInstall,
		"{{.NodeBuild}}", nodeBuild,
	)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		var source []byte
		for _, tmpl := range files[name] {
			part, err := templates.ReadFile(tmpl)
			if err != nil {
				return created, changed, notes, err
			}
			source = appendLines(source, part)
		}
		data, target := []byte(fill.Replace(string(source))), filepath.Join(p.Dir, filepath.FromSlash(name))
		current, err := os.ReadFile(target)
		present := err == nil
		switch {
		case name == ".python-version" && existing:
			continue
		case present && slices.Contains([]string{"tsconfig.json", "pyproject.toml", "go.mod"}, name):
			if name == "tsconfig.json" {
				notes = append(notes, "kept tsconfig.json: holon types check uses it, so it must include ui/ with the DOM library and the node types")
			}
			continue
		case (name == ".gitignore" || name == ".dockerignore") && present:
			data = appendLines(current, data)
		case name == "package.json":
			if present {
				data = current
			}
			var note string
			if data, note, err = p.addPackages(data); err != nil {
				return created, changed, notes, fmt.Errorf("%s: %w", target, err)
			}
			if note != "" {
				notes = append(notes, note)
			}
		}
		switch {
		case !present:
			if err := create(target, data); err != nil {
				return created, changed, notes, err
			}
			created = append(created, name)
		case !bytes.Equal(current, data):
			if err := os.WriteFile(target, data, 0o644); err != nil {
				return created, changed, notes, err
			}
			changed = append(changed, name)
		}
	}
	return created, changed, notes, nil
}

type rootFilesFS struct{ fs.FS }

func (r rootFilesFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		return nil, fs.ErrNotExist
	}
	entries, err := fs.ReadDir(r.FS, ".")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool {
		return e.IsDir() || slices.Contains([]string{"pyproject.toml", "requirements.txt", "poetry.lock", "pdm.lock", "uv.lock"}, e.Name())
	}), nil
}

func (p Project) nodePackageManager() string {
	if !typegen.IsFile(filepath.Join(p.Dir, "package.json")) {
		return "npm"
	}
	r, err := recipe.Read(rootFilesFS{os.DirFS(p.Dir)})
	if err == nil && len(r.Install) > 0 && len(r.Install[0]) > 0 {
		return r.Install[0][0]
	}
	return "npm"
}

func (p Project) templates() (map[string][]string, error) {
	files := map[string][]string{}
	for _, root := range []string{"templates/" + p.Language, "templates/ui", "templates/common"} {
		err := fs.WalkDir(templates, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			relative := strings.TrimSuffix(strings.TrimPrefix(name, root+"/"), ".tmpl")
			if base := path.Base(relative); strings.HasPrefix(base, "_") {
				relative = path.Join(path.Dir(relative), "."+base[1:])
			}
			if _, ok := files[relative]; !ok || relative == ".gitignore" {
				files[relative] = append(files[relative], name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (p Project) releaseCLI() string {
	if semver.IsValid("v"+p.CLIVersion) && semver.Build("v"+p.CLIVersion) == "" {
		return p.CLIVersion
	}
	return ""
}

func (p Project) addPackages(data []byte) ([]byte, string, error) {
	var pkg typegen.PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, "", err
	}
	dependencies := map[string]string{"@modelcontextprotocol/ext-apps": "^2.2.0", typegen.NodePackages[typegen.TargetUI]: "latest"}
	dev := map[string]string{"@types/node": "^26.6.6", "typescript": "^7.1.2", "vite": "^8.3.7"}
	if p.Language == typegen.TargetTS {
		dependencies["@modelcontextprotocol/server"], dependencies[typegen.NodePackages[typegen.TargetTS]], dependencies["zod"] = "^2.6.0", "latest", "^4.6.7"
		dev[cliPackage] = cmp.Or(p.releaseCLI(), "latest")
	}
	add := func(section, name, value string) error {
		updated, err := typegen.AddPackageMember(data, section, name, value)
		if updated != nil {
			data = updated
		}
		return err
	}
	for _, section := range []struct {
		name     string
		packages map[string]string
	}{{"dependencies", dependencies}, {"devDependencies", dev}} {
		for _, name := range slices.Sorted(maps.Keys(section.packages)) {
			if !pkg.Declares(name) {
				if err := add(section.name, name, section.packages[name]); err != nil {
					return nil, "", err
				}
			}
		}
	}
	switch current, ok := pkg.Scripts["build"]; {
	case !ok:
		err := add("scripts", "build", build)
		return data, "", err
	case current == build:
		return data, "", nil
	default:
		return data, "kept package.json's build script: Holon builds the view with it, so it must also run " + build, nil
	}
}

func (p Project) PythonRequirements() ([]string, []string) {
	cli := cliPackage
	if v := p.releaseCLI(); v != "" {
		cli += "==" + v
	}
	return []string{typegen.PythonRuntime, "mcp>=2.3,<3"}, []string{cli}
}

func declaredVersion(pkg typegen.PackageJSON, name string) string {
	return cmp.Or(pkg.Dependencies[name], pkg.DevDependencies[name], pkg.PeerDependencies[name], pkg.OptionalDependencies[name])
}

type npmPartial struct {
	major, minor, patch int
	count               int
	pre                 string
}

func (p npmPartial) version() string {
	v := fmt.Sprintf("v%d.%d.%d", p.major, p.minor, p.patch)
	if p.pre != "" {
		v += "-" + p.pre
	}
	return v
}

func parseNpmPartial(raw string) (npmPartial, bool) {
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "v"))
	if raw == "" {
		return npmPartial{}, false
	}
	core, pre, _ := strings.Cut(raw, "-")
	parts := strings.Split(core, ".")
	if len(parts) > 3 {
		return npmPartial{}, false
	}
	var vals [3]int
	count := 0
	for _, part := range parts {
		if part == "x" || part == "X" || part == "*" {
			break
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return npmPartial{}, false
		}
		vals[count] = n
		count++
	}
	if count == 0 {
		return npmPartial{}, false
	}
	p := npmPartial{major: vals[0], minor: vals[1], patch: vals[2], count: count, pre: pre}
	return p, semver.IsValid(p.version())
}

type versionBound struct {
	version   string
	inclusive bool
}

type versionRange struct {
	low, high versionBound
	valid     bool
}

func intersectRange(a, b versionRange) versionRange {
	if !a.valid || !b.valid {
		return versionRange{}
	}
	low := a.low
	if b.low.version != "" {
		if low.version == "" {
			low = b.low
		} else if c := semver.Compare(b.low.version, low.version); c > 0 || (c == 0 && !b.low.inclusive) {
			low = b.low
		}
	}
	high := a.high
	if b.high.version != "" {
		if high.version == "" {
			high = b.high
		} else if c := semver.Compare(b.high.version, high.version); c < 0 || (c == 0 && !b.high.inclusive) {
			high = b.high
		}
	}
	if low.version != "" && high.version != "" {
		c := semver.Compare(low.version, high.version)
		if c > 0 || (c == 0 && (!low.inclusive || !high.inclusive)) {
			return versionRange{}
		}
	}
	return versionRange{low: low, high: high, valid: true}
}

func upperOfPartial(p npmPartial) versionBound {
	switch p.count {
	case 1:
		return versionBound{version: fmt.Sprintf("v%d.0.0", p.major+1)}
	case 2:
		return versionBound{version: fmt.Sprintf("v%d.%d.0", p.major, p.minor+1)}
	default:
		return versionBound{version: p.version(), inclusive: true}
	}
}

func parseComparator(token string) (versionRange, bool) {
	switch {
	case strings.HasPrefix(token, ">="):
		p, ok := parseNpmPartial(token[2:])
		if !ok {
			return versionRange{}, false
		}
		return versionRange{low: versionBound{version: p.version(), inclusive: true}, valid: true}, true
	case strings.HasPrefix(token, ">"):
		p, ok := parseNpmPartial(token[1:])
		if !ok {
			return versionRange{}, false
		}
		switch p.count {
		case 1:
			return versionRange{low: versionBound{version: fmt.Sprintf("v%d.0.0", p.major+1), inclusive: true}, valid: true}, true
		case 2:
			return versionRange{low: versionBound{version: fmt.Sprintf("v%d.%d.0", p.major, p.minor+1), inclusive: true}, valid: true}, true
		default:
			return versionRange{low: versionBound{version: p.version(), inclusive: false}, valid: true}, true
		}
	case strings.HasPrefix(token, "<="):
		p, ok := parseNpmPartial(token[2:])
		if !ok {
			return versionRange{}, false
		}
		return versionRange{high: upperOfPartial(p), valid: true}, true
	case strings.HasPrefix(token, "<"):
		p, ok := parseNpmPartial(token[1:])
		if !ok {
			return versionRange{}, false
		}
		return versionRange{high: versionBound{version: p.version(), inclusive: false}, valid: true}, true
	case strings.HasPrefix(token, "^"):
		p, ok := parseNpmPartial(token[1:])
		if !ok {
			return versionRange{}, false
		}
		var high string
		switch {
		case p.major > 0 || p.count == 1:
			high = fmt.Sprintf("v%d.0.0", p.major+1)
		case p.minor > 0 || p.count == 2:
			high = fmt.Sprintf("v0.%d.0", p.minor+1)
		default:
			high = fmt.Sprintf("v0.0.%d", p.patch+1)
		}
		return versionRange{
			low:   versionBound{version: p.version(), inclusive: true},
			high:  versionBound{version: high, inclusive: false},
			valid: true,
		}, true
	case strings.HasPrefix(token, "~"):
		p, ok := parseNpmPartial(token[1:])
		if !ok {
			return versionRange{}, false
		}
		high := fmt.Sprintf("v%d.%d.0", p.major, p.minor+1)
		if p.count == 1 {
			high = fmt.Sprintf("v%d.0.0", p.major+1)
		}
		return versionRange{
			low:   versionBound{version: p.version(), inclusive: true},
			high:  versionBound{version: high, inclusive: false},
			valid: true,
		}, true
	default:
		p, ok := parseNpmPartial(strings.TrimPrefix(token, "="))
		if !ok {
			return versionRange{}, false
		}
		return versionRange{
			low:   versionBound{version: p.version(), inclusive: true},
			high:  upperOfPartial(p),
			valid: true,
		}, true
	}
}

func versionBelow(spec, min string) bool {
	for alt := range strings.SplitSeq(spec, "||") {
		alt = strings.TrimSpace(alt)
		if alt == "" {
			continue
		}
		cur := versionRange{valid: true}
		parsed := false
		if lowRaw, highRaw, ok := strings.Cut(alt, " - "); ok {
			lowP, okL := parseNpmPartial(lowRaw)
			highP, okH := parseNpmPartial(highRaw)
			if !okL || !okH {
				continue
			}
			cur = intersectRange(
				versionRange{low: versionBound{version: lowP.version(), inclusive: true}, valid: true},
				versionRange{high: upperOfPartial(highP), valid: true},
			)
			parsed = true
		} else {
			for token := range strings.FieldsSeq(alt) {
				if token == "*" || token == "x" || token == "X" {
					continue
				}
				r, ok := parseComparator(token)
				if !ok {
					parsed = false
					break
				}
				cur = intersectRange(cur, r)
				parsed = true
			}
		}
		if !parsed || !cur.valid {
			continue
		}
		if cur.low.version == "" || semver.Compare(cur.low.version, min) < 0 {
			return true
		}
	}
	return false
}

func appendLines(current, more []byte) []byte {
	key := func(line string) string { return strings.TrimSuffix(strings.TrimSpace(line), "/") }
	have := map[string]bool{}
	for line := range strings.Lines(string(current)) {
		have[key(line)] = true
	}
	out := current
	for line := range strings.Lines(string(more)) {
		if !have[key(line)] {
			if len(out) > 0 && out[len(out)-1] != '\n' {
				out = append(out, '\n')
			}
			out = append(out, line...)
		}
	}
	return out
}

func create(target string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return cmp.Or(err, file.Close())
}
