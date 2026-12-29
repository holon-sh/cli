package installation

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	dockerignoreName = ".dockerignore"
	digestCacheLimit = 65536
	racyModWindow    = 2 * time.Second
	overlayCopySize  = 32 << 10
	overlayWriteBuf  = 64 << 10
)

var (
	errSourceChanged = errors.New("application source changed while staging")
	overlayNow       = time.Now
	sourceEntryFiles = []string{"server.py", "src/server.py", "server.ts", "src/server.ts", "server.js", "src/server.js", "server.go"}
	typeOnlyMatcher  = sync.OnceValues(func() (*patternmatcher.PatternMatcher, error) { return patternmatcher.New(typegen.TypeOnly) })
	copyBufPool      = sync.Pool{New: func() any { b := make([]byte, overlayCopySize); return &b }}
	zstdEncoderPool  = sync.Pool{
		New: func() any {
			enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
			if err != nil {
				panic(err)
			}
			return enc
		},
	}
	sourceDigests = &fileDigestCache{entries: map[string]cachedDigest{}}
)

type sourceEntry struct {
	mode fs.FileMode
	held string
}

func (e sourceEntry) key() string {
	return "{" + strconv.FormatUint(uint64(e.mode), 10) + " " + e.held + "}"
}

type sourceFile struct {
	sourceEntry
	path string
	info fs.FileInfo
}

type fileStatKey struct {
	dev, ino uint64
	size     int64
	mode     fs.FileMode
	mtimeNs  int64
	ctimeNs  int64
}

type cachedDigest struct {
	stat   fileStatKey
	digest string
}

type fileDigestCache struct {
	mu      sync.RWMutex
	entries map[string]cachedDigest
}

func statKey(info fs.FileInfo) (fileStatKey, time.Time, bool) {
	dev, ino, ctime, ok := fileIdentity(info)
	if !ok {
		return fileStatKey{}, time.Time{}, false
	}
	return fileStatKey{
		dev: dev, ino: ino, size: info.Size(), mode: info.Mode(),
		mtimeNs: info.ModTime().UnixNano(), ctimeNs: ctime.UnixNano(),
	}, ctime, true
}

func (c *fileDigestCache) lookup(p string, key fileStatKey) (string, bool) {
	c.mu.RLock()
	entry, ok := c.entries[p]
	c.mu.RUnlock()
	if ok && entry.stat == key {
		return entry.digest, true
	}
	return "", false
}

func normalizeFileMode(m fs.FileMode) fs.FileMode {
	owner := m.Perm() & 0o700
	return m.Type() | owner | owner>>3&0o050 | owner>>6&0o005
}

type syntheticDirInfo string

func (d syntheticDirInfo) Name() string       { return string(d) }
func (d syntheticDirInfo) Size() int64        { return 0 }
func (d syntheticDirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (d syntheticDirInfo) ModTime() time.Time { return time.Time{} }
func (d syntheticDirInfo) IsDir() bool        { return true }
func (d syntheticDirInfo) Sys() any           { return nil }

func ensureParentDirs(files map[string]sourceFile, rel string) {
	for dir := path.Dir(rel); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if _, exists := files[dir]; exists {
			return
		}
		files[dir] = sourceFile{
			sourceEntry: sourceEntry{mode: fs.ModeDir | 0o755},
			info:        syntheticDirInfo(path.Base(dir)),
		}
	}
}

type stagedSource struct {
	files   map[string]sourceFile
	fp      string
	fsys    *stagedFS
	cleanup func()
}

type regularTarget struct {
	rel       string
	path      string
	entry     fs.DirEntry
	info      fs.FileInfo
	digest    string
	cacheStat fileStatKey
	cacheable bool
}

type readerOnly struct{ io.Reader }

func hashFile(t *regularTarget, cutoff time.Time, h hash.Hash, buf []byte) error {
	key, _, keyOK := statKey(t.info)
	if keyOK {
		if sum, hit := sourceDigests.lookup(t.path, key); hit {
			t.digest = sum
			return nil
		}
	}
	f, err := os.Open(t.path)
	if err != nil {
		return err
	}
	fi, statErr := f.Stat()
	if statErr == nil {
		h.Reset()
		if _, copyErr := io.CopyBuffer(h, readerOnly{f}, buf); copyErr != nil {
			statErr = copyErr
		} else {
			t.digest = digest.NewDigest(digest.SHA256, h).String()
		}
	}
	if err := errors.Join(statErr, f.Close()); err != nil {
		return err
	}
	if keyOK {
		if fKey, fCtime, fOK := statKey(fi); fOK && fKey == key && !fi.ModTime().After(cutoff) && !fCtime.After(cutoff) {
			t.cacheStat, t.cacheable = fKey, true
		}
	}
	return nil
}

