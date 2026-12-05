package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Saved describes a file written by SaveBody.
type Saved struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func (r *Recorder) allowedDirs() []string {
	var out []string
	if r.cfg.ExportDir != "" {
		out = append(out, expandHome(r.cfg.ExportDir))
	}
	for _, d := range r.cfg.AllowedDirs {
		if d != "" {
			out = append(out, expandHome(d))
		}
	}
	return out
}

func pathNotAllowed(p string, allowed []string, why string) error {
	return action.New(CodePathNotAllowed, fmt.Sprintf("%s: %s", p, why),
		"Write inside one of the allowed directories: "+strings.Join(allowed, ", "))
}

// resolveOutPath checks that p, once symlinks are resolved, is a file inside
// an allowed directory, and returns the resolved path.
func resolveOutPath(p string, allowed []string) (string, error) {
	p = expandHome(p)
	if !filepath.IsAbs(p) {
		return "", pathNotAllowed(p, allowed, "the path must be absolute")
	}
	clean := filepath.Clean(p)
	base := filepath.Base(clean)
	if base == "." || base == string(filepath.Separator) || base == ".." {
		return "", pathNotAllowed(p, allowed, "the path must name a file")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(clean))
	if err != nil {
		return "", action.Wrap(err, CodeExportFailed, "the directory of "+p+" does not exist",
			"Create the directory first, or use one of: "+strings.Join(allowed, ", "))
	}
	ok := false
	for _, a := range allowed {
		ra, err := filepath.EvalSymlinks(a)
		if err != nil {
			continue
		}
		if within(dir, ra) {
			ok = true
			break
		}
	}
	if !ok {
		return "", pathNotAllowed(p, allowed, "outside the allowed directories")
	}
	final := filepath.Join(dir, base)
	if fi, err := os.Lstat(final); err == nil && !fi.Mode().IsRegular() {
		return "", pathNotAllowed(p, allowed, "an existing non-regular file (a link or directory) is in the way")
	}
	return final, nil
}

func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// writeAtomic writes a new file (mode 0600) through a temporary file in the
// same directory and renames it into place. A link put in place meanwhile is
// replaced, never followed.
func writeAtomic(final string, write func(io.Writer) error) (int64, string, error) {
	dir := filepath.Dir(final)
	tmp, err := os.CreateTemp(dir, ".reya-*.tmp")
	if err != nil {
		return 0, "", err
	}
	name := tmp.Name()
	defer func() {
		if name != "" {
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	cw := &countingWriter{w: tmp, h: sha256.New()}
	if err := write(cw); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if err := tmp.Close(); err != nil {
		return 0, "", err
	}
	if err := os.Rename(name, final); err != nil {
		return 0, "", err
	}
	name = ""
	return cw.n, hex.EncodeToString(cw.h.Sum(nil)), nil
}

type countingWriter struct {
	w io.Writer
	h hash.Hash
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	c.h.Write(p[:n])
	return n, err
}

func exportErr(err error, p string) error {
	hint := "Capture is unaffected; retry with another path."
	if errors.Is(err, fs.ErrPermission) {
		hint = "The directory is not writable; pick another allowed directory."
	}
	return action.Wrap(err, CodeExportFailed, "writing "+p+" failed", hint)
}

// SaveBody writes the full (redacted) response body of request id to path,
// which must be inside an allowed directory. A body still held by the
// browser is fetched, even when it is too large to keep in memory.
func (r *Recorder) SaveBody(ctx context.Context, id, path string) (Saved, error) {
	allowed := r.allowedDirs()
	if err := r.ensureExportDirFor(path); err != nil {
		return Saved{}, err
	}
	final, err := resolveOutPath(path, allowed)
	if err != nil {
		return Saved{}, err
	}
	b, err := r.body(ctx, id, PartResponse, true, true)
	if err != nil {
		return Saved{}, err
	}
	n, sum, err := writeAtomic(final, func(w io.Writer) error {
		_, err := w.Write(b.Data)
		return err
	})
	if err != nil {
		return Saved{}, exportErr(err, final)
	}
	return Saved{Path: final, Bytes: n, SHA256: sum}, nil
}

// ensureExportDirFor creates the export directory (0700) only when p is a
// file directly inside it, so a path that is then rejected creates nothing.
func (r *Recorder) ensureExportDirFor(p string) error {
	if r.cfg.ExportDir == "" {
		return nil
	}
	exp := filepath.Clean(expandHome(r.cfg.ExportDir))
	p = expandHome(p)
	if !filepath.IsAbs(p) || !filepath.IsAbs(exp) || filepath.Dir(filepath.Clean(p)) != exp {
		return nil
	}
	if err := os.MkdirAll(exp, 0o700); err != nil {
		return exportErr(err, r.cfg.ExportDir)
	}
	return nil
}
