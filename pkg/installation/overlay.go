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
	zstdEncoderPool  = sync.Pool{New: func() any {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			panic(err)
		}
		return enc
	}}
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

type cachedDigest struct {
	info   fs.FileInfo
	digest string
}

type digestCache struct {
	mu      sync.RWMutex
	entries map[string]cachedDigest
	gen     uint64
}

func (c *digestCache) delete(p string) {
	c.mu.Lock()
	c.gen++
	delete(c.entries, p)
	c.mu.Unlock()
}

func (c *digestCache) reset() {
	c.mu.Lock()
	c.gen++
	clear(c.entries)
	c.mu.Unlock()
}

func sameFileState(a, b fs.FileInfo) bool {
	return a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

func normalizeFileMode(m fs.FileMode) fs.FileMode {
	owner := m.Perm() & 0o700
	return m.Type() | owner | owner>>3&0o050 | owner>>6&0o005
}

func copyRegular(dst io.Writer, p string, buf []byte) (fs.FileInfo, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, errors.Join(cmp.Or(err, errSourceChanged), f.Close())
	}
	_, copyErr := io.CopyBuffer(dst, struct{ io.Reader }{f}, buf)
	return fi, errors.Join(copyErr, f.Close())
}

func hashRegular(p string) (fs.FileInfo, string, error) {
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	h := sha256.New()
	fi, err := copyRegular(h, p, *bufPtr)
	if err != nil {
		return nil, "", err
	}
	return fi, digest.NewDigest(digest.SHA256, h).String(), nil
}

type stagedSource struct {
	files      map[string]sourceFile
	fp         string
	fsys       fs.FS
	clientsDir string
}

func (s stagedSource) close() { _ = os.RemoveAll(s.clientsDir) }

type pendingFile struct {
	rel, path string
	entry     fs.DirEntry
	info      fs.FileInfo
	digest    string
	cacheable bool
}

func resolveRegulars(ctx context.Context, cache *digestCache, items []pendingFile) error {
	cutoff := time.Now().Add(-racyModWindow)
	cache.mu.RLock()
	gen := cache.gen
	cache.mu.RUnlock()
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
			cache.mu.RLock()
			cached, hit := cache.entries[item.path]
			cache.mu.RUnlock()
			if hit && sameFileState(cached.info, info) {
				item.digest = cached.digest
				return nil
			}
			fi, sum, err := hashRegular(item.path)
			if err != nil {
				return err
			}
			item.digest = sum
			if sameFileState(fi, info) && !fi.ModTime().After(cutoff) {
				item.info, item.cacheable = fi, true
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.gen != gen {
		return nil
	}
	if cache.entries == nil {
		cache.entries = make(map[string]cachedDigest, min(len(items), digestCacheLimit))
	}
	for i := range items {
		if !items[i].cacheable {
			continue
		}
		p := items[i].path
		if _, exists := cache.entries[p]; !exists && len(cache.entries) >= digestCacheLimit {
			for k := range cache.entries {
				delete(cache.entries, k)
				break
			}
		}
		cache.entries[p] = cachedDigest{info: items[i].info, digest: items[i].digest}
	}
	return nil
}

func stageDevSource(ctx context.Context, app manifestApp, prepared *typegen.Prepared, writeLocal bool, cache *digestCache) (staged stagedSource, err error) {
	if err = checkSourceContext(app, ""); err != nil {
		return staged, err
	}
	files := map[string]sourceFile{}
	var pending []pendingFile
	fsys, err := typegen.WalkSource(app.Name, app.Path, func(p, rel string, item fs.DirEntry, link string) error {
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
		default:
			pending = append(pending, pendingFile{rel: slash, path: p, entry: item})
		}
		for d := path.Dir(slash); d != "." && !files[d].mode.IsDir(); d = path.Dir(d) {
			files[d] = sourceFile{sourceEntry: sourceEntry{mode: fs.ModeDir | 0o755}}
		}
		return nil
	})
	if err == nil {
		err = resolveRegulars(ctx, cache, pending)
	}
	if err != nil {
		return staged, err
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
	staged = stagedSource{files: files, fp: hex.EncodeToString(fpHash.Sum(nil)), fsys: fsys}
	if prepared == nil {
		return staged, nil
	}
	staged.clientsDir, err = os.MkdirTemp("", "holon-clients-")
	if err != nil {
		return stagedSource{}, err
	}
	defer func() {
		if err != nil {
			staged.close()
			staged = stagedSource{}
		}
	}()
	if err = prepared.WriteClients(app.Name, staged.clientsDir); err == nil && writeLocal {
		err = prepared.Write(io.Discard)
	}
	staged.fp += fmt.Sprint(prepared.Metadata()[app.Name].Requires)
	var clientFiles map[string]sourceFile
	if err == nil {
		clientFiles, err = listSource(staged.clientsDir)
	}
	if err != nil {
		return staged, err
	}
	for rel, f := range clientFiles {
		if f.mode.IsRegular() {
			if err = ctx.Err(); err != nil {
				return staged, err
			}
			if _, f.held, err = hashRegular(f.path); err != nil {
				return staged, err
			}
		}
		if !f.mode.IsDir() || !files[rel].mode.IsDir() {
			files[rel] = f
		}
	}
	return staged, nil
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
			var dst io.Writer = tw
			if e.held != "" {
				verifyHash.Reset()
				dst = io.MultiWriter(tw, verifyHash)
			}
			if _, err := copyRegular(dst, e.path, *bufPtr); err != nil {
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
