package installation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

// sourceTree pairs an immutable TreeManifest (user Files cleanly separated from
// CLI-generated Generated entries) with a digest-to-path blob index.
type sourceTree struct {
	manifest runtimecontract.TreeManifest
	digest   string
	blobs    map[string]string
}

func (t *sourceTree) openBlob(dgst string) (io.ReadCloser, error) {
	p, ok := t.blobs[dgst]
	if !ok {
		return nil, fmt.Errorf("missing blob %s", dgst)
	}
	return os.Open(p)
}

func normalizedFilePerm(mode fs.FileMode) fs.FileMode {
	if mode.Perm()&0o100 != 0 {
		return 0o755
	}
	return 0o644
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	digester := digest.SHA256.Digester()
	n, err := io.Copy(digester.Hash(), f)
	if err != nil {
		return "", 0, err
	}
	return digester.Digest().String(), n, nil
}

// buildSourceTree builds a validated TreeManifest where userRoot populates
// Files and genRoots populate Generated, keeping user source and CLI-generated
// files cleanly separated without guessing directory names.
func buildSourceTree(ctx context.Context, userRoot string, genRoots ...string) (*sourceTree, error) {
	manifest := runtimecontract.TreeManifest{
		Files:     map[string]runtimecontract.FileEntry{},
		Generated: map[string]runtimecontract.FileEntry{},
	}
	blobs := map[string]string{}

	walk := func(root string, dst map[string]runtimecontract.FileEntry, generated bool) error {
		if root == "" {
			return nil
		}
		return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if generated && d.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if rel == "." || rel == runtimecontract.CheckpointPlanPath {
				return nil
			}
			if generated {
				if _, exists := dst[rel]; exists {
					return nil
				}
				delete(manifest.Files, rel)
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch info.Mode().Type() {
			case fs.ModeDir:
				dst[rel] = runtimecontract.FileEntry{Kind: runtimecontract.KindDir, Mode: 0o755}
			case fs.ModeSymlink:
				target, err := os.Readlink(p)
				if err != nil {
					return err
				}
				dst[rel] = runtimecontract.FileEntry{Kind: runtimecontract.KindSymlink, Mode: 0o644, Target: filepath.ToSlash(target)}
			case 0:
				dgst, size, err := hashFile(p)
				if err != nil {
					return err
				}
				dst[rel] = runtimecontract.FileEntry{Kind: runtimecontract.KindFile, Mode: normalizedFilePerm(info.Mode()), Digest: dgst, Size: size}
				blobs[dgst] = p
			default:
				return fmt.Errorf("unsupported source entry %s", rel)
			}
			return nil
		})
	}

	if err := walk(userRoot, manifest.Files, false); err != nil {
		return nil, err
	}
	for _, genRoot := range genRoots {
		if err := walk(genRoot, manifest.Generated, true); err != nil {
			return nil, err
		}
	}

	// Prune empty directories in Files that exist only as parent containers of
	// Generated files (for example, an empty generated/ left behind when
	// SnapshotSource ignored a valid generated slot). Any user file or empty
	// user directory unrelated to Generated is preserved untouched.
	if len(manifest.Generated) > 0 {
		genAncestor := map[string]bool{}
		for p := range manifest.Generated {
			for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
				genAncestor[dir] = true
			}
		}
		childCount := map[string]int{}
		for p := range manifest.Files {
			if dir := path.Dir(p); dir != "." {
				childCount[dir]++
			}
		}
		candidates := make([]string, 0, len(genAncestor))
		for p := range genAncestor {
			if e, ok := manifest.Files[p]; ok && e.Kind == runtimecontract.KindDir {
				candidates = append(candidates, p)
			}
		}
		slices.SortFunc(candidates, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
		for _, p := range candidates {
			if childCount[p] == 0 {
				delete(manifest.Files, p)
				if dir := path.Dir(p); dir != "." {
					childCount[dir]--
				}
			}
		}
	}

	treeDigest, err := manifest.Digest()
	if err != nil {
		return nil, err
	}
	return &sourceTree{manifest: manifest, digest: treeDigest, blobs: blobs}, nil
}

// filterTypeOnlyTree returns a shallow copy of tree omitting generated type-only
// declaration files (such as .d.mts) that do not affect runtime execution.
func filterTypeOnlyTree(tree runtimecontract.TreeManifest) (runtimecontract.TreeManifest, error) {
	if len(tree.Generated) == 0 {
		return tree, nil
	}
	matcher, err := patternmatcher.New(typegen.TypeOnly)
	if err != nil {
		return runtimecontract.TreeManifest{}, err
	}
	filtered := make(map[string]runtimecontract.FileEntry, len(tree.Generated))
	for p, e := range tree.Generated {
		skip, err := matcher.MatchesOrParentMatches(p)
		if err != nil {
			return runtimecontract.TreeManifest{}, err
		}
		if !skip {
			filtered[p] = e
		}
	}
	return runtimecontract.TreeManifest{Files: tree.Files, Generated: filtered}, nil
}

