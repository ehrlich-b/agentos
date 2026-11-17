package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

type imageFile struct {
	name string
	data []byte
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
	var files []imageFile
	seen := map[string]bool{}
	for _, spec := range adds {
		name, rest, ok := strings.Cut(spec, "=")
		if !ok || name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
			return fmt.Errorf("invalid add: %s", spec)
		}
		dir, patterns, has := strings.Cut(rest, ":")
		var globs []string
		if has {
			globs = strings.Split(patterns, ",")
		}
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel, e := filepath.Rel(dir, p)
			if e != nil {
				return e
			}
			rel = filepath.ToSlash(rel)
			if has {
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
			data, e := os.ReadFile(p)
			if e != nil {
				return e
			}
			if !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
				return nil
			}
			target := path.Join(name, rel)
			if seen[target] {
				return fmt.Errorf("duplicate image path %s", target)
			}
			seen[target] = true
			files = append(files, imageFile{target, data})
			return nil
		})
		if err != nil {
			return err
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	f, e := os.Create(out)
	if e != nil {
		return e
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, v := range files {
		if e = tw.WriteHeader(&tar.Header{Name: v.name, Mode: 0644, Size: int64(len(v.data)), ModTime: epoch, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); e != nil {
			return e
		}
		if _, e = tw.Write(v.data); e != nil {
			return e
		}
	}
	if e = tw.Close(); e != nil {
		return e
	}
	return gz.Close()
}
