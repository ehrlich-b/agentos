package main

// The simulacrum's files share a read-only image and immutable overlay snapshots.
// Nothing here touches the host filesystem after the base is loaded.

import (
	"archive/tar"
	"compress/gzip"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	workDir         = "/work"
	virtualHostname = "agentos"
)

type World struct {
	files         map[string]string   // absolute path -> text
	dirs          map[string][]string // absolute dir -> sorted child names
	bytes         int64
	search        searchIndex
	cwd           string
	modTimes      map[string]time.Time
	latestModTime time.Time
}

// LoadWorld reads text files and directories from a .tar.gz into /work.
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
	w := &World{files: map[string]string{}, dirs: map[string][]string{}, modTimes: map[string]time.Time{}}
	tr := tar.NewReader(gz)
	// Pack small files into bounded slabs. Strings already handed to the world
	// keep their bytes when the builder appends another file or starts a new slab.
	const slabSize = 4 << 20
	var slab strings.Builder
	buffer := make([]byte, 32<<10)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
			continue
		}
		name := path.Clean(h.Name)
		if strings.HasPrefix(name, "/") || name == ".." || strings.HasPrefix(name, "../") {
			return nil, fmt.Errorf("invalid image path %q", h.Name)
		}
		p := path.Join("/work", name)
		if !h.ModTime.IsZero() {
			w.modTimes[p] = h.ModTime
		}
		if h.Typeflag == tar.TypeDir {
			w.dirs[p] = nil
			continue
		}
		var text string
		if h.Size > 0 {
			storage := &slab
			if h.Size > slabSize {
				// Grow on actual input for large members, since the advertised
				// size could be bogus or the archive could be truncated.
				storage = new(strings.Builder)
			} else if h.Size > int64(slab.Cap()-slab.Len()) {
				capacity := slabSize
				if slab.Cap() == 0 {
					capacity = max(32<<10, int(h.Size))
				}
				slab.Reset()
				slab.Grow(capacity)
			}
			start := storage.Len()
			if _, err := io.CopyBuffer(storage, tr, buffer); err != nil {
				return nil, err
			}
			text = storage.String()[start:]
		}
		w.files[p] = text
		w.bytes += int64(len(text))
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

func (s worldSpec) load() (*World, error) {
	w, err := LoadWorld(s.Image)
	if err != nil {
		return nil, err
	}
	if s.CWD != "" {
		if _, ok := w.dirs[s.CWD]; !ok {
			return nil, fmt.Errorf("world.cwd %q is not a directory in the image", s.CWD)
		}
		w.cwd = s.CWD
	}
	return w, nil
}

func (w *World) workingDirectory() string {
	if w.cwd != "" {
		return w.cwd
	}
	return workDir
}

func (w *World) index() {
	w.latestModTime = epoch
	for _, modified := range w.modTimes {
		if modified.After(w.latestModTime) {
			w.latestModTime = modified
		}
	}
	dirs := map[string][]string{"/": {"work"}, workDir: nil}
	seen := map[string]struct{}{workDir: {}}
	addParents := func(p string) {
		for p != "/" {
			if _, ok := seen[p]; ok {
				break
			}
			seen[p] = struct{}{}
			dir, name := path.Split(p)
			dir = clean(dir)
			dirs[dir] = append(dirs[dir], name)
			p = dir
		}
	}
	for p := range w.dirs {
		if _, ok := dirs[p]; !ok {
			dirs[p] = nil
		}
		addParents(p)
	}
	for p := range w.files {
		addParents(p)
	}
	for _, names := range dirs {
		sort.Strings(names)
	}
	w.dirs = dirs
	w.search = buildSearchIndex(w.files)
}

func (w *World) visibleBelow(p, root string) bool {
	for p = path.Dir(p); p != root; p = path.Dir(p) {
		if _, isFile := w.files[p]; isFile {
			return false
		}
	}
	return true
}

func clean(p string) string {
	p = path.Clean("/" + p)
	return p
}

