package installation

import (
	"archive/tar"
	"bytes"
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
	"github.com/holon-sh/protocol/recipe"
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
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, fs.ErrNotExist) {
		return nil, errSourceChanged
	}
	if err != nil {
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

type pathResolver interface {
	Resolve(name string) (canon, target string)
}

type stagedDirInfo string

func (d stagedDirInfo) Name() string       { return string(d) }
func (d stagedDirInfo) Size() int64        { return 0 }
func (d stagedDirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (d stagedDirInfo) ModTime() time.Time { return time.Time{} }
func (d stagedDirInfo) IsDir() bool        { return true }
func (d stagedDirInfo) Sys() any           { return nil }

type stagedFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f stagedFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (stagedFile) Close() error                 { return nil }

type stagedDir struct {
	stagedDirInfo
	entries []fs.DirEntry
}

func (d *stagedDir) Stat() (fs.FileInfo, error) { return d.stagedDirInfo, nil }
func (*stagedDir) Read([]byte) (int, error)     { return 0, syscall.EISDIR }
func (*stagedDir) Close() error                 { return nil }
func (d *stagedDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		out := d.entries
		d.entries = nil
		return out, nil
	}
	if len(d.entries) == 0 {
		return nil, io.EOF
	}
	k := min(n, len(d.entries))
	out := d.entries[:k]
	d.entries = d.entries[k:]
	return out, nil
}

type stagedFS struct {
	pathResolver
	files   map[string]sourceFile
	changed bool
}

func (s *stagedFS) lookup(name string, follow bool) (string, sourceFile, bool) {
	canon, target := s.Resolve(name)
	if follow {
		canon = target
	}
	if canon == "." {
		return ".", sourceFile{mode: fs.ModeDir | 0o755}, true
	}
	f, ok := s.files[canon]
	return canon, f, ok
}

func (s *stagedFS) infoOf(rel string, f sourceFile) fs.FileInfo {
	if f.info != nil {
		return f.info
	}
	return stagedDirInfo(path.Base(rel))
}

func (s *stagedFS) stat(op, name string, follow bool) (fs.FileInfo, error) {
	if key, f, ok := s.lookup(name, follow); ok {
		return s.infoOf(key, f), nil
	}
	return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
}

func (s *stagedFS) Lstat(name string) (fs.FileInfo, error) { return s.stat("lstat", name, false) }
func (s *stagedFS) Stat(name string) (fs.FileInfo, error)  { return s.stat("stat", name, true) }

func (s *stagedFS) ReadLink(name string) (string, error) {
	_, f, ok := s.lookup(name, false)
	if !ok {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrNotExist}
	}
	if f.mode&fs.ModeSymlink == 0 {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: syscall.EINVAL}
	}
	return f.held, nil
}

func (s *stagedFS) Open(name string) (fs.File, error) {
	key, f, ok := s.lookup(name, true)
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	if f.mode.IsDir() {
		var entries []fs.DirEntry
		for rel, entry := range s.files {
			if path.Dir(rel) == key {
				entries = append(entries, fs.FileInfoToDirEntry(s.infoOf(rel, entry)))
			}
		}
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		return &stagedDir{stagedDirInfo: stagedDirInfo(path.Base(key)), entries: entries}, nil
	}
	var buf bytes.Buffer
	h := sha256.New()
	copyBuf := copyBufPool.Get().(*[32 << 10]byte)
	defer copyBufPool.Put(copyBuf)
	if _, err := copyRegular(io.MultiWriter(&buf, h), f.path, copyBuf[:], f.size); err != nil ||
		digest.NewDigest(digest.SHA256, h).String() != f.held {
		s.changed = true
		return nil, errSourceChanged
	}
	return stagedFile{bytes.NewReader(buf.Bytes()), f.info}, nil
}

func stageDevSource(ctx context.Context, app manifestApp, prepared *typegen.Prepared, writeLocal bool, cache *digestCache) (map[string]sourceFile, string, recipe.Recipe, error) {
	if err := checkSourceContext(app, ""); err != nil {
		return nil, "", recipe.Recipe{}, err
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
		return nil, "", recipe.Recipe{}, err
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
		return nil, "", recipe.Recipe{}, err
	}
	cache.mu.Lock()
	if cache.entries == nil {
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
	view := &stagedFS{pathResolver: fsys.(pathResolver), files: files}
	if err := checkSourceEntry(app, view); err != nil {
		return nil, "", recipe.Recipe{}, err
	}
	steps, err := recipe.Read(view, recipe.Development)
	if view.changed {
		return nil, "", recipe.Recipe{}, errSourceChanged
	}
	if err != nil {
		return nil, "", recipe.Recipe{}, fmt.Errorf("%s: %w", app.Name, err)
	}
	fp := hex.EncodeToString(fpHash.Sum(nil))
	if prepared != nil {
		slotDirs, clientFiles, err := prepared.ClientFiles(app.Name, writeLocal)
		if err != nil {
			return nil, "", recipe.Recipe{}, err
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
	return files, fp, steps, nil
}
