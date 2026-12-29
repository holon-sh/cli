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
	"strings"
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

type sourceFile struct {
	mode fs.FileMode
	held string
	path string
	info fs.FileInfo
	data []byte
}

func (f sourceFile) entryKey() string { return fmt.Sprintf("{%v %s}", f.mode, f.held) }

type digestCache struct {
	mu      sync.RWMutex
	entries map[string]sourceFile
	gen     uint64
}

func (c *digestCache) invalidate(p string) {
	c.mu.Lock()
	c.gen++
	if p == "" {
		clear(c.entries)
	} else {
		delete(c.entries, p)
	}
	c.mu.Unlock()
}

func sameFileState(a, b fs.FileInfo) bool {
	return a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

func normalizeFileMode(m fs.FileMode) fs.FileMode {
	owner := m.Perm() & 0o700
	return m.Type() | owner | owner>>3&0o050 | owner>>6&0o005
}

func ensureDirs(files map[string]sourceFile, rel string) {
	for d := path.Dir(rel); d != "." && !files[d].mode.IsDir(); d = path.Dir(d) {
		files[d] = sourceFile{mode: fs.ModeDir | 0o755}
	}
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

func stageDevSource(ctx context.Context, app manifestApp, prepared *typegen.Prepared, writeLocal bool, cache *digestCache) (map[string]sourceFile, string, fs.FS, error) {
	if err := checkSourceContext(app, ""); err != nil {
		return nil, "", nil, err
	}
	type pendingItem struct {
		rel   string
		entry fs.DirEntry
		file  sourceFile
		cache bool
	}
	files := map[string]sourceFile{}
	var pending []pendingItem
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
			files[slash] = sourceFile{mode: fs.ModeDir | 0o755}
		case link != "":
			fi, err := item.Info()
			if err != nil {
				return err
			}
			files[slash] = sourceFile{mode: fs.ModeSymlink | 0o755, held: link, path: p, info: fi}
		default:
			pending = append(pending, pendingItem{rel: slash, entry: item, file: sourceFile{path: p}})
		}
		ensureDirs(files, slash)
		return nil
	})
	if err != nil {
		return nil, "", nil, err
	}
	cutoff := time.Now().Add(-racyModWindow)
	cache.mu.RLock()
	gen := cache.gen
	cache.mu.RUnlock()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(1, runtime.GOMAXPROCS(0)))
	for i := range pending {
		item := &pending[i]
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
			cache.mu.RLock()
			cached, hit := cache.entries[item.file.path]
			cache.mu.RUnlock()
			if hit && sameFileState(cached.info, info) {
				item.file = cached
				return nil
			}
			bufPtr := copyBufPool.Get().(*[]byte)
			defer copyBufPool.Put(bufPtr)
			h := sha256.New()
			fi, err := copyRegular(h, item.file.path, *bufPtr)
			if err != nil {
				return err
			}
			item.file.mode, item.file.held, item.file.info = normalizeFileMode(fi.Mode()), digest.NewDigest(digest.SHA256, h).String(), fi
			item.cache = sameFileState(fi, info) && !fi.ModTime().After(cutoff)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, "", nil, err
	}
	cache.mu.Lock()
	if cache.gen == gen && cache.entries == nil {
		cache.entries = make(map[string]sourceFile, min(len(pending), digestCacheLimit))
	}
	for i := range pending {
		files[pending[i].rel] = pending[i].file
		if cache.gen != gen || !pending[i].cache {
			continue
		}
		p := pending[i].file.path
		if _, exists := cache.entries[p]; !exists && len(cache.entries) >= digestCacheLimit {
			for k := range cache.entries {
				delete(cache.entries, k)
				break
			}
		}
		cache.entries[p] = pending[i].file
	}
	cache.mu.Unlock()
	fpHash := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if f := files[rel]; !f.mode.IsDir() {
			_, _ = fmt.Fprintf(fpHash, "%s\x00%d\x00%d\x00%s\x00", rel, f.info.Mode(), f.info.Size(), f.held)
		}
	}
	delete(files, dockerignoreName)
	fp := hex.EncodeToString(fpHash.Sum(nil))
	if prepared != nil {
		slotDirs, clientFiles, err := prepared.ClientFiles(app.Name)
		if err != nil {
			return nil, "", nil, err
		}
		if writeLocal {
			if err := prepared.Write(io.Discard); err != nil {
				return nil, "", nil, err
			}
		}
		for _, dir := range slotDirs {
			maps.DeleteFunc(files, func(rel string, _ sourceFile) bool {
				return rel == dir || strings.HasPrefix(rel, dir+"/")
			})
		}
		fp += fmt.Sprint(prepared.Metadata()[app.Name].Requires)
		for rel, data := range clientFiles {
			ensureDirs(files, rel)
			files[rel] = sourceFile{mode: 0o644, held: digest.FromBytes(data).String(), data: data}
		}
	}
	return files, fp, fsys, nil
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
			file := sourceFile{mode: mode, path: p, info: info}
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
		case e.data != nil:
			hdr.Size = int64(len(e.data))
		case e.info != nil:
			hdr.Size = e.info.Size()
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		switch {
		case e.data != nil:
			if _, err := tw.Write(e.data); err != nil {
				return err
			}
		case e.info != nil && e.mode.IsRegular():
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