// FS is a virtual filesystem view. Its overlay nodes are immutable and can
// belong to several views. Authentication and provider clients live outside it.
type FS struct {
	worldView
	readOnly bool
	shellMu  sync.Mutex // serializes scripts and their rollback
	mu       sync.Mutex

	overSize    int64
	overEntries int
	clock       time.Time
	revision    worldRevision
	forkedFrom  worldRevision
	forkBase    *overlayNode
	adoptionKey *[32]byte
}

type worldView struct {
	w       *World
	overlay *overlayNode
}

type overlayEntry struct {
	file     *string // nil with fileSet is a deletion
	fileSet  bool
	dir      bool
	dirSet   bool
	modified time.Time
}

// Each update copies its search path through this treap. Untouched branches
// and file bytes stay shared, even after the parent and its forks diverge.
type overlayNode struct {
	left, right *overlayNode
	path        string
	priority    uint64
	entry       overlayEntry
}

var overlaySeed = maphash.MakeSeed()

func (n *overlayNode) get(p string) overlayEntry {
	for n != nil {
		switch {
		case p == n.path:
			return n.entry
		case p < n.path:
			n = n.left
		default:
			n = n.right
		}
	}
	return overlayEntry{}
}

func (n *overlayNode) put(p string, entry overlayEntry) *overlayNode {
	if n == nil {
		return &overlayNode{path: p, priority: maphash.String(overlaySeed, p), entry: entry}
	}
	next := *n
	switch {
	case p == n.path:
		next.entry = entry
	case p < n.path:
		child := n.left.put(p, entry)
		next.left = child
		if child.priority < next.priority {
			next.left, child.right = child.right, &next
			return child
		}
	default:
		child := n.right.put(p, entry)
		next.right = child
		if child.priority < next.priority {
			next.right, child.left = child.left, &next
			return child
		}
	}
	return &next
}

// visit enumerates entries in the half-open path range [start, end).
// An empty end leaves the upper end open.
func (n *overlayNode) visit(start, end string, visit func(string, overlayEntry)) {
	if n == nil {
		return
	}
	if n.path > start {
		n.left.visit(start, end, visit)
	}
	if (end == "" || n.path < end) && n.path >= start {
		visit(n.path, n.entry)
	}
	if end == "" || n.path < end {
		n.right.visit(start, end, visit)
	}
}

type worldRevision struct {
	id, version uint64
}

var worldIDs atomic.Uint64

func (r worldRevision) appendTo(buf []byte) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(buf, r.id), r.version)
}

func (r worldRevision) digest() string {
	var buf [16]byte
	sum := sha256.Sum256(r.appendTo(buf[:0]))
	return hex.EncodeToString(sum[:])
}

const overlayCap = 64 << 20
const overlayEntryCap = 8192
const pathCap = 4096

func validWorldPath(p string) bool {
	return len(p) <= pathCap && !strings.ContainsRune(p, '\x00')
}

func NewFS(w *World) *FS {
	clock := w.latestModTime
	if clock.IsZero() {
		clock = epoch
	}
	return &FS{worldView: worldView{w: w}, clock: clock, revision: worldRevision{id: worldIDs.Add(1)}}
}

// Fork snapshots the current virtual files and metadata in constant time.
// The child gets a fresh identity and starts without any adoption authority.
func (f *FS) Fork() *FS {
	f.shellMu.Lock()
	defer f.shellMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	return &FS{
		worldView: f.worldView, readOnly: f.readOnly,
		overSize: f.overSize, overEntries: f.overEntries, clock: f.clock,
		revision: worldRevision{id: worldIDs.Add(1)}, forkedFrom: f.revision, forkBase: f.overlay,
	}
}

// WorldCheckpoint keeps an immutable snapshot of an FS.
type WorldCheckpoint struct {
	snapshot *FS
}

// Checkpoint shares the immutable image and overlay with the source.
func (f *FS) Checkpoint() *WorldCheckpoint {
	return &WorldCheckpoint{snapshot: f.Fork()}
}

// Fork gives each caller an isolated view with the checkpoint's contents and limits.
func (c *WorldCheckpoint) Fork() *FS {
	return c.snapshot.Fork()
}

// Digest identifies this in-process revision, including its world identity.
func (f *FS) Digest() string {
	f.shellMu.Lock()
	defer f.shellMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revision.digest()
}

