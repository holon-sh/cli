// Package verification checks the TLA+ models in its subdirectories against the code they describe.
//
// Every model action names the Go declarations it stands for in a "\* code:" comment. TestModelsDescribeTheCode
// fails when a named declaration is gone or has changed since the model was last synced, and TestModelCheck runs
// TLC on every model when HOLON_TLA2TOOLS names a tla2tools.jar: the model's own config must hold, and every config
// in faults/ and findings/ must break the rules its "\* breaks:" header names.
package verification

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "record the current code as the code the models describe")

const sumFile = "code.sum"

var (
	codeLine   = regexp.MustCompile(`(?m)^\\\* code:\s*(.+)$`)
	breaksLine = regexp.MustCompile(`(?m)^\\\* breaks:\s*(.+)$`)
	actionName = regexp.MustCompile(`^(\w+)`)
)

// models lists the directories that hold one model: Name.tla and Name.cfg.
func models(t *testing.T) []string {
	t.Helper()
	tlas, err := filepath.Glob("*/*.tla")
	if err != nil || len(tlas) == 0 {
		t.Fatalf("no models: %v", err)
	}
	return tlas
}

// annotations maps each Go declaration a model names to the actions that name it.
func annotations(t *testing.T, tla string) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(tla)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	named := map[string][]string{}
	for i, line := range lines {
		m := codeLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		action := "?"
		if i+1 < len(lines) {
			action = actionName.FindString(lines[i+1])
		}
		for _, symbol := range strings.Fields(m[1]) {
			named[symbol] = append(named[symbol], action)
		}
	}
	if len(named) == 0 {
		t.Fatalf("%s names no code: put a \\* code: line above each action", tla)
	}
	return named
}

type packageDecls struct {
	fset  *token.FileSet
	files []*ast.File
}

var packages = map[string]*packageDecls{}

func loadPackage(t *testing.T, name string) *packageDecls {
	t.Helper()
	if p := packages[name]; p != nil {
		return p
	}
	fset := token.NewFileSet()
	dir := filepath.Join("..", "pkg", name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("package %s: %v", name, err)
	}
	p := &packageDecls{fset: fset}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		p.files = append(p.files, f)
	}
	packages[name] = p
	return p
}

func receiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	expr := fn.Recv.List[0].Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if index, ok := expr.(*ast.IndexExpr); ok {
		expr = index.X
	}
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

// declaration finds pkg.Name, pkg.Type.Method or pkg.Type.field and returns it printed without comments.
func declaration(t *testing.T, symbol string) (string, bool) {
	t.Helper()
	parts := strings.Split(symbol, ".")
	if len(parts) < 2 || len(parts) > 3 {
		t.Fatalf("%s: want package.Name, package.Type.Method or package.Type.field", symbol)
	}
	p := loadPackage(t, parts[0])
	var found ast.Node
	for _, f := range p.files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if len(parts) == 2 && d.Recv == nil && d.Name.Name == parts[1] ||
					len(parts) == 3 && receiverName(d) == parts[1] && d.Name.Name == parts[2] {
					found = &ast.FuncDecl{Recv: d.Recv, Name: d.Name, Type: d.Type, Body: d.Body}
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if len(parts) == 2 && s.Name.Name == parts[1] {
							found = s
						}
						if st, ok := s.Type.(*ast.StructType); ok && len(parts) == 3 && s.Name.Name == parts[1] {
							for _, field := range st.Fields.List {
								for _, name := range field.Names {
									if name.Name == parts[2] {
										found = field.Type
									}
								}
							}
						}
					case *ast.ValueSpec:
						for i, name := range s.Names {
							if len(parts) == 2 && name.Name == parts[1] {
								if i < len(s.Values) {
									found = s.Values[i]
								} else {
									found = s.Type
								}
							}
						}
					}
				}
			}
		}
	}
	if found == nil {
		return "", false
	}
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, p.fset, found); err != nil {
		t.Fatal(err)
	}
	return buf.String(), true
}

