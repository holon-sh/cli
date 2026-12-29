package installation

import (
	"archive/tar"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	dockerignoreName = ".dockerignore"
	digestCacheLimit = 65536
	racyModWindow    = 2 * time.Second
)

var (
	errSourceChanged = errors.New("application source changed while staging")
	overlayNow       = time.Now
	sourceEntryFiles = []string{"server.py", "src/server.py", "server.ts", "src/server.ts", "server.js", "src/server.js", "server.go"}
	typeOnlyMatcher  = sync.OnceValues(func() (*patternmatcher.PatternMatcher, error) { return patternmatcher.New(typegen.TypeOnly) })
	copyBufPool      = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}
	zstdEncoderPool  = sync.Pool{
		New: func() any {
			enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
			if err != nil {
				panic(err)
			}
			return enc
		},
	}
	sourceDigests = struct {
		mu      sync.RWMutex
		entries map[string]cachedDigest
	}{entries: map[string]cachedDigest{}}
)

type sourceEntry struct {
	mode fs.FileMode
	held string
}

type sourceFile struct {
	sourceEntry
	path string
	info fs.FileInfo
}

type fileStatKey struct {
	size    int64
	mode    fs.FileMode
	mtimeNs int64
}

type cachedDigest struct {
	info   fs.FileInfo
	stat   fileStatKey
	digest string
}

func invalidateDigest(p string) {
	sourceDigests.mu.Lock()
	delete(sourceDigests.entries, p)
	sourceDigests.mu.Unlock()
}

func statKey(info fs.FileInfo) fileStatKey {
	return fileStatKey{size: info.Size(), mode: info.Mode(), mtimeNs: info.ModTime().UnixNano()}
}

func normalizeFileMode(m fs.FileMode) fs.FileMode {
	owner := m.Perm() & 0o700
	return m.Type() | owner | owner>>3&0o050 | owner>>6&0o005
}

func ensureParentDirs(files map[string]sourceFile, rel string) {
	for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if _, exists := files[dir]; exists {
			return
		}
		files[dir] = sourceFile{sourceEntry: sourceEntry{mode: fs.ModeDir | 0o755}}
	}
}

type stagedSource struct {
	files   map[string]sourceFile
	fp      string
	fsys    stagedFS
	cleanup func()
}

type regularTarget struct {
	rel, path string
	entry     fs.DirEntry
	info      fs.FileInfo
	digest    string
	cacheInfo fs.FileInfo
	cacheStat fileStatKey
	cacheable bool
}

func hashFile(t *regularTarget, cutoff time.Time) error {
	key := statKey(t.info)
	sourceDigests.mu.RLock()
	cached, hit := sourceDigests.entries[t.path]
	sourceDigests.mu.RUnlock()
	if hit && cached.stat == key && os.SameFile(cached.info, t.info) {
		t.digest = cached.digest
		return nil
	}
	f, err := os.Open(t.path)
	if err != nil {
		return err
	}
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	fi, statErr := f.Stat()
	if statErr == nil {
		h := sha256.New()
		if _, statErr = io.CopyBuffer(h, struct{ io.Reader }{f}, *bufPtr); statErr == nil {
			t.digest = digest.NewDigest(digest.SHA256, h).String()
		}
	}
	if err := errors.Join(statErr, f.Close()); err != nil {
		return err
	}
	if fKey := statKey(fi); fKey == key && os.SameFile(fi, t.info) && !fi.ModTime().After(cutoff) {
		t.cacheInfo, t.cacheStat, t.cacheable = fi, fKey, true
	}
	return nil
}

