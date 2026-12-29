package installation

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

const inspectSessionSeconds = 5 * 60

var defaultBuildArchitectures = []string{"amd64", "arm64"}

type packedArchive struct {
	ocispec.Descriptor
	file string
}

func (a packedArchive) remove() { _ = os.Remove(a.file) }

// packSourceArchive writes a deterministic flat tar+zstd source archive holding
// Files, Generated, and .holon/plan.json (CheckpointPlan).
func packSourceArchive(ctx context.Context, tree *sourceTree, page bool) (archive packedArchive, err error) {
	file, err := os.CreateTemp("", "holon-source-archive-")
	if err != nil {
		return archive, err
	}
	archive.file = file.Name()
	defer func() {
		if err = errors.Join(err, file.Close()); err != nil {
			archive.remove()
		}
	}()

	digester := digest.SHA256.Digester()
	enc, err := zstd.NewWriter(io.MultiWriter(file, digester.Hash()), zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return archive, err
	}
	if err := errors.Join(writeSourceTar(ctx, enc, tree, page), enc.Close()); err != nil {
		return archive, err
	}
	archive.MediaType, archive.Digest = runtimecontract.CheckpointMediaType, digester.Digest()
	archive.Size, err = file.Seek(0, io.SeekCurrent)
	return archive, err
}

func writeSourceTar(ctx context.Context, w io.Writer, tree *sourceTree, page bool) (retErr error) {
	tw := tar.NewWriter(w)
	defer func() { retErr = errors.Join(retErr, tw.Close()) }()

	merged := make(map[string]runtimecontract.FileEntry, len(tree.manifest.Files)+len(tree.manifest.Generated))
	maps.Copy(merged, tree.manifest.Files)
	maps.Copy(merged, tree.manifest.Generated)

	planBytes, err := json.Marshal(runtimecontract.CheckpointPlan{
		Generated: slices.Sorted(maps.Keys(tree.manifest.Generated)),
		Page:      page,
	})
	if err != nil {
		return err
	}

	paths := make([]string, 0, len(merged)+1)
	paths = append(paths, runtimecontract.CheckpointPlanPath)
	for p := range merged {
		paths = append(paths, p)
	}
	tarKey := func(p string) string {
		if e, ok := merged[p]; ok && e.Kind == runtimecontract.KindDir {
			return p + "/"
		}
		return p
	}
	slices.SortFunc(paths, func(a, b string) int { return strings.Compare(tarKey(a), tarKey(b)) })

	epoch := time.Unix(0, 0).UTC()
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == runtimecontract.CheckpointPlanPath {
			if err := tw.WriteHeader(&tar.Header{
				Name: runtimecontract.CheckpointPlanPath, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(planBytes)), ModTime: epoch,
			}); err != nil {
				return err
			}
			if _, err := tw.Write(planBytes); err != nil {
				return err
			}
			continue
		}

		e := merged[p]
		hdr := &tar.Header{Name: p, Mode: int64(e.NormalizedPerm()), ModTime: epoch}
		switch e.Kind {
		case runtimecontract.KindDir:
			hdr.Typeflag, hdr.Name = tar.TypeDir, p+"/"
			err = tw.WriteHeader(hdr)
		case runtimecontract.KindSymlink:
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, e.Target
			err = tw.WriteHeader(hdr)
		case runtimecontract.KindFile:
			hdr.Typeflag, hdr.Size = tar.TypeReg, e.Size
			if err = tw.WriteHeader(hdr); err == nil {
				rc, openErr := tree.openBlob(e.Digest)
				if openErr != nil {
					err = openErr
				} else {
					n, copyErr := io.Copy(tw, io.LimitReader(rc, e.Size))
					err = errors.Join(copyErr, rc.Close())
					if err == nil && n != e.Size {
						err = fmt.Errorf("source file %s changed size while archiving", p)
					}
				}
			}
		default:
			err = fmt.Errorf("unsupported source entry kind %d for %s", e.Kind, p)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (u *imageUpload) pushSourceArchive(ctx context.Context, app string, tree *sourceTree, page bool) (string, error) {
	defer u.output.measure(app, "source upload")()
	archive, err := packSourceArchive(ctx, tree, page)
	if err != nil {
		return "", err
	}
	defer archive.remove()

	key := app + "\x00" + archive.Digest.String()
	if _, pushed := u.pushedBlobs.Load(key); pushed {
		return archive.Digest.String(), nil
	}

	pushCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	err = u.repository(pushCtx, app, func(repository *remote.Repository, _ protocol.UploadGrant) error {
		if exists, err := repository.Blobs().Exists(pushCtx, archive.Descriptor); err == nil && exists {
			return nil
		}
		file, err := os.Open(archive.file)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		return repository.Blobs().Push(pushCtx, archive.Descriptor, file)
	})
	if err != nil {
		return "", fmt.Errorf("upload the source of %s: %w", app, err)
	}
	u.pushedBlobs.Store(key, struct{}{})
	return archive.Digest.String(), nil
}

func (m *Client) postBuild(ctx context.Context, host protocol.Host, spec runtimecontract.BuildSpec) (runtimecontract.BuildResult, error) {
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return runtimecontract.BuildResult{}, err
	}
	var result runtimecontract.BuildResult
	maxReply := int64(3*typegen.MaxContractBytes + maxHTTPBody)
	err = m.sendJSONWithLimits(ctx, host, runtimecontract.BuildsPath, token, 15*time.Minute, maxReply, spec, &result)
	if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
		return result, fmt.Errorf("build %s: %s\n%s", spec.App, failure.Message, strings.TrimSpace(failure.Output))
	} else if err != nil {
		return result, fmt.Errorf("build %s: %w", spec.App, err)
	}
	return result, nil
}

