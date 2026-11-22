package main

// The simulacrum's files: one read-only base shared by every lane, and a small copy-on-write overlay per lane.
// Nothing here touches the host filesystem after the base is loaded.

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type World struct {
	files map[string]string   // absolute path -> text
	dirs  map[string][]string // absolute dir -> sorted child names
	bytes int64
}

// LoadWorld reads a .tar.gz of text files; entry "a/b.lean" becomes "/a/b.lean".
func LoadWorld(file string) (*World, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	w := &World{files: map[string]string{}, dirs: map[string][]string{}}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if strings.HasPrefix(name, "/") || name == ".." || strings.HasPrefix(path.Clean(name), "../") {
			return nil, fmt.Errorf("invalid image path %q", h.Name)
		}
		p := clean("/work/" + name)
		w.files[p] = string(b)
		w.bytes += int64(len(b))
	}
	// Consume the gzip trailer too: tar can reach its end markers before a
	// truncated or corrupt compressed stream reports its error.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return nil, fmt.Errorf("image gzip: %w", err)
	}
	w.addSystemFiles()
	w.index()
	return w, nil
}

func (w *World) index() {
	seen := map[string]map[string]bool{}
	add := func(dir, name string) {
		if seen[dir] == nil {
			seen[dir] = map[string]bool{}
		}
		seen[dir][name] = true
	}
	for p := range w.files {
		for p != "/" {
			dir, name := path.Split(p)
			dir = clean(dir)
			add(dir, name)
			p = dir
		}
	}
	for d, names := range seen {
		l := make([]string, 0, len(names))
		for n := range names {
			l = append(l, n)
		}
		sort.Strings(l)
		w.dirs[d] = l
	}
	if w.dirs["/"] == nil {
		w.dirs["/"] = nil
	}
}

func clean(p string) string {
	p = path.Clean("/" + p)
	return p
}

// FS is one lane's view: base plus overlay. Safe for concurrent use by one lane's goroutines.
type FS struct {
	w        *World
	readOnly bool
	mu       sync.Mutex
	over     map[string]*string // nil = deleted
	overDirs map[string]bool
	overSize int64
}

const overlayCap = 64 << 20
const overlayEntryCap = 8192
const pathCap = 4096

func validWorldPath(p string) bool {
	return len(p) <= pathCap && !strings.ContainsRune(p, '\x00')
}

func NewFS(w *World) *FS { return &FS{w: w, over: map[string]*string{}, overDirs: map[string]bool{}} }