func resolveRegulars(ctx context.Context, items []regularTarget) error {
	cutoff := overlayNow().Add(-racyModWindow)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(1, runtime.GOMAXPROCS(0)))
	for i := range items {
		item := &items[i]
		g.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			if item.info == nil {
				info, err := item.entry.Info()
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return errSourceChanged
				}
				item.info = info
			}
			return hashFile(item, cutoff)
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if !slices.ContainsFunc(items, func(t regularTarget) bool { return t.cacheable }) {
		return nil
	}
	sourceDigests.mu.Lock()
	if len(sourceDigests.entries)+len(items) > digestCacheLimit {
		clear(sourceDigests.entries)
	}
	for i := range items {
		if items[i].cacheable {
			sourceDigests.entries[items[i].path] = cachedDigest{info: items[i].cacheInfo, stat: items[i].cacheStat, digest: items[i].digest}
		}
	}
	sourceDigests.mu.Unlock()
	return nil
}

func stageDevSource(ctx context.Context, app manifestApp, prepared *typegen.Prepared, writeLocal bool) (stagedSource, error) {
	dir, err := clientConfigDir("")
	if err != nil {
		return stagedSource{}, err
	}
	if clientutil.PathInside(filepath.Join(dir, "tls"), app.Path) {
		return stagedSource{}, fmt.Errorf("build context for %s must not contain Holon's certificate authority directory", app.Name)
	}
	info, err := os.Lstat(app.Path)
	if err != nil {
		return stagedSource{}, fmt.Errorf("build context for %s: %w", app.Name, err)
	}
	if !info.IsDir() {
		return stagedSource{}, fmt.Errorf("build context for %s must be a real directory", app.Name)
	}
	root, err := filepath.EvalSymlinks(app.Path)
	if err != nil {
		return stagedSource{}, err
	}
	rules, err := typegen.ReadSourceRules(root)
	if err != nil {
		return stagedSource{}, err
	}
	files := map[string]sourceFile{}
	var pending []regularTarget
	err = filepath.WalkDir(root, func(p string, item fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return cmp.Or(walkErr, ctx.Err())
		}
		ignored, below, err := rules.Ignored(p, item.IsDir())
		if err != nil {
			return err
		}
		if ignored {
			if item.IsDir() && below {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		slash := filepath.ToSlash(rel)
		if slash == "." {
			return nil
		}
		switch mode := item.Type(); {
		case item.IsDir():
			fi, err := item.Info()
			if err != nil {
				return err
			}
			files[slash] = sourceFile{sourceEntry{mode: fs.ModeDir | 0o755}, p, fi}
		case mode&os.ModeSymlink != 0:
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				return err
			}
			if !clientutil.PathInside(resolved, root) {
				return fmt.Errorf("source symlink escapes application: %s", rel)
			}
			linked, err := os.Stat(resolved)
			if err != nil {
				return err
			}
			if excluded, _, err := rules.Ignored(resolved, linked.IsDir()); err != nil {
				return err
			} else if excluded {
				return fmt.Errorf("source symlink targets an excluded file: %s", rel)
			}
			link, _ := filepath.Rel(filepath.Dir(p), resolved)
			fi, err := item.Info()
			if err != nil {
				return err
			}
			files[slash] = sourceFile{sourceEntry{mode: fs.ModeSymlink | 0o755, held: link}, p, fi}
		case !mode.IsRegular():
			return fmt.Errorf("unsupported source entry: %s", rel)
		default:
			pending = append(pending, regularTarget{rel: slash, path: p, entry: item})
		}
		ensureParentDirs(files, slash)
		return nil
	})
	if err == nil {
		err = resolveRegulars(ctx, pending)
	}
	if err != nil {
		return stagedSource{}, err
	}
	for i := range pending {
		item := &pending[i]
		files[item.rel] = sourceFile{sourceEntry{normalizeFileMode(item.info.Mode()), item.digest}, item.path, item.info}
	}
	fpHash := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if f := files[rel]; !f.mode.IsDir() {
			_, _ = fmt.Fprintf(fpHash, "%s\x00%d\x00%d\x00%s\x00", rel, f.info.Mode(), f.info.Size(), f.held)
		}
	}
	delete(files, dockerignoreName)
	fp, cleanup := hex.EncodeToString(fpHash.Sum(nil)), func() {}
	if prepared != nil {
		clientsDir, err := os.MkdirTemp("", "holon-clients-")
		if err != nil {
			return stagedSource{}, err
		}
		cleanup = func() { _ = os.RemoveAll(clientsDir) }
		err = prepared.WriteClients(app.Name, clientsDir)
		if err == nil && writeLocal {
			err = prepared.Write(io.Discard)
		}
		fp += fmt.Sprint(prepared.Metadata()[app.Name].Requires)
		var clientFiles map[string]sourceFile
		if err == nil {
			clientFiles, err = listSource(clientsDir)
		}
		if err == nil {
			err = digestFiles(ctx, clientFiles)
		}
		if err != nil {
			cleanup()
			return stagedSource{}, err
		}
		for rel, f := range clientFiles {
			if existing, ok := files[rel]; !f.mode.IsDir() || !ok || !existing.mode.IsDir() {
				files[rel] = f
			}
			ensureParentDirs(files, rel)
		}
	}
	return stagedSource{files, fp, stagedFS{root, os.DirFS(root).(fs.ReadLinkFS), files}, cleanup}, nil
}

