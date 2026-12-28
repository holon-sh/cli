package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol/recipe"
)

// contractFormat is the format of a keptContract. One of another format is not read.
const contractFormat = 1

// keptContract is what an app served in a development session, and the contractSource that it served it from.
type keptContract struct {
	Format int             `json:"format"`
	Source string          `json:"source"`
	Served *typegen.Served `json:"served"`
}

// contractPath names the file that keeps the contract of app, as it is developed in its folder on m's installation.
func (m *Client) contractPath(app manifestApp) string {
	key := strings.Join([]string{m.baseURL, app.Name, canonicalDir(app.Path)}, "\x00")
	return filepath.Join(filepath.Dir(m.statePath), digest.FromString(key).Encoded()+".dev-contract")
}

// contractSource digests the files of a source that an app's contract can depend on: all but what only its page is made
// from, which matches page, and what the CLI generates. It is empty if page holds what is no pattern.
func contractSource(files map[string]sourceFile, page []string) string {
	files = maps.Clone(files)
	// Generated files bring the directories that they are in.
	maps.DeleteFunc(files, func(_ string, file sourceFile) bool { return file.mode.IsDir() })
	source, _, _ := digestSource(files, slices.Concat(page, recipe.Generated))
	return source
}

// keepContract keeps served, which app answered from the source that this run last sent, for the expectedContract of a
// later run.
func (d *devLoop) keepContract(app manifestApp, served *typegen.Served) {
	source := d.sources[app.Name]
	if source == "" || served == nil {
		return
	}
	data, err := json.Marshal(keptContract{contractFormat, source, served})
	if err != nil {
		return
	}
	file := d.manager.contractPath(app)
	if kept, err := clientutil.ReadRegularFile(file, "", typegen.MaxContractBytes); err != nil || !bytes.Equal(kept, data) {
		_ = writePrivateFile(file, true, data)
	}
}

// expectedContract returns the contract that app served when it last ran from the source that it has now, or nil if none
// is kept. The app may answer otherwise this time, as its contract can also depend on what only its pod knows, such as
// the versions that an install without a lockfile picks and the pod's environment, and on the contracts of the apps that
// it requires. So what is made with this has to be checked against what the app then answers.
func (d *devLoop) expectedContract(ctx context.Context, app manifestApp) *typegen.Served {
	var kept keptContract
	data, err := clientutil.ReadRegularFile(d.manager.contractPath(app), "", typegen.MaxContractBytes)
	if err != nil || json.Unmarshal(data, &kept) != nil || kept.Format != contractFormat {
		return nil
	}
	root, err := os.MkdirTemp("", "holon-source-")
	if err != nil {
		return nil
	}
	defer func() { _ = os.RemoveAll(root) }()
	var steps recipe.Recipe
	var files map[string]sourceFile
	if _, err = snapshotSource(app, root); err == nil {
		steps, err = recipe.Read(os.DirFS(root), recipe.Development)
	}
	if err == nil {
		files, err = listSource(root)
	}
	if err == nil {
		err = digestFiles(ctx, files)
	}
	if err != nil || contractSource(files, steps.Page) != kept.Source {
		return nil
	}
	return kept.Served
}

// startExpecting starts app with the clients and the page that go with contract, and reports whether it runs. If not, it
// leaves everything, the report included, to a start without them, and contract is kept no longer.
func (d *devLoop) startExpecting(ctx context.Context, app manifestApp, contract *typegen.Served) bool {
	before, served := d.prepared[app.Name], d.served[app.Name]
	prepared, err := prepareContracts(ctx, []manifestApp{app}, d.session.Apps, d.buildOptions, d.session.Name, map[string]*typegen.Served{app.Name: contract}, nil)
	if err == nil {
		d.prepared[app.Name], d.served[app.Name] = prepared, true
		err = d.reloadApp(ctx, app)
	}
	if err != nil {
		d.prepared[app.Name], d.served[app.Name] = before, served
		if ctx.Err() == nil {
			_ = os.Remove(d.manager.contractPath(app))
		}
		_, _ = fmt.Fprintf(d.output.logs(), "%s does not start with the contract it last served: %v\n", app.Name, err)
	}
	return err == nil
}
