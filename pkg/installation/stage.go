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

	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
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
	errSourceChanged   = errors.New("application source changed while staging")
	typeOnlyMatcher, _ = patternmatcher.New(typegen.TypeOnly)
)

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

func regularPerm(m fs.FileMode) fs.FileMode {
	if m.Perm()&0o100 != 0 {
		return 0o755
	}
	return 0o644
}

func ensureDirs(files map[string]sourceFile, rel string) {
	for d := path.Dir(rel); d != "." && !files[d].mode.IsDir(); d = path.Dir(d) {
		files[d] = sourceFile{mode: fs.ModeDir | 0o755}
	}
}

func copyRegular(dst io.Writer, p string, buf []byte, expectSize int64) (fs.FileInfo, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, errSourceChanged
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || (expectSize >= 0 && fi.Size() != expectSize) {
		return nil, errors.Join(cmp.Or(err, errSourceChanged), f.Close())
	}
	n, copyErr := io.CopyBuffer(dst, struct{ io.Reader }{f}, buf)
	if copyErr == nil && n != fi.Size() || errors.Is(copyErr, tar.ErrWriteTooLong) {
		copyErr = errSourceChanged
	}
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
			files[slash] = sourceFile{mode: fs.ModeSymlink | 0o644, held: filepath.ToSlash(link), info: fi}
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
		if gctx.Err() != nil {
			break
		}
		item := &pending[i]
		g.Go(func() error {
			info, err := item.entry.Info()
			if err != nil || !info.Mode().IsRegular() {
				return cmp.Or(err, errSourceChanged)
			}
			cache.mu.RLock()
			cached, hit := cache.entries[item.file.path]
			cache.mu.RUnlock()
			if hit && sameFileState(cached.info, info) {
				item.file = cached
				return nil
			}
			buf := copyBufPool.Get().(*[32 << 10]byte)
			defer copyBufPool.Put(buf)
			h := sha256.New()
			fi, err := copyRegular(h, item.file.path, buf[:], -1)
			if err != nil {
				return err
			}
			item.file.mode, item.file.size, item.file.held, item.file.info = regularPerm(fi.Mode()), fi.Size(), digest.NewDigest(digest.SHA256, h).String(), fi
			item.cache = sameFileState(fi, info) && !fi.ModTime().After(cutoff)
			return nil
		})
	}
	if err := cmp.Or(g.Wait(), ctx.Err()); err != nil {
		return nil, "", nil, err
	}
	cache.mu.Lock()
	if cache.gen == gen && cache.entries == nil {
		cache.entries = make(map[string]sourceFile, min(len(pending), digestCacheLimit))
	}
	for i := range pending {
		f := pending[i].file
		files[pending[i].rel] = f
		if cache.gen != gen || !pending[i].cache {
			continue
		}
		if len(cache.entries) >= digestCacheLimit {
			for k := range cache.entries {
				delete(cache.entries, k)
				break
			}
		}
		cache.entries[f.path] = f
	}
	cache.mu.Unlock()
	fpHash := sha256.New()
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if f := files[rel]; !f.mode.IsDir() {
			_, _ = fmt.Fprintf(fpHash, "%s\x00%d\x00%d\x00%s\x00", rel, f.info.Mode(), f.info.Size(), f.held)
		}
	}
	delete(files, dockerignoreName)
	delete(files, runtimecontract.SourcePlanPath)
	fp := hex.EncodeToString(fpHash.Sum(nil))
	if prepared != nil {
		slotDirs, clientFiles, err := prepared.ClientFiles(app.Name, writeLocal)
		if err != nil {
			return nil, "", nil, err
		}
		maps.DeleteFunc(files, func(rel string, _ sourceFile) bool {
			return slices.ContainsFunc(slotDirs, func(dir string) bool {
				return rel == dir || strings.HasPrefix(rel, dir+"/")
			})
		})
		fp += fmt.Sprint(prepared.Metadata()[app.Name].Requires)
		for rel, data := range clientFiles {
			ensureDirs(files, rel)
			files[rel] = sourceFile{mode: 0o644, size: int64(len(data)), held: digest.FromBytes(data).String(), data: data, generated: true}
		}
	}
	return files, fp, fsys, nil
}