func resolveRegulars(ctx context.Context, items []regularTarget) error {
	if len(items) == 0 {
		return nil
	}
	cutoff := overlayNow().Add(-racyModWindow)
	workers := 1
	if len(items) > 16 {
		workers = min(len(items), max(1, runtime.GOMAXPROCS(0)))
	}
	var next atomic.Int64
	var errOnce sync.Once
	var firstErr error
	recordErr := func(err error) {
		if errors.Is(err, fs.ErrNotExist) {
			err = errSourceChanged
		}
		errOnce.Do(func() { firstErr = err })
	}
	runWorker := func() {
		bufPtr := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(bufPtr)
		buf, h := *bufPtr, sha256.New()
		for {
			if ctx.Err() != nil {
				recordErr(ctx.Err())
				return
			}
			i := int(next.Add(1) - 1)
			if i >= len(items) {
				return
			}
			item := &items[i]
			if item.info == nil {
				info, err := item.entry.Info()
				if err != nil {
					recordErr(err)
					return
				}
				if !info.Mode().IsRegular() {
					recordErr(errSourceChanged)
					return
				}
				item.info = info
			}
			if err := hashFile(item, cutoff, h, buf); err != nil {
				recordErr(err)
				return
			}
		}
	}
	if workers == 1 {
		runWorker()
	} else {
		var wg sync.WaitGroup
		for range workers {
			wg.Go(runWorker)
		}
		wg.Wait()
	}
	if firstErr != nil {
		return firstErr
	}
	stored := 0
	for i := range items {
		if items[i].cacheable {
			stored++
		}
	}
	if stored > 0 {
		sourceDigests.mu.Lock()
		if len(sourceDigests.entries)+stored > digestCacheLimit {
			clear(sourceDigests.entries)
		}
		for i := range items {
			if items[i].cacheable {
				sourceDigests.entries[items[i].path] = cachedDigest{stat: items[i].cacheStat, digest: items[i].digest}
			}
		}
		sourceDigests.mu.Unlock()
	}
	return nil
}

func stageDevSource(ctx context.Context, app manifestApp, prepared *typegen.Prepared, writeLocal bool) (stagedSource, error) {
	for attempt := range 2 {
		staged, err := stageDevSourceOnce(ctx, app, prepared, writeLocal)
		if !errors.Is(err, errSourceChanged) || attempt == 1 {
			return staged, err
		}
	}
	return stagedSource{}, errSourceChanged
}

func stageDevSourceOnce(ctx context.Context, app manifestApp, prepared *typegen.Prepared, writeLocal bool) (stagedSource, error) {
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
		if walkErr != nil {
			return walkErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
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
			files[slash] = sourceFile{sourceEntry: sourceEntry{mode: fs.ModeDir | 0o755}, path: p, info: fi}
			ensureParentDirs(files, slash)
			return nil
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
			files[slash] = sourceFile{sourceEntry: sourceEntry{mode: fs.ModeSymlink | 0o755, held: link}, path: p, info: fi}
			ensureParentDirs(files, slash)
			return nil
		case !mode.IsRegular():
			return fmt.Errorf("unsupported source entry: %s", rel)
		default:
			pending = append(pending, regularTarget{rel: slash, path: p, entry: item})
			ensureParentDirs(files, slash)
			return nil
		}
	})
	if err != nil {
		return stagedSource{}, err
	}
	if err := resolveRegulars(ctx, pending); err != nil {
		return stagedSource{}, err
	}
	for i := range pending {
		item := &pending[i]
		files[item.rel] = sourceFile{
			sourceEntry: sourceEntry{mode: normalizeFileMode(item.info.Mode()), held: item.digest},
			path:        item.path,
			info:        item.info,
		}
	}
	fpHash := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if f := files[rel]; !f.mode.IsDir() {
			_, _ = fmt.Fprintf(fpHash, "%s\x00%d\x00%d\x00%s\x00", rel, f.info.Mode(), f.info.Size(), f.held)
		}
	}
	delete(files, dockerignoreName)
	fp := hex.EncodeToString(fpHash.Sum(nil))
	cleanup := func() {}
	if prepared != nil {
		clientsDir, err := os.MkdirTemp("", "holon-clients-")
		if err != nil {
			return stagedSource{}, err
		}
		cleanup = func() { _ = os.RemoveAll(clientsDir) }
		if err := prepared.WriteClients(app.Name, clientsDir); err != nil {
			cleanup()
			return stagedSource{}, err
		}
		if writeLocal {
			if err := prepared.Write(io.Discard); err != nil {
				cleanup()
				return stagedSource{}, err
			}
		}
		fp += fmt.Sprint(prepared.Metadata()[app.Name].Requires)
		clientFiles, err := listSource(clientsDir)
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
	return stagedSource{files: files, fp: fp, fsys: newStagedFS(files), cleanup: cleanup}, nil
}