// GrantAdoption is a host operation that approves the current revision of a
// direct child against the parent's named revision. The grant is a bearer
// capability scoped to those two revisions.
func (f *FS) GrantAdoption(child *FS, expectedParentDigest string) (string, error) {
	unlock, err := f.lockAdoption(child)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := f.checkAdoptionLocked(child, expectedParentDigest); err != nil {
		return "", err
	}
	if f.adoptionKey == nil {
		key := new([32]byte)
		if _, err := rand.Read(key[:]); err != nil {
			return "", err
		}
		f.adoptionKey = key
	}
	return f.grantDigestLocked(child), nil
}

// Adopt atomically publishes the approved child's writes and metadata.
// Both views remain independent and the parent's capability key stays local.
func (f *FS) Adopt(child *FS, expectedParentDigest, grantDigest string) error {
	unlock, err := f.lockAdoption(child)
	if err != nil {
		return err
	}
	defer unlock()
	if err := f.checkAdoptionLocked(child, expectedParentDigest); err != nil {
		return err
	}
	if grantDigest == "" || f.adoptionKey == nil ||
		!hmac.Equal([]byte(grantDigest), []byte(f.grantDigestLocked(child))) {
		return errors.New("adoption grant does not match")
	}
	// The parent is still at the fork point, so the approved overlay is its
	// snapshot plus the child's edits. Publishing the root also preserves
	// deletions and touches without replaying them against a live filesystem.
	f.overlay, f.overSize, f.overEntries, f.clock = child.overlay, child.overSize, child.overEntries, child.clock
	f.revision.version++
	return nil
}

func (f *FS) lockAdoption(child *FS) (func(), error) {
	if child == nil || child == f {
		return nil, errors.New("adoption requires a direct fork")
	}
	first, second := f, child
	if first.revision.id > second.revision.id {
		first, second = second, first
	}
	first.shellMu.Lock()
	second.shellMu.Lock()
	first.mu.Lock()
	second.mu.Lock()
	return func() {
		second.mu.Unlock()
		first.mu.Unlock()
		second.shellMu.Unlock()
		first.shellMu.Unlock()
	}, nil
}

func (f *FS) checkAdoptionLocked(child *FS, expectedParentDigest string) error {
	if f.readOnly {
		return errors.New("read-only world")
	}
	if child.forkedFrom.id != f.revision.id {
		return errors.New("adoption requires a direct fork")
	}
	if child.forkedFrom != f.revision || expectedParentDigest != f.revision.digest() {
		return errors.New("parent revision moved")
	}
	return nil
}

func (f *FS) grantDigestLocked(child *FS) string {
	var buf [32]byte
	mac := hmac.New(sha256.New, f.adoptionKey[:])
	mac.Write(child.revision.appendTo(f.revision.appendTo(buf[:0])))
	return hex.EncodeToString(mac.Sum(nil))
}

// QueryWorlds finds files containing literal pattern bytes. Each result
// contains sorted, absolute paths for the world at the same input index.
// Shared image and overlay text is searched once, then each view resolves
// which matching versions are visible through its own edits and deletions.
func QueryWorlds(worlds []*FS, pattern string) [][]string {
	type imageMatches struct {
		paths   map[string]bool // candidate path -> whether the image also matches
		sorted  []string
		visited map[*overlayNode]bool
	}
	views := make([]worldView, len(worlds))
	images := make(map[*World]*imageMatches)
	textMatches := make(map[*string]bool)
	var addOverlay func(*overlayNode, *imageMatches)
	addOverlay = func(node *overlayNode, matches *imageMatches) {
		if node == nil || matches.visited[node] {
			return
		}
		matches.visited[node] = true
		if file := node.entry.file; file != nil {
			match, seen := textMatches[file]
			if !seen {
				match = strings.Contains(*file, pattern)
				textMatches[file] = match
			}
			if match {
				if _, exists := matches.paths[node.path]; !exists {
					matches.paths[node.path] = false
				}
			}
		}
		addOverlay(node.left, matches)
		addOverlay(node.right, matches)
	}
	for i, f := range worlds {
		if f == nil {
			continue
		}
		f.shellMu.Lock()
		f.mu.Lock()
		view := f.worldView
		f.mu.Unlock()
		f.shellMu.Unlock()
		views[i] = view
		matches := images[view.w]
		if matches == nil {
			matches = &imageMatches{paths: make(map[string]bool), visited: make(map[*overlayNode]bool)}
			for p, data := range view.w.files {
				if strings.Contains(data, pattern) {
					matches.paths[p] = true
				}
			}
			images[view.w] = matches
		}
		addOverlay(view.overlay, matches)
	}
	for _, matches := range images {
		for p := range matches.paths {
			matches.sorted = append(matches.sorted, p)
		}
		slices.Sort(matches.sorted)
	}
	out := make([][]string, len(worlds))
	for i, view := range views {
		if view.w == nil {
			continue
		}
		matches := images[view.w]
		for _, p := range matches.sorted {
			entry := view.overlay.get(p)
			match := matches.paths[p]
			if entry.fileSet {
				match = textMatches[entry.file]
			}
			if match && view.visible(p) {
				out[i] = append(out[i], p)
			}
		}
	}
	return out
}