type stagedFS struct {
	root  string
	fsys  fs.ReadLinkFS
	files map[string]sourceFile
}

func (f stagedFS) has(name string) bool {
	if name == "." {
		return true
	}
	if _, ok := f.files[name]; ok {
		return true
	}
	dir := path.Dir(name)
	if dir == "." || !f.has(dir) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(f.root, filepath.FromSlash(dir)))
	rel, relErr := filepath.Rel(f.root, resolved)
	_, ok := f.files[path.Join(filepath.ToSlash(rel), path.Base(name))]
	return err == nil && relErr == nil && filepath.IsLocal(rel) && ok
}

func (f stagedFS) Open(name string) (fs.File, error) {
	if !f.has(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return f.fsys.Open(name)
}

func (f stagedFS) Lstat(name string) (fs.FileInfo, error) {
	if !f.has(name) {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrNotExist}
	}
	return f.fsys.Lstat(name)
}

func (f stagedFS) ReadLink(name string) (string, error) {
	if !f.has(name) {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrNotExist}
	}
	return f.fsys.ReadLink(name)
}

func (f stagedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !f.has(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries, err := fs.ReadDir(f.fsys, name)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return !f.has(path.Join(name, e.Name())) }), nil
}

func checkStagedEntry(app manifestApp, fsys stagedFS) error {
	var entry string
	for _, name := range sourceEntryFiles {
		info, err := fs.Lstat(fsys, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("server entry must be a regular file: %s", filepath.Join(app.Path, filepath.FromSlash(name)))
		}
		if entry != "" {
			return fmt.Errorf("keep exactly one server entry (found %s and %s)", entry, name)
		}
		entry = name
	}
	refused := entry == "" || app.resolved.stdio
	if ext := path.Ext(entry); !refused && (ext == ".ts" || ext == ".js") {
		var pkg typegen.PackageJSON
		if data, err := fs.ReadFile(fsys, "package.json"); err == nil {
			if err := json.Unmarshal(data, &pkg); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		refused = pkg.Launches()
	}
	if refused {
		return fmt.Errorf("%s: holon dev and holon deploy run an app from a server.go, server.py, server.ts or server.js entry; ship it as an image: app", app.Name)
	}
	return nil
}

func listSource(roots ...string) (map[string]sourceFile, error) {
	files := map[string]sourceFile{}
	for _, root := range roots {
		if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if rel = filepath.ToSlash(rel); rel == "." || files[rel].info != nil {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			mode := normalizeFileMode(info.Mode())
			file := sourceFile{sourceEntry{mode: mode}, p, info}
			if mode.Type() == fs.ModeSymlink {
				file.held, err = os.Readlink(p)
			}
			files[rel] = file
			return err
		}); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func digestFiles(ctx context.Context, files map[string]sourceFile) error {
	var items []regularTarget
	for name, file := range files {
		if file.mode.IsRegular() {
			items = append(items, regularTarget{rel: name, path: file.path, info: file.info})
		}
	}
	if err := resolveRegulars(ctx, items); err != nil {
		return err
	}
	for i := range items {
		f := files[items[i].rel]
		f.held = items[i].digest
		files[items[i].rel] = f
	}
	return nil
}

func digestSource(files map[string]sourceFile, page []string) (app, pageFiles string, err error) {
	pageMatcher, pErr := patternmatcher.New(page)
	typeMatcher, tErr := typeOnlyMatcher()
	if err = cmp.Or(pErr, tErr); err != nil {
		return "", "", err
	}
	digests := map[bool]digest.Digester{false: digest.SHA256.Digester(), true: digest.SHA256.Digester()}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		skip, sErr := typeMatcher.MatchesOrParentMatches(name)
		inPage, mErr := pageMatcher.MatchesOrParentMatches(name)
		if err = cmp.Or(sErr, mErr); err != nil {
			return "", "", err
		}
		if !skip {
			_, _ = fmt.Fprintf(digests[inPage].Hash(), "%q %v %q\n", name, files[name].mode, files[name].held)
		}
	}
	return digests[false].Digest().String(), digests[true].Digest().String(), nil
}

func writeStableTar(ctx context.Context, w io.Writer, files map[string]sourceFile) error {
	tw := tar.NewWriter(w)
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	verifyHash := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := files[rel]
		if e.info == nil {
			hdr := &tar.Header{Name: rel, Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}
			if e.mode.IsDir() {
				hdr.Typeflag, hdr.Mode = tar.TypeDir, int64(e.mode.Perm())
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			continue
		}
		hdr, err := tar.FileInfoHeader(e.info, e.held)
		if err != nil {
			return err
		}
		hdr.Name, hdr.Mode, hdr.ModTime = rel, int64(e.mode.Perm()), time.Unix(0, 0)
		hdr.AccessTime, hdr.ChangeTime, hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname, hdr.PAXRecords = time.Time{}, time.Time{}, 0, 0, "", "", nil
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if e.info.Mode().IsRegular() {
			f, err := os.Open(e.path)
			if err != nil {
				return err
			}
			var dst io.Writer = tw
			if e.held != "" {
				verifyHash.Reset()
				dst = io.MultiWriter(tw, verifyHash)
			}
			_, copyErr := io.CopyBuffer(dst, struct{ io.Reader }{f}, *bufPtr)
			if err := errors.Join(copyErr, f.Close()); err != nil {
				return err
			}
			if e.held != "" && digest.NewDigest(digest.SHA256, verifyHash).String() != e.held {
				return errSourceChanged
			}
		}
	}
	return tw.Close()
}

type packedOverlay struct {
	ocispec.Descriptor
	file string
}

func (o packedOverlay) remove() { _ = os.Remove(o.file) }

func packOverlay(ctx context.Context, files map[string]sourceFile) (overlay packedOverlay, err error) {
	file, err := os.CreateTemp("", "holon-overlay-")
	if err != nil {
		return overlay, err
	}
	overlay.file = file.Name()
	defer func() {
		if err = errors.Join(err, file.Close()); err != nil {
			overlay.remove()
		}
	}()
	digester := digest.SHA256.Digester()
	enc := zstdEncoderPool.Get().(*zstd.Encoder)
	enc.Reset(io.MultiWriter(file, digester.Hash()))
	err = errors.Join(writeStableTar(ctx, enc, files), enc.Close())
	if err == nil {
		enc.Reset(nil)
		zstdEncoderPool.Put(enc)
	}
	if err != nil {
		return overlay, err
	}
	overlay.MediaType, overlay.Digest = runtimecontract.OverlayMediaType, digester.Digest()
	overlay.Size, err = file.Seek(0, io.SeekCurrent)
	return overlay, err
}