type stagedFS struct {
	files    map[string]sourceFile
	children map[string][]string
}

func newStagedFS(files map[string]sourceFile) *stagedFS {
	children := make(map[string][]string)
	for rel := range files {
		dir := path.Dir(rel)
		children[dir] = append(children[dir], rel)
	}
	for _, list := range children {
		slices.Sort(list)
	}
	return &stagedFS{files: files, children: children}
}

func (f *stagedFS) resolve(name string) (string, sourceFile, bool) {
	cur := name
	for range 40 {
		if cur == "." {
			return ".", sourceFile{sourceEntry: sourceEntry{mode: fs.ModeDir | 0o755}, info: syntheticDirInfo(".")}, true
		}
		if e, ok := f.files[cur]; ok && e.mode.Type() != fs.ModeSymlink {
			return cur, e, true
		}
		parts := strings.Split(cur, "/")
		followed := false
		for i := 1; i <= len(parts); i++ {
			prefix := strings.Join(parts[:i], "/")
			e, ok := f.files[prefix]
			if !ok || e.mode.Type() != fs.ModeSymlink {
				continue
			}
			target := path.Clean(path.Join(path.Dir(prefix), filepath.ToSlash(e.held)))
			if i < len(parts) {
				target = path.Clean(path.Join(target, strings.Join(parts[i:], "/")))
			}
			cur, followed = target, true
			break
		}
		if !followed {
			return "", sourceFile{}, false
		}
	}
	return "", sourceFile{}, false
}

func (f *stagedFS) lookup(op, name string) (string, sourceFile, error) {
	if !fs.ValidPath(name) {
		return "", sourceFile{}, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	resolved, e, ok := f.resolve(name)
	if !ok {
		return "", sourceFile{}, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return resolved, e, nil
}

func (f *stagedFS) Open(name string) (fs.File, error) {
	resolved, e, err := f.lookup("open", name)
	if err != nil {
		return nil, err
	}
	if e.mode.IsDir() {
		return stagedDir{name: resolved, info: e.info}, nil
	}
	return os.Open(e.path)
}

func (f *stagedFS) Stat(name string) (fs.FileInfo, error) {
	_, e, err := f.lookup("stat", name)
	return e.info, err
}

func (f *stagedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	resolved, e, err := f.lookup("readdir", name)
	if err != nil {
		return nil, err
	}
	if !e.mode.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	kids := f.children[resolved]
	entries := make([]fs.DirEntry, len(kids))
	for i, child := range kids {
		entries[i] = fs.FileInfoToDirEntry(f.files[child].info)
	}
	return entries, nil
}

type stagedDir struct {
	name string
	info fs.FileInfo
}

func (d stagedDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d stagedDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.name, Err: fs.ErrInvalid}
}
func (d stagedDir) Close() error { return nil }

func readStagedPackageJSON(fsys *stagedFS) (manifest typegen.PackageJSON, err error) {
	data, err := fs.ReadFile(fsys, "package.json")
	if errors.Is(err, fs.ErrNotExist) {
		return manifest, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &manifest)
	}
	return manifest, err
}

