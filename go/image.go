package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

type imageEntry struct {
	data     []byte
	dir      bool
	modified time.Time
}

type imageOmission struct {
	name, reason string
}

type imageOmissions struct {
	total int
	first []imageOmission
}

func (o *imageOmissions) add(name, reason string) {
	const limit = 10
	o.total++
	// Walk order across directories and --add arguments need not be lexical.
	i := sort.Search(len(o.first), func(i int) bool { return o.first[i].name > name })
	if i < limit {
		o.first = slices.Insert(o.first, i, imageOmission{name, reason})
		o.first = o.first[:min(len(o.first), limit)]
	}
}

func (o imageOmissions) report(w io.Writer) {
	fmt.Fprintf(w, "image: omitted %d\n", o.total)
	for _, entry := range o.first {
		fmt.Fprintf(w, "  %q: %s\n", entry.name, entry.reason)
	}
	if more := o.total - len(o.first); more > 0 {
		fmt.Fprintf(w, "  +%d more\n", more)
	}
}

func globMatch(pattern, name string) bool {
	var b strings.Builder
	b.WriteByte('^')
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(pattern[i])))
		}
	}
	b.WriteByte('$')
	ok, _ := regexp.MatchString(b.String(), name)
	return ok
}

func buildImage(out string, adds []string) error {
	return buildImageWithOptions(out, adds, false, os.Stderr)
}

func imageWalkRoot(dir string) string {
	// A trailing slash or /. makes even WalkDir's initial Lstat follow a link.
	// Keep the original path for non-links so "file/" still fails.
	root := dir
	for len(root) > 1 && (strings.HasSuffix(root, "/") || strings.HasSuffix(root, "/.")) {
		root = root[:len(root)-1]
	}
	if root != dir {
		if info, err := os.Lstat(root); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return root
		}
	}
	return dir
}

func buildImageWithOptions(out string, adds []string, strict bool, stderr io.Writer) error {
	entries := map[string]imageEntry{}
	var omitted imageOmissions
	for _, spec := range adds {
		name, rest, ok := strings.Cut(spec, "=")
		if !ok || name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
			return fmt.Errorf("invalid add: %s", spec)
		}
		dir, patterns, has := strings.Cut(rest, ":")
		dir = imageWalkRoot(dir)
		var globs []string
		if has {
			globs = strings.Split(patterns, ",")
		}
		dirs := map[string]fs.DirEntry{}
		addParents := func(target string) error {
			for target != "." {
				if entry, exists := entries[target]; exists {
					if !entry.dir {
						return fmt.Errorf("duplicate image path %s", target)
					}
					break
				}
				info, err := dirs[target].Info()
				if err != nil {
					return err
				}
				entries[target] = imageEntry{dir: true, modified: info.ModTime()}
				target = path.Dir(target)
			}
			return nil
		}
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, e := filepath.Rel(dir, p)
			if e != nil {
				return e
			}
			rel = filepath.ToSlash(rel)
			target := path.Join(name, rel)
			if d.IsDir() {
				dirs[target] = d
			}
			if has && !(d.IsDir() && rel == ".") {
				match := false
				for _, g := range globs {
					if globMatch(g, rel) {
						match = true
						break
					}
				}
				if !match {
					return nil
				}
			}
			switch {
			case d.IsDir():
				return addParents(target)
			case d.Type()&fs.ModeSymlink != 0:
				omitted.add(target, "symlink")
				return nil
			case !d.Type().IsRegular():
				omitted.add(target, "non-regular file")
				return nil
			}
			data, e := os.ReadFile(p)
			if e != nil {
				return e
			}
			if !utf8.Valid(data) {
				omitted.add(target, "invalid UTF-8")
				return nil
			}
			if bytes.IndexByte(data, 0) >= 0 {
				omitted.add(target, "contains NUL")
				return nil
			}
			if _, exists := entries[target]; exists {
				return fmt.Errorf("duplicate image path %s", target)
			}
			info, e := d.Info()
			if e != nil {
				return e
			}
			if e := addParents(path.Dir(target)); e != nil {
				return e
			}
			entries[target] = imageEntry{data: data, modified: info.ModTime()}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if omitted.total > 0 {
		omitted.report(stderr)
		if strict {
			return fmt.Errorf("image: --strict requires all selected entries")
		}
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	f, e := os.Create(out)
	if e != nil {
		return e
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		entry := entries[name]
		header := tar.Header{Name: name, Mode: 0o644, Size: int64(len(entry.data)), ModTime: entry.modified, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if entry.dir {
			header.Name += "/"
			header.Mode = 0o755
			header.Typeflag = tar.TypeDir
		}
		if e = tw.WriteHeader(&header); e != nil {
			return e
		}
		if _, e = tw.Write(entry.data); e != nil {
			return e
		}
	}
	if e = tw.Close(); e != nil {
		return e
	}
	return gz.Close()
}
