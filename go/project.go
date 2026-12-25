package main

import (
	"fmt"
	"io/fs"
	"path"
	"strings"
)

type projectSpec struct {
	Root            string            `json:"root,omitempty"`
	ID              string            `json:"id,omitempty"`
	AllowedHomes    []string          `json:"allowed_homes,omitempty"`
	RoadmapHomes    map[string]string `json:"roadmap_homes,omitempty"`
	DependencyRoots []string          `json:"dependency_roots,omitempty"`
}

func (p projectSpec) root() string {
	if p.Root == "" {
		return workDir
	}
	return p.Root
}

func validAbsoluteWorldPath(name string) bool {
	return path.IsAbs(name) && clean(name) == name && validWorldPath(name) && !strings.ContainsRune(name, '\\')
}

func validRelativeProjectPath(name string) bool {
	return fs.ValidPath(name) && validWorldPath(name) && !strings.ContainsRune(name, '\\')
}

func (p projectSpec) validArea(home string) bool {
	if !validRelativeProjectPath(home) || bannedArea(home) {
		return false
	}
	for _, allowed := range p.AllowedHomes {
		if allowed == "." || home == allowed || strings.HasPrefix(home, allowed+"/") {
			return true
		}
	}
	return false
}

func (p projectSpec) validate() error {
	if p.Root != "" && !validAbsoluteWorldPath(p.Root) {
		return fmt.Errorf("project.root must be a clean absolute virtual path")
	}
	if strings.TrimSpace(p.ID) != p.ID || strings.ContainsRune(p.ID, '\x00') {
		return fmt.Errorf("invalid project.id")
	}
	for _, home := range p.AllowedHomes {
		if !validRelativeProjectPath(home) || bannedArea(home) {
			return fmt.Errorf("invalid project.allowed_homes entry %q", home)
		}
	}
	for prefix, home := range p.RoadmapHomes {
		if prefix == "." || !validRelativeProjectPath(prefix) || !p.validArea(home) {
			return fmt.Errorf("invalid project.roadmap_homes mapping %q to %q", prefix, home)
		}
	}
	for _, root := range p.DependencyRoots {
		if !validAbsoluteWorldPath(root) {
			return fmt.Errorf("invalid project.dependency_roots entry %q", root)
		}
	}
	return nil
}

func (p projectSpec) sourceRoots() []string {
	return append([]string{p.root()}, p.DependencyRoots...)
}