func (f *FS) Read(p string) (string, bool) {
	p = clean(p)
	if p == "/dev/null" {
		return "", true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.over[p]; ok {
		if v == nil {
			return "", false
		}
		return *v, true
	}
	s, ok := f.w.files[p]
	return s, ok
}

func (f *FS) Write(p, s string) error {
	if f.readOnly {
		return fmt.Errorf("read-only world")
	}
	if !validWorldPath(p) {
		return fmt.Errorf("invalid or overlong path")
	}
	p = clean(p)
	if p == "/dev/null" {
		return nil
	}
	if f.IsDir(p) {
		return fmt.Errorf("%s: Is a directory", p)
	}
	if !f.IsDir(path.Dir(p)) {
		return fmt.Errorf("%s: No such file or directory", p)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.over[p]; !exists && len(f.over)+len(f.overDirs) >= overlayEntryCap {
		return fmt.Errorf("overlay entry limit exceeded")
	}
	oldSize := int64(0)
	if old := f.over[p]; old != nil {
		oldSize = int64(len(*old))
	}
	if f.overSize-oldSize+int64(len(s)) > overlayCap {
		return fmt.Errorf("%s: No space left on device", p)
	}
	f.overSize += int64(len(s)) - oldSize
	f.over[p] = &s
	return nil
}

func (f *FS) RemoveTreeEntry(p string) {
	if f.readOnly {
		return
	}
	p = clean(p)
	if !f.IsDir(p) {
		f.Remove(p)
		return
	}
	f.mu.Lock()
	if _, ok := f.overDirs[p]; !ok && len(f.over)+len(f.overDirs) >= overlayEntryCap {
		f.mu.Unlock()
		return
	}
	delete(f.overDirs, p)
	f.overDirs[p] = false
	f.mu.Unlock()
}
func (f *FS) Remove(p string) bool {
	if f.readOnly {
		return false
	}
	p = clean(p)
	if p == "/dev/null" {
		return false
	}
	if _, ok := f.Read(p); !ok {
		return false
	}
	f.mu.Lock()
	if _, ok := f.over[p]; !ok && len(f.over)+len(f.overDirs) >= overlayEntryCap {
		f.mu.Unlock()
		return false
	}
	if old := f.over[p]; old != nil {
		f.overSize -= int64(len(*old))
	}
	f.over[p] = nil
	f.mu.Unlock()
	return true
}

func (f *FS) Mkdir(p string) error {
	if f.readOnly {
		return fmt.Errorf("read-only world")
	}
	if !validWorldPath(p) {
		return fmt.Errorf("invalid or overlong path")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var dirs []string
	for p = clean(p); p != "/"; p = path.Dir(p) {
		if _, ok := f.overDirs[p]; !ok {
			dirs = append(dirs, p)
		}
	}
	if len(f.over)+len(f.overDirs)+len(dirs) > overlayEntryCap {
		return fmt.Errorf("overlay entry limit exceeded")
	}
	for _, dir := range dirs {
		f.overDirs[dir] = true
	}
	return nil
}

func (f *FS) IsDir(p string) bool {
	p = clean(p)
	if p == "/" {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.overDirs[p]; ok {
		return v
	}
	if _, ok := f.w.dirs[p]; ok {
		return true
	}
	pre := p + "/"
	for k, v := range f.over {
		if v != nil && strings.HasPrefix(k, pre) {
			return true
		}
	}
	return false
}

func (f *FS) Exists(p string) bool {
	_, ok := f.Read(p)
	return ok || f.IsDir(p)
}

type entry struct {
	name  string
	isDir bool
	size  int64
}

// List returns a directory's entries, sorted by name.
func (f *FS) List(dir string) ([]entry, error) {
	dir = clean(dir)
	if !f.IsDir(dir) {
		if _, ok := f.Read(dir); ok {
			return nil, fmt.Errorf("%s: Not a directory", dir)
		}
		return nil, fmt.Errorf("%s: No such file or directory", dir)
	}
	names := map[string]bool{}
	for _, n := range f.w.dirs[dir] {
		names[n] = true
	}
	pre := dir + "/"
	if dir == "/" {
		pre = "/"
	}
	f.mu.Lock()
	for k, v := range f.over {
		if strings.HasPrefix(k, pre) {
			rest := k[len(pre):]
			first := strings.SplitN(rest, "/", 2)[0]
			if v != nil || strings.Contains(rest, "/") {
				names[first] = true
			}
		}
	}
	for d := range f.overDirs {
		if strings.HasPrefix(d, pre) {
			names[strings.SplitN(d[len(pre):], "/", 2)[0]] = true
		}
	}
	f.mu.Unlock()
	var out []entry
	for n := range names {
		p := pre + n
		if s, ok := f.Read(p); ok {
			out = append(out, entry{n, false, int64(len(s))})
		} else if f.IsDir(p) {
			out = append(out, entry{n, true, 4096})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// Walk visits every file under root (or root itself if it is a file), in sorted order.
func (f *FS) Walk(root string, maxDepth int, visit func(p string, isDir bool, depth int) bool) error {
	root = clean(root)
	if _, ok := f.Read(root); ok {
		visit(root, false, 0)
		return nil
	}
	if !f.IsDir(root) {
		return fmt.Errorf("%s: No such file or directory", root)
	}
	var rec func(d string, depth int) bool
	rec = func(d string, depth int) bool {
		es, _ := f.List(d)
		for _, e := range es {
			p := path.Join(d, e.name)
			if !visit(p, e.isDir, depth+1) {
				return false
			}
			if e.isDir && (maxDepth < 0 || depth+1 < maxDepth) {
				if !rec(p, depth+1) {
					return false
				}
			}
		}
		return true
	}
	if visit(root, true, 0) && maxDepth != 0 {
		rec(root, 0)
	}
	return nil
}

// Changed lists overlay paths that differ from the base, sorted.
func (f *FS) Changed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k, v := range f.over {
		b, inBase := f.w.files[k]
		if v == nil && inBase || v != nil && (!inBase || *v != b) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// fileInfo is the fixed, host-free metadata every path reports.
type fileInfo struct {
	name  string
	size  int64
	isDir bool
}

func (i fileInfo) Name() string { return i.name }
func (i fileInfo) Size() int64  { return i.size }
func (i fileInfo) Mode() fs.FileMode {
	if i.isDir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (i fileInfo) ModTime() time.Time { return epoch }
func (i fileInfo) IsDir() bool        { return i.isDir }
func (i fileInfo) Sys() any           { return nil }

func (f *FS) Stat(p string) (fs.FileInfo, error) {
	p = clean(p)
	if s, ok := f.Read(p); ok {
		return fileInfo{path.Base(p), int64(len(s)), false}, nil
	}
	if f.IsDir(p) {
		return fileInfo{path.Base(p), 4096, true}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
}

var errNotExist = errors.New("No such file or directory")

// Delta is an independent snapshot of changed files. A nil value is a deletion.
func (f *FS) Delta() map[string]*string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]*string)
	for p, v := range f.over {
		base, exists := f.w.files[p]
		if v == nil {
			if exists {
				out[p] = nil
			}
			continue
		}
		if !exists || *v != base {
			s := *v
			out[p] = &s
		}
	}
	return out
}

func (w *World) addSystemFiles() {
	w.files["/dev/null"] = ""
	for _, name := range commandNames {
		w.files["/bin/"+name] = "AgentOS virtual command\n"
	}
	w.files["/etc/os-release"] = "NAME=\"AgentOS\"\n"
	w.files["/etc/hostname"] = "agentos\n"
	w.files["/etc/passwd"] = "agent:x:1000:1000:Agent:/home/agent:/bin/bash\n"
	// Keep otherwise empty directories in the image index.
	w.files["/home/agent/.keep"] = ""
	w.files["/tmp/.keep"] = ""
	w.files["/work/tauceti/.keep"] = ""
}
