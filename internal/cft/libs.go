package cft

import (
	"bufio"
	"context"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// maxLibFiles bounds how many ELF files one dependency walk opens.
const maxLibFiles = 512

// MissingLibraries reads the ELF program interpreter and DT_NEEDED entries of
// binary and, transitively, of every library it resolves, the way the dynamic
// loader would search for them: DT_RPATH/DT_RUNPATH (with $ORIGIN),
// LD_LIBRARY_PATH, the directories in /etc/ld.so.conf, and the standard
// system and multiarch directories. A library only counts when its ELF class
// and machine match the binary's. It returns the sorted names that could not
// be found; a non-ELF file has none. Nothing is executed.
//
// extraDirs, when given, replace the system directories (tests).
func MissingLibraries(binary string, extraDirs ...string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), libScanTimeout)
	defer cancel()
	return MissingLibrariesContext(ctx, binary, extraDirs...)
}

// MissingLibrariesContext is MissingLibraries bounded by ctx. Only regular
// files are ever opened (never FIFOs or devices, which could block), and the
// walk stops with ctx's error when ctx ends.
func MissingLibrariesContext(ctx context.Context, binary string, extraDirs ...string) ([]string, error) {
	if ok, err := isELF(binary); !ok {
		return nil, err // not ELF (a script, a Mach-O binary): nothing to check
	}
	f, closer, err := openELF(binary)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	sys := extraDirs
	if len(sys) == 0 {
		sys = systemLibDirs(f.Machine)
	}
	w := &libWalker{ctx: ctx, class: f.Class, machine: f.Machine, sys: sys, seen: map[string]bool{}, missing: map[string]bool{}}
	if interp := interpreter(f); interp != "" && len(extraDirs) == 0 {
		if fi, err := os.Stat(interp); err != nil || !fi.Mode().IsRegular() {
			w.missing[interp] = true
		}
	}
	w.walk(f, binary)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(w.missing))
	for l := range w.missing {
		out = append(out, l)
	}
	sort.Strings(out)
	return out, nil
}

type libWalker struct {
	ctx     context.Context
	class   elf.Class
	machine elf.Machine
	sys     []string
	seen    map[string]bool // resolved files already walked
	missing map[string]bool
	opened  int
}

func (w *libWalker) walk(f *elf.File, file string) {
	needed, _ := f.ImportedLibraries()
	rpath, _ := f.DynString(elf.DT_RPATH)
	runpath, _ := f.DynString(elf.DT_RUNPATH)
	origin := filepath.Dir(file)
	var dirs []string
	if len(runpath) == 0 {
		dirs = append(dirs, expandPaths(rpath, origin)...)
	}
	if v := os.Getenv("LD_LIBRARY_PATH"); v != "" {
		dirs = append(dirs, filepath.SplitList(v)...)
	}
	dirs = append(dirs, expandPaths(runpath, origin)...)
	dirs = append(dirs, w.sys...)
	for _, lib := range needed {
		if w.ctx.Err() != nil {
			return
		}
		path := w.find(lib, dirs)
		if path == "" {
			w.missing[lib] = true
			continue
		}
		if w.seen[path] || w.opened >= maxLibFiles {
			continue
		}
		w.seen[path] = true
		w.opened++
		if lf, c, err := openELF(path); err == nil {
			w.walk(lf, path)
			c.Close()
		}
	}
}

func (w *libWalker) find(lib string, dirs []string) string {
	if strings.Contains(lib, "/") {
		if w.compatible(lib) {
			return lib
		}
		return ""
	}
	for _, d := range dirs {
		if d == "" || w.ctx.Err() != nil {
			continue
		}
		p := filepath.Join(d, lib)
		if w.compatible(p) {
			if r, err := filepath.EvalSymlinks(p); err == nil {
				return r
			}
			return p
		}
	}
	return ""
}

func (w *libWalker) compatible(path string) bool {
	f, c, err := openELF(path)
	if err != nil {
		return false
	}
	defer c.Close()
	return f.Class == w.class && f.Machine == w.machine
}

// openRegular opens path for reading only if it is a regular file. The
// non-blocking open means a FIFO swapped in between the checks cannot hang
// us, and the check is repeated on the open file.
func openRegular(path string) (*os.File, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	fh, err := os.OpenFile(path, os.O_RDONLY|oNonBlock, 0)
	if err != nil {
		return nil, err
	}
	if fi, err = fh.Stat(); err != nil || !fi.Mode().IsRegular() {
		fh.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return fh, nil
}

// openELF parses a regular file as ELF; the returned closer owns the file.
func openELF(path string) (*elf.File, io.Closer, error) {
	fh, err := openRegular(path)
	if err != nil {
		return nil, nil, err
	}
	f, err := elf.NewFile(fh)
	if err != nil {
		fh.Close()
		return nil, nil, err
	}
	return f, fh, nil
}

func interpreter(f *elf.File) string {
	for _, p := range f.Progs {
		if p.Type != elf.PT_INTERP {
			continue
		}
		b := make([]byte, min(p.Filesz, 4096))
		if _, err := p.ReadAt(b, 0); err != nil {
			return ""
		}
		return strings.TrimRight(string(b), "\x00")
	}
	return ""
}

func expandPaths(list []string, origin string) []string {
	var out []string
	for _, l := range list {
		for _, d := range strings.Split(l, ":") {
			d = strings.ReplaceAll(d, "${ORIGIN}", origin)
			d = strings.ReplaceAll(d, "$ORIGIN", origin)
			if d != "" {
				out = append(out, d)
			}
		}
	}
	return out
}

// systemLibDirs lists /etc/ld.so.conf directories, then the standard and
// multiarch directories for the binary's machine.
func systemLibDirs(m elf.Machine) []string {
	dirs := ldSoConf("/etc/ld.so.conf", 0)
	triplet := map[elf.Machine]string{elf.EM_X86_64: "x86_64-linux-gnu", elf.EM_AARCH64: "aarch64-linux-gnu"}[m]
	if triplet != "" {
		dirs = append(dirs, "/lib/"+triplet, "/usr/lib/"+triplet)
	}
	return append(dirs, "/lib64", "/usr/lib64", "/lib", "/usr/lib", "/usr/local/lib")
}

// ldSoConf reads an ld.so.conf file, following include lines (glob patterns,
// relative to the including file's directory) a few levels deep.
func ldSoConf(file string, depth int) []string {
	if depth > 4 {
		return nil
	}
	fh, err := openRegular(file)
	if err != nil {
		return nil
	}
	defer fh.Close()
	var out []string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "include"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			for _, pat := range strings.Fields(rest) {
				if !filepath.IsAbs(pat) {
					pat = filepath.Join(filepath.Dir(file), pat)
				}
				matches, _ := filepath.Glob(pat)
				sort.Strings(matches)
				for _, m := range matches {
					out = append(out, ldSoConf(m, depth+1)...)
				}
			}
			continue
		}
		if filepath.IsAbs(line) {
			out = append(out, line)
		}
	}
	return out
}

func isELF(file string) (bool, error) {
	f, err := openRegular(file)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false, nil
	}
	return string(magic[:]) == elf.ELFMAG, nil
}
