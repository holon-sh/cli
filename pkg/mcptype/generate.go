package mcptype

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/holon-sh/cli/pkg/mcpcontract"
)

// generateRequest retains the typed options and a private, validated schema tree.
type generateRequest struct {
	GenerateRequest
	contracts map[string]contract
	own       catalog
}

// Generate returns the generated sources by relative path.
func Generate(ctx context.Context, options GenerateRequest) (map[string][]byte, error) {
	if err := options.validate(); err != nil {
		return nil, err
	}
	request := generateRequest{GenerateRequest: options, contracts: make(map[string]contract, len(options.Contracts))}
	for alias, source := range options.Contracts {
		if source == nil {
			return nil, fmt.Errorf("contract %s must be an object", alias)
		}
		decoded, err := decodeContract(*source)
		if err != nil {
			return nil, err
		}
		request.contracts[alias] = decoded
	}
	if options.OwnTools != nil {
		decoded, err := decodeContract(*options.OwnTools)
		if err != nil {
			return nil, err
		}
		if request.own, err = parseCatalog(ctx, decoded.Tools, true, declaresShared[request.Target]); err != nil {
			return nil, err
		}
	}
	catalogs, err := compileCatalogs(ctx, request, func(c contract) map[string]contractTool { return c.Tools }, request.Target != "go")
	if err != nil {
		return nil, err
	}
	var generated map[string]string
	switch request.Target {
	case "node", "browser":
		generated, err = generateTypeScriptPackage(ctx, request, catalogs)
	case "python":
		generated, err = generatePythonPackage(ctx, request, catalogs)
	default:
		generated, err = generateGoPackage(request, catalogs)
	}
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for path, text := range generated {
		comment := "//"
		if strings.HasSuffix(path, ".py") {
			comment = "#"
		}
		files[path] = []byte(comment + " " + mcpcontract.Marker + " app=" + request.App + "\n" + text)
	}
	return files, nil
}

var declaresShared = map[string]func(typ) bool{"node": candidate, "browser": candidate, "python": pythonTypedDict, "go": goStruct}

func (r GenerateRequest) validate() error {
	if declaresShared[r.Target] == nil {
		return fmt.Errorf("unknown target %q", r.Target)
	}
	if r.OwnTools != nil && (r.Own == "" || r.Target != "node" && r.Target != "python") {
		return errors.New("own_tools needs own, for a node or python client")
	}
	if _, taken := r.Contracts[r.Own]; taken && r.OwnTools != nil {
		return fmt.Errorf("own app %s is also a dependency", r.Own)
	}
	for _, identity := range slices.AppendSeq([]mcpcontract.Identity{r.Identity}, maps.Values(r.Requires)) {
		if err := checkIdentity(identity); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.App) == "" || strings.ContainsFunc(r.App, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) {
		return errors.New("app must be nonempty and contain no line breaks or control characters")
	}
	if r.Target == "go" && r.GoModule == "" {
		return errors.New("go_module is required for the go target")
	}
	if _, empty := r.Contracts[""]; empty {
		return errors.New("binding names must be nonempty")
	}
	return nil
}

// caller is the identity a generated client announces, with the aliases its app declares.
func (r generateRequest) caller() map[string]any {
	requires := make(map[string]any, len(r.Requires))
	for alias, identity := range r.Requires {
		requires[alias] = identity
	}
	return map[string]any{"name": r.Identity.Name, "requires": requires, "version": r.Identity.Version}
}