// digest ignores comments and blank lines, so that only code changes count.
func digest(source string) string {
	var lines []string
	for _, line := range strings.Split(source, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:6])
}

func readSums(t *testing.T, path string) map[string]string {
	t.Helper()
	sums := map[string]string{}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return sums
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 {
			sums[fields[0]] = fields[1]
		}
	}
	return sums
}

func TestModelsDescribeTheCode(t *testing.T) {
	for _, tla := range models(t) {
		t.Run(filepath.Dir(tla), func(t *testing.T) {
			named := annotations(t, tla)
			sumPath := filepath.Join(filepath.Dir(tla), sumFile)
			recorded := readSums(t, sumPath)
			current := map[string]string{}
			var changed []string
			for symbol, actions := range named {
				source, ok := declaration(t, symbol)
				if !ok {
					t.Errorf("%s: %s, named by %s, is not declared in pkg/%s. Point the action at the code that replaced it, or change the model if the behaviour moved.",
						tla, symbol, strings.Join(actions, ", "), strings.Split(symbol, ".")[0])
					continue
				}
				current[symbol] = digest(source)
				if recorded[symbol] != current[symbol] {
					changed = append(changed, fmt.Sprintf("%s (actions %s)", symbol, strings.Join(actions, ", ")))
				}
			}
			if *update {
				writeSums(t, sumPath, current)
				return
			}
			sort.Strings(changed)
			if len(changed) > 0 {
				t.Errorf("%s describes code that changed since it was last synced:\n  %s\n"+
					"Check that each action still matches its code: one model step per file read, rename, lock, network request or channel wait. "+
					"Change the model if it no longer does, then run TestModelCheck with HOLON_TLA2TOOLS set. "+
					"Record the sync with: go test ./verification -run TestModelsDescribeTheCode -update",
					tla, strings.Join(changed, "\n  "))
			}
			for symbol := range recorded {
				if _, ok := named[symbol]; !ok && !*update {
					t.Errorf("%s: %s is no longer named by the model; run with -update", sumPath, symbol)
				}
			}
		})
	}
}