func checkStagedEntry(app manifestApp, fsys *stagedFS) error {
	var entry string
	for _, name := range sourceEntryFiles {
		e, ok := fsys.files[name]
		if !ok {
			continue
		}
		if !e.info.Mode().IsRegular() {
			return fmt.Errorf("server entry must be a regular file: %s", filepath.Join(app.Path, filepath.FromSlash(name)))
		}
		if entry != "" {
			return fmt.Errorf("keep exactly one server entry (found %s and %s)", entry, name)
		}
		entry = name
	}
	refused := entry == "" || app.resolved.stdio
	if ext := path.Ext(entry); !refused && (ext == ".ts" || ext == ".js") {
		pkg, err := readStagedPackageJSON(fsys)
		if err != nil {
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
	var pageMatcher *patternmatcher.PatternMatcher
	if len(page) > 0 {
		if pageMatcher, err = patternmatcher.New(page); err != nil {
			return "", "", err
		}
	}
	typeMatcher, err := typeOnlyMatcher()
	if err != nil {
		return "", "", err
	}
	digests := [2]digest.Digester{digest.SHA256.Digester(), digest.SHA256.Digester()}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		skip, sErr := typeMatcher.MatchesOrParentMatches(name)
		var inPage bool
		var mErr error
		if !skip && pageMatcher != nil {
			inPage, mErr = pageMatcher.MatchesOrParentMatches(name)
		}
		if err = cmp.Or(sErr, mErr); err != nil {
			return "", "", err
		}
		if !skip {
			idx := 0
			if inPage {
				idx = 1
			}
			_, _ = fmt.Fprintf(digests[idx].Hash(), "%q %v %q\n", name, files[name].mode, files[name].held)
		}
	}
	return digests[0].Digest().String(), digests[1].Digest().String(), nil
}

func writeStableTar(ctx context.Context, w io.Writer, files map[string]sourceFile) error {
	tw := tar.NewWriter(w)
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr
	var verifyHash hash.Hash
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := files[rel]
		if e.info == nil {
			if err := tw.WriteHeader(&tar.Header{Name: rel, Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}); err != nil {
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
		if !e.info.Mode().IsRegular() {
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			continue
		}
		f, err := os.Open(e.path)
		if err != nil {
			if e.held != "" && errors.Is(err, fs.ErrNotExist) {
				return errSourceChanged
			}
			return err
		}
		if e.held != "" {
			fi, statErr := f.Stat()
			if statErr != nil || fi.Size() != e.info.Size() {
				_ = f.Close()
				if statErr != nil {
					return statErr
				}
				return errSourceChanged
			}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			return err
		}
		var dst io.Writer = tw
		if e.held != "" {
			if verifyHash == nil {
				verifyHash = sha256.New()
			} else {
				verifyHash.Reset()
			}
			dst = io.MultiWriter(tw, verifyHash)
		}
		written, copyErr := io.CopyBuffer(dst, readerOnly{f}, buf)
		closeErr := f.Close()
		if e.held != "" && (errors.Is(copyErr, tar.ErrWriteTooLong) || (copyErr == nil && written != e.info.Size())) {
			return errSourceChanged
		}
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		if e.held != "" && digest.NewDigest(digest.SHA256, verifyHash).String() != e.held {
			return errSourceChanged
		}
	}
	return tw.Close()
}

type packedOverlay struct {
	ocispec.Descriptor
	file string
	data []byte
}

func (o packedOverlay) remove() {
	if o.file != "" {
		_ = os.Remove(o.file)
	}
}

type overlaySink struct {
	limit    int64
	size     int64
	buf      bytes.Buffer
	file     *os.File
	bw       *bufio.Writer
	digester digest.Digester
}

func (s *overlaySink) Write(p []byte) (int, error) {
	_, _ = s.digester.Hash().Write(p)
	if s.file == nil {
		if s.limit > 0 && s.size+int64(len(p)) <= s.limit {
			_, _ = s.buf.Write(p)
			s.size += int64(len(p))
			return len(p), nil
		}
		file, err := os.CreateTemp("", "holon-overlay-")
		if err != nil {
			return 0, err
		}
		s.file = file
		s.bw = bufio.NewWriterSize(file, overlayWriteBuf)
		if s.buf.Len() > 0 {
			if _, err := s.bw.Write(s.buf.Bytes()); err != nil {
				return 0, err
			}
			s.buf.Reset()
		}
	}
	n, err := s.bw.Write(p)
	s.size += int64(n)
	return n, err
}

func (s *overlaySink) finish(err error) (packedOverlay, error) {
	var overlay packedOverlay
	if s.file != nil {
		overlay.file = s.file.Name()
		if err == nil {
			err = s.bw.Flush()
		}
		err = errors.Join(err, s.file.Close())
	}
	if err != nil {
		overlay.remove()
		return packedOverlay{}, err
	}
	overlay.MediaType = runtimecontract.OverlayMediaType
	overlay.Digest = s.digester.Digest()
	overlay.Size = s.size
	if s.file == nil {
		overlay.data = s.buf.Bytes()
	}
	return overlay, nil
}

func packOverlay(ctx context.Context, files map[string]sourceFile) (packedOverlay, error) {
	return packOverlayLimit(ctx, files, 0)
}

func packOverlayLimit(ctx context.Context, files map[string]sourceFile, inlineLimit int64) (packedOverlay, error) {
	sink := &overlaySink{limit: inlineLimit, digester: digest.SHA256.Digester()}
	enc := zstdEncoderPool.Get().(*zstd.Encoder)
	enc.Reset(sink)
	err := errors.Join(writeStableTar(ctx, enc, files), enc.Close())
	if err == nil {
		enc.Reset(nil)
		zstdEncoderPool.Put(enc)
	}
	return sink.finish(err)
}