// saveOverlay captures the virtual files and metadata before interpreting a
// script. The caller serializes scripts and waits for its pipelines to finish.
func (f *FS) saveOverlay() func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	overlay, entries, size, clock := f.overlay, f.overEntries, f.overSize, f.clock
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.overlay != overlay {
			f.overlay, f.overEntries, f.overSize, f.clock = overlay, entries, size, clock
			f.revision.version++
		}
	}
}

// markModified runs with mu held. Each overlay has its own virtual clock.
func (f *FS) markModified(paths ...string) {
	f.clock = f.clock.Add(time.Nanosecond)
	for _, p := range paths {
		entry := f.overlay.get(p)
		entry.modified = f.clock
		f.overlay = f.overlay.put(p, entry)
	}
}

func (f *FS) Read(p string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.worldView.read(clean(p))
}

func (v worldView) read(p string) (string, bool) {
	if p == "/dev/null" {
		return "", true
	}
	return v.file(p, v.overlay.get(p))
}

func (v worldView) file(p string, entry overlayEntry) (string, bool) {
	if entry.fileSet {
		if entry.file == nil {
			return "", false
		}
		return *entry.file, true
	}
	s, ok := v.w.files[p]
	return s, ok
}

func (f *FS) hasOverlay() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.overEntries != 0
}

// searchFile reports whether a visited file still needs a content check. An
// overlay write supersedes any posting for the same path in the base index.
func (f *FS) searchFile(p string, baseCandidate bool) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if entry := f.overlay.get(p); entry.fileSet {
		return f.worldView.file(p, entry)
	}
	return f.w.files[p], baseCandidate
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
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.worldView.isDir(p) {
		return fmt.Errorf("%s: Is a directory", p)
	}
	if !f.worldView.isDir(path.Dir(p)) {
		return fmt.Errorf("%s: No such file or directory", p)
	}
	entry := f.overlay.get(p)
	if !entry.fileSet && f.overEntries >= overlayEntryCap {
		return fmt.Errorf("overlay entry limit exceeded")
	}
	var oldSize int64
	if entry.file != nil {
		oldSize = int64(len(*entry.file))
	}
	newSize := f.overSize - oldSize + int64(len(s))
	if newSize > overlayCap {
		return fmt.Errorf("%s: No space left on device", p)
	}
	_, existed := f.worldView.file(p, entry)
	if !entry.fileSet {
		f.overEntries++
	}
	f.overSize = newSize
	f.clock = f.clock.Add(time.Nanosecond)
	entry.file, entry.fileSet, entry.modified = &s, true, f.clock
	f.overlay = f.overlay.put(p, entry)
	if !existed {
		dir := path.Dir(p)
		parent := f.overlay.get(dir)
		parent.modified = f.clock
		f.overlay = f.overlay.put(dir, parent)
	}
	f.revision.version++
	return nil
}

func (f *FS) touch(p string) error {
	if f.readOnly {
		return fmt.Errorf("read-only world")
	}
	if p == "/dev/null" {
		return nil
	}
	f.mu.Lock()
	if _, err := f.statLocked(p); err == nil {
		f.markModified(p)
		f.revision.version++
		f.mu.Unlock()
		return nil
	}
	f.mu.Unlock()
	return f.Write(p, "")
}

