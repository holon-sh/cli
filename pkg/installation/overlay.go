package installation

import (
	"archive/tar"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"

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
	digest string
}

type digestCache struct {
	mu      sync.RWMutex
	entries map[string]cachedDigest
	limit   int
}

func newDigestCache() *digestCache {
	return &digestCache{entries: map[string]cachedDigest{}, limit: digestCacheLimit}
}

func (c *digestCache) delete(p string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, p)
	c.mu.Unlock()
}

func statKey(info fs.FileInfo) fileStatKey {
	return fileStatKey{size: info.Size(), mode: info.Mode(), mtimeNs: info.ModTime().UnixNano()}
}

func normalizeFileMode(m fs.FileMode) fs.FileMode {
	owner := m.Perm() & 0o700
	return m.Type() | owner | owner>>3&0o050 | owner>>6&0o005
}

type stagedSource struct {
	files   map[string]sourceFile
	fp      string
	fsys    fs.FS
	cleanup func()
}

type regularTarget struct {
	rel, path string
	entry     fs.DirEntry
	info      fs.FileInfo
	digest    string
	cacheable bool
}

func openRegular(p string) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil, errors.Join(cmp.Or(err, errSourceChanged), f.Close())
	}
	return f, fi, nil
}

func hashFile(cache *digestCache, t *regularTarget, cutoff time.Time) error {
	key := statKey(t.info)
	if cache != nil {
		cache.mu.RLock()
		cached, hit := cache.entries[t.path]
		cache.mu.RUnlock()
		if hit && statKey(cached.info) == key && os.SameFile(cached.info, t.info) {
			t.digest = cached.digest
			return nil
		}
	}
	f, fi, err := openRegular(t.path)
	if err != nil {
		return err
	}
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	h := sha256.New()
	_, copyErr := io.CopyBuffer(h, struct{ io.Reader }{f}, *bufPtr)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	t.digest = digest.NewDigest(digest.SHA256, h).String()
	if cache != nil && statKey(fi) == key && os.SameFile(fi, t.info) && !fi.ModTime().After(cutoff) {
		t.info, t.cacheable = fi, true
	}
	return nil
}

func resolveRegulars(ctx context.Context, cache *digestCache, items []regularTarget) error {
	cutoff := time.Now().Add(-racyModWindow)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(1, runtime.GOMAXPROCS(0)))
	for i := range items {
		item := &items[i]
		g.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			info, err := item.entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return errSourceChanged
			}
			item.info = info
			return hashFile(cache, item, cutoff)
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if cache != nil {
		cache.mu.Lock()
		limit := cmp.Or(cache.limit, digestCacheLimit)
		for i := range items {
			if !items[i].cacheable {
				continue
			}
			p := items[i].path
			if _, exists := cache.entries[p]; !exists && len(cache.entries) >= limit {
				for k := range cache.entries {
					delete(cache.entries, k)
					break
				}
			}
			cache.entries[p] = cachedDigest{info: items[i].info, digest: items[i].digest}
		}
		cache.mu.Unlock()
	}
	return nil
}

func stageDevSource(ctx context.Context, app manifestApp, prepared *typegen.Prepared, writeLocal bool, cache *digestCache) (stagedSource, error) {
	if err := checkSourceContext(app, ""); err != nil {
		return stagedSource{}, err
	}
	files, kept, links := map[string]sourceFile{}, map[string]bool{".": true}, map[string]string{}
	var pending []regularTarget
	root, err := typegen.WalkSource(app.Name, app.Path, func(p, rel string, item fs.DirEntry, link string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slash := filepath.ToSlash(rel)
		if slash == "." {
			return nil
		}
		switch {
		case item.IsDir():
			files[slash] = sourceFile{sourceEntry: sourceEntry{mode: fs.ModeDir | 0o755}}
		case link != "":
			fi, err := item.Info()
			if err != nil {
				return err
			}
			files[slash] = sourceFile{sourceEntry{mode: fs.ModeSymlink | 0o755, held: link}, p, fi}
			if slash != dockerignoreName {
				links[slash] = path.Join(path.Dir(slash), filepath.ToSlash(link))
			}
		default:
			pending = append(pending, regularTarget{rel: slash, path: p, entry: item})
		}
		if slash != dockerignoreName {
			kept[slash] = true
			for d := path.Dir(slash); !kept[d]; d = path.Dir(d) {
				kept[d] = true
				files[d] = sourceFile{sourceEntry: sourceEntry{mode: fs.ModeDir | 0o755}}
			}
		}
		return nil
	})
	if err == nil {
		err = resolveRegulars(ctx, cache, pending)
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
	fsys := typegen.NewFilteredFS(root, kept, links)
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
		if err != nil {
			cleanup()
			return stagedSource{}, err
		}
		for rel, f := range clientFiles {
			if f.mode.IsRegular() {
				if err := ctx.Err(); err != nil {
					cleanup()
					return stagedSource{}, err
				}
				cf, err := os.Open(f.path)
				if err != nil {
					cleanup()
					return stagedSource{}, err
				}
				sum, err := digest.SHA256.FromReader(cf)
				if err = errors.Join(err, cf.Close()); err != nil {
					cleanup()
					return stagedSource{}, err
				}
				f.held = sum.String()
			}
			if !f.mode.IsDir() || !files[rel].mode.IsDir() {
				files[rel] = f
			}
		}
	}
	return stagedSource{files, fp, fsys, cleanup}, nil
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
		hdr := &tar.Header{Name: rel, Typeflag: tar.TypeReg, Mode: int64(e.mode.Perm()), ModTime: time.Unix(0, 0)}
		switch {
		case e.mode.IsDir():
			hdr.Typeflag = tar.TypeDir
		case e.mode.Type() == fs.ModeSymlink:
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, e.held
		case e.info != nil:
			hdr.Size = e.info.Size()
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if e.info != nil && e.mode.IsRegular() {
			f, _, err := openRegular(e.path)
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