func writeSums(t *testing.T, path string, sums map[string]string) {
	t.Helper()
	keys := make([]string, 0, len(sums))
	for k := range sums {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %s\n", k, sums[k])
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tlcResult is what one TLC run reports.
type tlcResult struct {
	passed   bool
	deadlock bool
	violated []string
}

var violation = regexp.MustCompile(`Error: Invariant (\w+) is violated`)

func parseTLC(output string) tlcResult {
	r := tlcResult{
		passed:   strings.Contains(output, "No error has been found"),
		deadlock: strings.Contains(output, "Error: Deadlock reached"),
	}
	for _, m := range violation.FindAllStringSubmatch(output, -1) {
		if !slices.Contains(r.violated, m[1]) {
			r.violated = append(r.violated, m[1])
		}
	}
	return r
}

// onlyInvariant rewrites a TLC config to check one invariant.
func onlyInvariant(cfg, invariant string) string {
	var out []string
	skipping := false
	for _, line := range strings.Split(cfg, "\n") {
		trimmed := strings.TrimSpace(line)
		keyword, _, _ := strings.Cut(trimmed, " ")
		switch {
		case keyword == "INVARIANT" || keyword == "INVARIANTS":
			skipping = true
			continue
		case skipping && (trimmed == "" || line != trimmed):
			continue
		}
		skipping = false
		out = append(out, line)
	}
	return strings.Join(out, "\n") + "\nINVARIANT " + invariant + "\n"
}

func TestParseTLC(t *testing.T) {
	passed := parseTLC("Model checking completed. No error has been found.\n127168 distinct states found")
	if !passed.passed || passed.deadlock || len(passed.violated) != 0 {
		t.Fatalf("pass = %+v", passed)
	}
	broke := parseTLC("Error: Invariant NewestSignInWins is violated.\nError: The behavior up to this point is:")
	if broke.passed || !slices.Equal(broke.violated, []string{"NewestSignInWins"}) {
		t.Fatalf("violation = %+v", broke)
	}
	if !parseTLC("Error: Deadlock reached.").deadlock {
		t.Fatal("deadlock not seen")
	}
	cfg := "CONSTANTS\n    Fault = \"none\"\nINIT Init\nNEXT Next\nINVARIANTS\n    A\n    B\nSYMMETRY S\n"
	if got := onlyInvariant(cfg, "B"); strings.Contains(got, "    A") || !strings.Contains(got, "SYMMETRY S\n") || !strings.HasSuffix(got, "INVARIANT B\n") {
		t.Fatalf("onlyInvariant = %q", got)
	}
	if got := onlyInvariant("INIT Init\nINVARIANT ReleasesRunAsBuilt\n", "X"); strings.Contains(got, "ReleasesRunAsBuilt") {
		t.Fatalf("onlyInvariant = %q", got)
	}
}

// runTLC checks a copy of the model in a temporary directory, so that the traces TLC writes beside a spec never
// land in the repository.
func runTLC(t *testing.T, jar, tla, cfg string, checkDeadlock bool) tlcResult {
	t.Helper()
	work := t.TempDir()
	spec, err := os.ReadFile(tla)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, filepath.Base(tla)), spec, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "run.cfg"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-XX:+UseParallelGC", "-cp", jar, "tlc2.TLC", "-workers", "auto", "-metadir", t.TempDir(), "-config", "run.cfg"}
	if !checkDeadlock {
		args = append(args, "-deadlock")
	}
	cmd := exec.Command("java", append(args, filepath.Base(tla))...)
	cmd.Dir = work
	out, _ := cmd.CombinedOutput()
	r := parseTLC(string(out))
	if !r.passed && !r.deadlock && len(r.violated) == 0 {
		t.Fatalf("TLC on %s gave no verdict:\n%s", tla, out)
	}
	return r
}

func TestModelCheck(t *testing.T) {
	jar := os.Getenv("HOLON_TLA2TOOLS")
	if jar == "" {
		t.Skip("set HOLON_TLA2TOOLS to a tla2tools.jar to run TLC")
	}
	jar, err := filepath.Abs(jar)
	if err != nil {
		t.Fatal(err)
	}
	for _, tla := range models(t) {
		dir := filepath.Dir(tla)
		name := strings.TrimSuffix(filepath.Base(tla), ".tla")
		t.Run(dir, func(t *testing.T) {
			cfg, err := os.ReadFile(filepath.Join(dir, name+".cfg"))
			if err != nil {
				t.Fatal(err)
			}
			if r := runTLC(t, jar, tla, string(cfg), true); !r.passed {
				t.Errorf("%s.cfg: rules broke %v (deadlock %v). Replay the trace against the code: if a step cannot happen the model is wrong; if every step can, it is a bug in the code. Do not weaken the rule or the bounds.", name, r.violated, r.deadlock)
			}
			others, _ := filepath.Glob(filepath.Join(dir, "faults", "*.cfg"))
			findings, _ := filepath.Glob(filepath.Join(dir, "findings", "*.cfg"))
			for _, path := range append(others, findings...) {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				m := breaksLine.FindStringSubmatch(string(data))
				if m == nil {
					t.Errorf("%s has no \\* breaks: header", path)
					continue
				}
				for _, rule := range strings.Fields(m[1]) {
					if r := runTLC(t, jar, tla, onlyInvariant(string(data), rule), false); !slices.Contains(r.violated, rule) {
						kind := "fault: the model can no longer catch the code edit this config stands for"
						if strings.Contains(path, "findings") {
							kind = "finding: the code or the model changed. If the code closed it, fold its setting into " + name + ".cfg and delete the config"
						}
						t.Errorf("%s: %s held, want it to break. A %s.", path, rule, kind)
					}
				}
			}
		})
	}
}