func (f *FS) RemoveTreeEntry(p string) {
	if f.readOnly {
		return
	}
	p = clean(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.worldView.isDir(p) {
		f.removeLocked(p)
		return
	}
	entry := f.overlay.get(p)
	if !entry.dirSet {
		if f.overEntries >= overlayEntryCap {
			return
		}
		f.overEntries++
	}
	entry.dir, entry.dirSet, entry.modified = false, true, time.Time{}
	f.overlay = f.overlay.put(p, entry)
	f.markModified(path.Dir(p))
	f.revision.version++
}

func (f *FS) Remove(p string) bool {
	if f.readOnly {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.removeLocked(clean(p))
}

func (f *FS) removeLocked(p string) bool {
	if p == "/dev/null" {
		return false
	}
	entry := f.overlay.get(p)
	if _, ok := f.worldView.file(p, entry); !ok {
		return false
	}
	if !entry.fileSet {
		if f.overEntries >= overlayEntryCap {
			return false
		}
		f.overEntries++
	}
	if entry.file != nil {
		f.overSize -= int64(len(*entry.file))
	}
	entry.file, entry.fileSet = nil, true
	f.overlay = f.overlay.put(p, entry)
	f.revision.version++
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
		if !f.worldView.isDir(p) {
			if _, exists := f.worldView.read(p); exists {
				return fmt.Errorf("%s: Not a directory", p)
			}
			dirs = append(dirs, p)
		}
	}
	if f.overEntries+len(dirs) > overlayEntryCap {
		return fmt.Errorf("overlay entry limit exceeded")
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		dir := dirs[i]
		entry := f.overlay.get(dir)
		if !entry.dirSet {
			f.overEntries++
		}
		entry.dir, entry.dirSet = true, true
		f.overlay = f.overlay.put(dir, entry)
		f.markModified(dir, path.Dir(dir))
	}
	if len(dirs) != 0 {
		f.revision.version++
	}
	return nil
}

func (f *FS) IsDir(p string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.worldView.isDir(clean(p))
}

func (v worldView) isDir(p string) bool {
	if p == "/" {
		return true
	}
	if entry := v.overlay.get(p); entry.dirSet {
		return entry.dir
	}
	_, ok := v.w.dirs[p]
	return ok
}

// visible follows directory traversal rules, including files masking a dir.
func (v worldView) visible(p string) bool {
	for p = path.Dir(p); p != "/"; p = path.Dir(p) {
		if _, file := v.read(p); file || !v.isDir(p) {
			return false
		}
	}
	return true
}

func (f *FS) Exists(p string) bool {
	p = clean(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.worldView.read(p)
	return ok || f.worldView.isDir(p)
}

type entry struct {
	name  string
	isDir bool
	size  int64
}

// List returns a directory's entries, sorted by name.
func (f *FS) List(dir string) ([]entry, error) {
	dir = clean(dir)
	f.mu.Lock()
	view := f.worldView
	f.mu.Unlock()
	if !view.isDir(dir) {
		if _, ok := view.read(dir); ok {
			return nil, fmt.Errorf("%s: Not a directory", dir)
		}
		return nil, fmt.Errorf("%s: No such file or directory", dir)
	}
	names := map[string]bool{}
	for _, n := range view.w.dirs[dir] {
		names[n] = true
	}
	pre := strings.TrimSuffix(dir, "/") + "/"
	// '/' sorts immediately before '0', bounding the subtree's path prefix.
	view.overlay.visit(pre, pre[:len(pre)-1]+"0", func(p string, entry overlayEntry) {
		if p != pre && (entry.fileSet || entry.dirSet) {
			name, _, _ := strings.Cut(p[len(pre):], "/")
			names[name] = true
		}
	})
	var out []entry
	for n := range names {
		p := pre + n
		if s, ok := view.read(p); ok {
			out = append(out, entry{n, false, int64(len(s))})
		} else if view.isDir(p) {
			out = append(out, entry{n, true, 4096})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// Walk visits every file under root (or root itself if it is a file), in sorted order.
func (f *FS) Walk(root string, maxDepth int, visit func(p string, isDir bool, depth int) bool) error {
	return f.walk(root, maxDepth, func(p string, isDir bool, depth int) walkAction {
		if !visit(p, isDir, depth) {
			return stopWalk
		}
		return descend
	})
}

type walkAction uint8

const (
	descend walkAction = iota
	skipChildren
	stopWalk
)

func (f *FS) walk(root string, maxDepth int, visit func(p string, isDir bool, depth int) walkAction) error {
	root = clean(root)
	info, err := f.Stat(root)
	if err != nil {
		return fmt.Errorf("%s: No such file or directory", root)
	}
	var rec func(string, bool, int) bool
	rec = func(p string, isDir bool, depth int) bool {
		action := visit(p, isDir, depth)
		if action == stopWalk {
			return false
		}
		if action == descend && isDir && (maxDepth < 0 || depth < maxDepth) {
			es, _ := f.List(p)
			for _, e := range es {
				if !rec(path.Join(p, e.name), e.isDir, depth+1) {
					return false
				}
			}
		}
		return true
	}
	rec(root, info.IsDir(), 0)
	return nil
}

// Changed lists paths with file changes since the image or fork point, sorted.
func (f *FS) Changed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	f.visitDeltaLocked(func(p string, _ *string) { out = append(out, p) })
	return out
}

func (f *FS) visitDeltaLocked(visit func(string, *string)) {
	base := worldView{w: f.w, overlay: f.forkBase}
	f.overlay.visit("", "", func(p string, entry overlayEntry) {
		if !entry.fileSet {
			return
		}
		before, existed := base.read(p)
		if entry.file == nil && existed || entry.file != nil && (!existed || *entry.file != before) {
			visit(p, entry.file)
		}
	})
}

// fileInfo carries virtual metadata without consulting the host filesystem.
type fileInfo struct {
	name     string
	size     int64
	mode     fs.FileMode
	modified time.Time
}

func (i fileInfo) Name() string       { return i.name }
func (i fileInfo) Size() int64        { return i.size }
func (i fileInfo) Mode() fs.FileMode  { return i.mode }
func (i fileInfo) ModTime() time.Time { return i.modified }
func (i fileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fileInfo) Sys() any           { return nil }

func (f *FS) modifiedLocked(p string) time.Time {
	if modified := f.overlay.get(p).modified; !modified.IsZero() {
		return modified
	}
	if modified, ok := f.w.modTimes[p]; ok {
		return modified
	}
	return epoch
}

func (f *FS) Stat(p string) (fs.FileInfo, error) {
	p = clean(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statLocked(p)
}

func (f *FS) statLocked(p string) (fs.FileInfo, error) {
	if s, ok := f.worldView.read(p); ok {
		mode := fs.FileMode(0o644)
		if p == "/dev/null" {
			mode = fs.ModeDevice | fs.ModeCharDevice | 0o666
		}
		return fileInfo{path.Base(p), int64(len(s)), mode, f.modifiedLocked(p)}, nil
	}
	if f.worldView.isDir(p) {
		return fileInfo{path.Base(p), 4096, fs.ModeDir | 0o755, f.modifiedLocked(p)}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
}

var errNotExist = errors.New("No such file or directory")

// Delta snapshots file changes since the image or fork point. Nil is a deletion.
func (f *FS) Delta() map[string]*string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]*string)
	f.visitDeltaLocked(func(p string, value *string) {
		if value == nil {
			out[p] = nil
		} else {
			copy := *value
			out[p] = &copy
		}
	})
	return out
}

func (w *World) addSystemFiles() {
	w.files["/dev/null"] = ""
	for _, name := range commandNames {
		w.files["/bin/"+name] = "AgentOS virtual command\n"
		w.files["/usr/bin/"+name] = w.files["/bin/"+name]
	}
	w.files["/etc/os-release"] = "NAME=\"AgentOS\"\n"
	w.files["/etc/hostname"] = virtualHostname + "\n"
	w.files["/etc/passwd"] = "agent:x:1000:1000:Agent:/home/agent:/bin/bash\n"
	// Keep otherwise empty directories in the image index.
	w.files["/home/agent/.keep"] = ""
	w.files["/tmp/.keep"] = ""
}