type deployBuilder struct {
	upload  *imageUpload
	snapDir string
	sources map[string]*sourceBuild
	mu      sync.Mutex
}

func (b *deployBuilder) validateSources(ctx context.Context) error {
	for _, name := range slices.Sorted(maps.Keys(b.sources)) {
		src := b.sources[name]
		tree, err := buildSourceTree(ctx, src.root)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := recipe.PlanTree(tree.manifest, tree.openBlob, recipe.Deployment); err != nil {
			return fmt.Errorf("%s: %w; ship it as an image: app", name, err)
		}
	}
	return nil
}

func (b *deployBuilder) extract(ctx context.Context, language, toolingDir, clientsDir string, args []string, stdout io.Writer) error {
	sources := slices.DeleteFunc(slices.Collect(maps.Values(b.sources)), func(s *sourceBuild) bool { return s.app.Path != args[0] })
	src := slices.MinFunc(sources, func(a, b *sourceBuild) int { return strings.Compare(a.app.Name, b.app.Name) })
	defer b.upload.output.measure(src.app.Name, "contract")()

	spec := runtimecontract.BuildSpec{App: src.app.Name, Assemble: false}
	var genRoots []string
	if language == "go" {
		spec.ExtractCatalog = true
		genRoots = []string{clientsDir}
	} else {
		toolingGen, err := os.MkdirTemp("", "holon-contract-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(toolingGen) }()
		if err := os.CopyFS(filepath.Join(toolingGen, ".holon", "tooling"), os.DirFS(filepath.Join(toolingDir, language))); err != nil {
			return err
		}
		genRoots = []string{toolingGen, clientsDir}
		spec.Run = slices.Concat([]string{contractRunners[language].program}, typegen.RunnerCommand(language, path.Join(".holon", "tooling"), "."), []string{"."}, args[1:])
	}

	tree, err := buildSourceTree(ctx, src.root, genRoots...)
	if err != nil {
		return err
	}
	if spec.SourceDigest, err = b.upload.pushSourceArchive(ctx, src.app.Name, tree, false); err != nil {
		return err
	}
	spec.TreeDigest = tree.digest

	res, err := b.upload.manager.postBuild(ctx, b.upload.host, spec)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return &typegen.RunnerError{Status: res.ExitCode, Stderr: cmp.Or(res.Stderr, res.Error, res.Output)}
	}
	if res.Error != "" {
		return fmt.Errorf("build %s: %s\n%s", src.app.Name, res.Error, strings.TrimSpace(res.Output))
	}
	out := cmp.Or(res.Stdout, string(res.Contract))
	if language == "typescript" {
		var served typegen.Served
		if json.Unmarshal([]byte(out), &served) == nil {
			if err := served.CheckNodePackages(src.app.Name); err != nil {
				return err
			}
			if served.Signatures != nil {
				b.mu.Lock()
				for _, s := range sources {
					s.signatures = slices.Clone(served.Signatures)
				}
				b.mu.Unlock()
			}
		}
	}
	_, err = io.WriteString(stdout, out)
	return err
}