func treeDigests(tree runtimecontract.TreeManifest) []string {
	seen := make(map[string]struct{}, len(tree.Files)+len(tree.Generated))
	for _, e := range tree.Files {
		if e.Kind == runtimecontract.KindFile {
			seen[e.Digest] = struct{}{}
		}
	}
	for _, e := range tree.Generated {
		if e.Kind == runtimecontract.KindFile {
			seen[e.Digest] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func writeSyncStream(ctx context.Context, w io.Writer, header runtimecontract.SyncHeader, tree *sourceTree, sendDigests []string) error {
	if err := runtimecontract.WriteSyncHeader(w, header); err != nil {
		return err
	}
	if len(sendDigests) == 0 {
		return nil
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return err
	}
	defer enc.Close()

	for _, dgst := range sendDigests {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, ok := tree.blobs[dgst]
		if !ok {
			return fmt.Errorf("missing local blob %s", dgst)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		compressed := enc.EncodeAll(raw, nil)
		if err := runtimecontract.WriteSyncBlobFrame(w, runtimecontract.BlobZstd, dgst, compressed); err != nil {
			return err
		}
	}
	return nil
}

func (m *Client) postSyncStream(
	ctx context.Context,
	session, app string,
	header runtimecontract.SyncHeader,
	tree *sourceTree,
	sendDigests []string,
) (int, runtimecontract.SyncReply, error) {
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return 0, runtimecontract.SyncReply{}, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	var wg sync.WaitGroup
	pr, pw := io.Pipe()
	defer func() {
		cancel()
		_ = pr.Close()
		wg.Wait()
	}()

	wg.Go(func() {
		_ = pw.CloseWithError(writeSyncStream(reqCtx, pw, header, tree, sendDigests))
	})

	origin, _ := protocol.HostOrigin(m.baseURL, protocol.DevHost, "")
	endpoint := origin + path.Join(protocol.APIPathSessions, session, "apps", app, "source")
	request, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, pr)
	if err != nil {
		return 0, runtimecontract.SyncReply{}, err
	}
	request.Header.Set(protocol.HeaderContentType, runtimecontract.SyncMediaType)
	if uid := m.info.Installation.UID; uid != "" {
		request.Header.Set(protocol.HeaderInstallationUID, uid)
	}

	client := *m.httpClient
	client.Timeout = 0
	response, err := client.Do(clientutil.Bearer(request, origin, token))
	if err != nil {
		return 0, runtimecontract.SyncReply{}, cmp.Or(ctx.Err(), reqCtx.Err(), err)
	}
	defer response.Body.Close()

	data, err := clientutil.ReadLimited(response.Body, max(int64(maxHTTPBody), runtimecontract.MaxSyncHeaderBytes))
	if errors.Is(err, clientutil.ErrContentTooLarge) {
		return response.StatusCode, runtimecontract.SyncReply{}, err
	}
	if err != nil {
		return response.StatusCode, runtimecontract.SyncReply{}, errMalformedResponse
	}

	switch response.StatusCode {
	case http.StatusOK, http.StatusConflict:
		var reply runtimecontract.SyncReply
		if err := json.Unmarshal(data, &reply); err != nil {
			return response.StatusCode, runtimecontract.SyncReply{}, errMalformedResponse
		}
		return response.StatusCode, reply, nil
	case http.StatusUnprocessableEntity:
		var reply runtimecontract.SyncReply
		if err := json.Unmarshal(data, &reply); err == nil && (reply.Error != "" || reply.Output != "") {
			msg, out := reply.Error, reply.Output
			if token != "" {
				if strings.Contains(msg, token) {
					msg = ""
				}
				if strings.Contains(out, token) {
					out = ""
				}
			}
			return response.StatusCode, reply, &httpError{
				StatusCode: response.StatusCode,
				Code:       "unprocessable",
				Message:    cmp.Or(msg, "build failed"),
				Output:     out,
			}
		}
		return response.StatusCode, runtimecontract.SyncReply{}, httpFailure(request, response, data, token)
	default:
		return response.StatusCode, runtimecontract.SyncReply{}, httpFailure(request, response, data, token)
	}
}

func (d *devLoop) syncApp(ctx context.Context, app string, header runtimecontract.SyncHeader, tree *sourceTree) (runtimecontract.SyncReply, error) {
	defer d.output.measure(app, "sync")()
	known := d.knownBlobs[app]
	if known == nil {
		known = map[string]bool{}
		d.knownBlobs[app] = known
	}

	allDigests := treeDigests(tree.manifest)
	sendDigests := make([]string, 0, len(allDigests))
	for _, dgst := range allDigests {
		if !known[dgst] {
			sendDigests = append(sendDigests, dgst)
		}
	}

	retriedMissing, retriedUnconfirmed := false, false
	for {
		status, reply, err := d.manager.postSyncStream(ctx, d.session.Name, app, header, tree, sendDigests)
		if err == nil && status == http.StatusConflict {
			if retriedMissing || len(reply.Missing) == 0 {
				return reply, &httpError{
					StatusCode: status,
					Code:       "conflict",
					Message:    cmp.Or(reply.Error, "development pod is still missing source blobs after retry"),
				}
			}
			retriedMissing = true
			missingSet := make(map[string]bool, len(reply.Missing))
			missingList := make([]string, 0, len(reply.Missing))
			for _, dgst := range reply.Missing {
				if _, ok := tree.blobs[dgst]; !ok {
					return reply, errMalformedResponse
				}
				if !missingSet[dgst] {
					missingSet[dgst] = true
					missingList = append(missingList, dgst)
				}
			}
			clear(known)
			for _, dgst := range allDigests {
				if !missingSet[dgst] {
					known[dgst] = true
				}
			}
			sendDigests = missingList
			continue
		}
		if err != nil {
			if failure, ok := errors.AsType[*httpError](err); ok &&
				failure.StatusCode == http.StatusServiceUnavailable &&
				failure.Code != "storage_exhausted" &&
				!retriedUnconfirmed {
				retriedUnconfirmed = true
				continue
			}
			return reply, err
		}
		for _, dgst := range allDigests {
			known[dgst] = true
		}
		return reply, nil
	}
}
