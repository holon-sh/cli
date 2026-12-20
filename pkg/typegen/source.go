package typegen

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/format/config"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

// SourceRules decide which files in an application directory are its source.
type SourceRules struct {
	root, top  string
	docker     *patternmatcher.PatternMatcher
	submodules map[string]bool
	patterns   map[string][]gitignore.Pattern
	generated  []string
}

// ReadSourceRules reads the source rules of the application at root.
func ReadSourceRules(root string) (*SourceRules, error) {
	data, err := readOptional(filepath.Join(root, dockerignoreFile))
	if err != nil {
		return nil, err
	}
	patterns, err := ignorefile.ReadAll(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	docker, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, err
	}
	s := &SourceRules{root: root, top: cmp.Or(CheckoutRoot(root), root), docker: docker, patterns: map[string][]gitignore.Pattern{}, submodules: map[string]bool{}}
	for _, target := range targets {
		if generatedSlot(root, target) {
			s.generated = append(s.generated, slotDirectory(root, target))
		}
	}
	data, err = readOptional(filepath.Join(s.top, ".gitmodules"))
	if err != nil {
		return nil, err
	}
	modules := config.New()
	if err := config.NewDecoder(bytes.NewReader(data)).Decode(modules); err != nil {
		return nil, err
	}
	for _, module := range modules.Section("submodule").Subsections {
		s.submodules[module.Option("path")] = true
	}
	return s, nil
}

func readOptional(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// CheckoutRoot returns the nearest directory above dir that holds a .git entry, or "" outside a Git checkout.
func CheckoutRoot(dir string) string {
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		dir = parent
	}
}

// Ignored reports whether path is left out of the source, and whether everything below it is too.
func (s *SourceRules) Ignored(path string, dir bool) (ignored, below bool, err error) {
	relative, err := filepath.Rel(s.root, path)
	if !filepath.IsLocal(relative) {
		return true, true, err
	}
	if relative == "." || relative == dockerignoreFile {
		return false, false, nil
	}
	relative = filepath.ToSlash(relative)
	for part := range strings.SplitSeq(relative, "/") {
		if part == ".git" || strings.HasPrefix(part, generatedTemp) {
			return true, true, nil
		}
	}
	if slices.ContainsFunc(s.generated, func(slot string) bool { return lexicallyInside(path, slot) }) {
		return true, true, nil
	}
	if ignored, err := s.gitignored(path, dir); ignored || err != nil {
		return ignored, true, err
	}
	ignored, err = s.docker.MatchesOrParentMatches(relative)
	return ignored, ignored && !s.docker.Exclusions(), err
}

func (s *SourceRules) gitignored(path string, dir bool) (bool, error) {
	relative, _ := filepath.Rel(s.top, path)
	relative = filepath.ToSlash(relative)
	if dir && !s.submodules[relative] {
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			return true, nil
		}
	}
	parts := strings.Split(relative, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		patterns, err := s.gitignorePatterns(strings.Join(parts[:i], "/"))
		if err != nil {
			return false, err
		}
		for _, pattern := range slices.Backward(patterns) {
			if match := pattern.Match(parts[i:], dir); match != gitignore.NoMatch {
				return match == gitignore.Exclude, nil
			}
		}
	}
	return false, nil
}

func (s *SourceRules) gitignorePatterns(folder string) ([]gitignore.Pattern, error) {
	if patterns, ok := s.patterns[folder]; ok {
		return patterns, nil
	}
	data, err := readOptional(filepath.Join(s.top, filepath.FromSlash(folder), ".gitignore"))
	if err != nil {
		return nil, err
	}
	var patterns []gitignore.Pattern
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimRight(line, "\r\n"); strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "#") {
			patterns = append(patterns, gitignore.ParsePattern(line, nil))
		}
	}
	s.patterns[strings.Clone(folder)] = patterns
	return patterns, nil
}

type sourceFS struct {
	root  string
	rules *SourceRules
}

func (f sourceFS) Open(name string) (fs.File, error) { return os.DirFS(f.root).Open(name) }

func (f sourceFS) ReadDir(name string) ([]fs.DirEntry, error) {
	dir := filepath.Join(f.root, filepath.FromSlash(name))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
		if entry.Name() == dockerignoreFile && name == "." {
			return true
		}
		ignored, below, ignoredErr := f.rules.Ignored(filepath.Join(dir, entry.Name()), entry.IsDir())
		if ignoredErr != nil {
			err = cmp.Or(err, ignoredErr)
			return false
		}
		return ignored && (!entry.IsDir() || below)
	}), err
}

// SnapshotSource copies dir's source into destination, or only fingerprints it when destination is empty.
func SnapshotSource(name, dir, destination string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("build context for %s: %w", name, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("build context for %s must be a real directory", name)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	rules, err := ReadSourceRules(root)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	err = filepath.WalkDir(root, func(path string, item fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		ignored, below, err := rules.Ignored(path, item.IsDir())
		if err != nil {
			return err
		}
		if ignored {
			if item.IsDir() && below {
				return filepath.SkipDir
			}
			return nil
		}
		relative, _ := filepath.Rel(root, path)
		target := filepath.Join(destination, relative)
		info, err := item.Info()
		if err != nil {
			return err
		}
		if item.IsDir() {
			if destination == "" {
				return nil
			}
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		if destination != "" {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
		}
		_, _ = fmt.Fprintf(hash, "%s\x00%d\x00%d\x00", filepath.ToSlash(relative), info.Mode(), info.Size())
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			if !clientutil.PathInside(resolved, root) {
				return fmt.Errorf("source symlink escapes application: %s", relative)
			}
			linked, err := os.Stat(resolved)
			if err != nil {
				return err
			}
			if excluded, _, err := rules.Ignored(resolved, linked.IsDir()); err != nil {
				return err
			} else if excluded {
				return fmt.Errorf("source symlink targets an excluded file: %s", relative)
			}
			link, _ := filepath.Rel(filepath.Dir(path), resolved)
			_, _ = io.WriteString(hash, link)
			if destination == "" {
				return nil
			}
			return os.Symlink(link, target)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported source entry: %s", relative)
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		var out io.Writer = hash
		if destination != "" {
			output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err != nil {
				return err
			}
			out = io.MultiWriter(output, hash)
			_, copyErr := io.Copy(out, input)
			return errors.Join(copyErr, output.Close(), os.Chtimes(target, info.ModTime(), info.ModTime()))
		}
		_, err = io.Copy(out, input)
		return err
	})
	if err != nil {
		return "", err
	}
	if destination != "" {
		if err = os.Remove(filepath.Join(destination, dockerignoreFile)); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), err
}

var entryFiles = []string{"server.py", "src/server.py", "server.ts", "src/server.ts", "server.js", "src/server.js", "server.go"}

// SourceEntry returns the one server entry relative to root, or "" when there is none.
func SourceEntry(root string) (string, error) {
	var entry string
	for _, name := range entryFiles {
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("server entry must be a regular file: %s", path)
		}
		if entry != "" {
			return "", fmt.Errorf("keep exactly one server entry (found %s and %s)", entry, name)
		}
		entry = name
	}
	return entry, nil
}