func (b *deployBuilder) buildSource(ctx context.Context, src *sourceBuild, prepared *typegen.Prepared, meta *typegen.Metadata) (string, error) {
	app := *src.app
	genDir, err := os.MkdirTemp("", "holon-generated-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(genDir) }()

	if err := prepared.WriteClients(app.Name, genDir); err != nil {
		return "", err
	}
	b.mu.Lock()
	signatures := slices.Clone(src.signatures)
	b.mu.Unlock()
	if len(signatures) > 0 {
		holonDir := filepath.Join(genDir, ".holon")
		if err := errors.Join(os.MkdirAll(holonDir, 0o755), os.WriteFile(filepath.Join(holonDir, "signatures.json"), signatures, 0o644)); err != nil {
			return "", err
		}
	}

	tree, err := buildSourceTree(ctx, src.root, genDir)
	if err != nil {
		return "", err
	}
	plan, err := recipe.PlanTree(tree.manifest, tree.openBlob, recipe.Deployment)
	if err != nil {
		return "", fmt.Errorf("%s: %w", app.Name, err)
	}
	sourceDigest, err := b.upload.pushSourceArchive(ctx, app.Name, tree, true)
	if err != nil {
		return "", err
	}

	spec := runtimecontract.BuildSpec{
		App:           app.Name,
		SourceDigest:  sourceDigest,
		TreeDigest:    tree.digest,
		Page:          true,
		Assemble:      true,
		Architectures: slices.Clone(defaultBuildArchitectures),
	}
	if d := app.resolved.descriptor; d != nil {
		spec.Labels = map[string]string{
			"io.modelcontextprotocol.server.name": d.Name,
			ocispec.AnnotationTitle:               cmp.Or(d.Title, d.Name),
			ocispec.AnnotationVersion:             d.Version,
			ocispec.AnnotationDescription:         d.Description,
			ocispec.AnnotationURL:                 d.WebsiteURL,
			ocispec.AnnotationSource:              d.Repository.URL,
		}
	}
	if meta != nil && len(meta.Requires) > 0 {
		for _, alias := range slices.Sorted(maps.Keys(meta.Requires)) {
			spec.Dependencies = append(spec.Dependencies, runtimecontract.DepContract{
				App:    alias,
				Digest: meta.Requires[alias],
			})
		}
	}
	if checked, language, ok := prepared.CheckEntry(app.Name); ok {
		checkSpec := typegen.CheckSpec{
			Language:  language,
			Entry:     checked,
			Extra:     typegen.HookFiles(src.root, language),
			HasConfig: typegen.IsFile(filepath.Join(src.root, "tsconfig.json")),
		}
		if language == "python" {
			checkSpec.PythonExecutable = ".venv/bin/python"
			if !hasConfiguredMypyPythonVersion(src.root) {
				checkSpec.PythonVersion = plan.PythonVersion
			}
		}
		spec.Run = slices.Concat(contractRunners[language].check, typegen.CheckArgs(checkSpec))
	}

	built := b.upload.output.measure(app.Name, "build")
	res, err := b.upload.manager.postBuild(ctx, b.upload.host, spec)
	built()
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%s does not type-check against its typed contracts:\n%s", app.Name, strings.TrimSpace(res.Stdout+res.Stderr))
	}
	if res.Error != "" {
		return "", fmt.Errorf("build %s: %s\n%s", app.Name, res.Error, strings.TrimSpace(res.Output))
	}
	if res.Image == "" {
		return "", fmt.Errorf("build %s: %w", app.Name, errMalformedResponse)
	}

	return b.upload.push(ctx, app, func(repository *remote.Repository) (ocispec.Descriptor, error) {
		desc, err := repository.Resolve(ctx, res.Image)
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("read the image the build made: %w", err)
		}
		var index ocispec.Index
		switch {
		case ociimage.IsIndexType(desc.MediaType):
			if err := ociimage.FetchJSON(ctx, repository, desc, &index); err != nil {
				return ocispec.Descriptor{}, fmt.Errorf("read the image the build made: %w", err)
			}
			index.Manifests = slices.DeleteFunc(index.Manifests, func(m ocispec.Descriptor) bool {
				return m.ArtifactType == ociimage.ContractMediaType
			})
			if len(index.Manifests) == 0 {
				return ocispec.Descriptor{}, errors.New("read the image the build made: image index has no manifests")
			}
			for i, m := range index.Manifests {
				if m.Platform == nil {
					if index.Manifests[i], err = ociimage.WithPlatform(ctx, repository, m); err != nil {
						return ocispec.Descriptor{}, fmt.Errorf("read the image the build made: %w", err)
					}
				}
			}
		case ociimage.IsManifestType(desc.MediaType):
			manifest, err := ociimage.WithPlatform(ctx, repository, desc)
			if err != nil {
				return ocispec.Descriptor{}, fmt.Errorf("read the image the build made: %w", err)
			}
			index.Manifests = []ocispec.Descriptor{manifest}
		default:
			return ocispec.Descriptor{}, fmt.Errorf("read the image the build made: unsupported media type %q", desc.MediaType)
		}
		if meta != nil {
			return typegen.WriteDocument(ctx, repository, index, meta, prepared.Documents())
		}
		return oras.PushBytes(ctx, repository, ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", index.Manifests, index.Annotations))
	})
}

// inspectExternalDependencies starts a short-lived dev session ONLY for
// undeployed external image/remote dependencies that lack a static OCI
// contract document, reads their live MCP contracts, and tears down the session.
// Source apps never enter this session.
func inspectExternalDependencies(ctx context.Context, options buildOptions, dependencies []protocol.App) (_ map[string]*typegen.Document, unread []error, err error) {
	if len(dependencies) == 0 {
		return nil, nil, nil
	}
	request := protocol.AppsRequest{TTLSeconds: new(int64(inspectSessionSeconds))}
	for _, app := range dependencies {
		app.Requires, app.MayAct, app.Bindings = nil, nil, nil
		request.Apps = append(request.Apps, app)
	}
	var session protocol.SessionResponse
	created := options.output.measure("dependency inspection", "create")
	err = options.manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &session)
	created()
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		err = errors.Join(err, deleteSessionWithTimeout(ctx, options.manager, session.Name, session.UID, time.Minute))
	}()
	if session, err = waitSessionReady(ctx, options.manager, session, options.output); err != nil {
		return nil, nil, err
	}
	docs := make(map[string]*typegen.Document, len(dependencies))
	for _, app := range dependencies {
		doc, readErr := options.manager.appDocument(ctx, session.Name, app.Name)
		if readErr != nil {
			unread = append(unread, fmt.Errorf("%s: %w", app.Name, readErr))
			continue
		}
		docs[app.Name] = doc
	}
	return docs, unread, nil
}

// hasConfiguredMypyPythonVersion reports whether root explicitly configures mypy's
// python_version in mypy.ini, .mypy.ini, pyproject.toml, or setup.cfg.
func hasConfiguredMypyPythonVersion(root string) bool {
	for _, file := range []struct {
		name      string
		needsMypy bool
	}{
		{"mypy.ini", false},
		{".mypy.ini", false},
		{"pyproject.toml", true},
		{"setup.cfg", true},
	} {
		data, err := os.ReadFile(filepath.Join(root, file.name))
		if err != nil {
			continue
		}
		inMypySection := !file.needsMypy
		for rawLine := range strings.SplitSeq(string(data), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			if strings.HasPrefix(line, "[") {
				closeIdx := strings.IndexByte(line, ']')
				if closeIdx < 0 {
					inMypySection = false
					continue
				}
				hdr := strings.Trim(strings.TrimSpace(line[1:closeIdx]), `"'`)
				inMypySection = !file.needsMypy ||
					hdr == "mypy" || strings.HasPrefix(hdr, "mypy-") || strings.HasPrefix(hdr, "mypy.") ||
					hdr == "tool.mypy" || strings.HasPrefix(hdr, "tool.mypy.")
				continue
			}
			if !inMypySection {
				continue
			}
			key, _, ok := strings.Cut(line, "=")
			if !ok {
				key, _, ok = strings.Cut(line, ":")
			}
			if ok && strings.Trim(strings.TrimSpace(key), `"'`) == "python_version" {
				return true
			}
		}
	}
	return false
}
