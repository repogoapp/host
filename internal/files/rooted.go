package files

import (
	"os"
	"path/filepath"
)

type rootedPath struct {
	root  *os.Root
	name  string
	full  string
	limit int64
}

func (s *Service) directory(path string, scope Scope) (*os.Root, string, error) {
	p, err := s.filePath(path, scope, accessList)
	if err != nil {
		return nil, "", err
	}
	// The project folder itself: the open root already is it.
	if p.name == "." {
		return p.root, p.full, nil
	}
	defer p.root.Close()
	root, err := p.root.OpenRoot(p.name)
	return root, p.full, wrap(err)
}

// access is what a path is checked for: reading one file, writing, or listing a folder.
type access int

const (
	accessRead access = iota
	accessWrite
	accessList
)

// filePath pins the checked parent so later path replacements cannot redirect I/O.
func (s *Service) filePath(path string, scope Scope, mode access) (rootedPath, error) {
	var full, base string
	var limit int64
	var err error
	switch mode {
	case accessRead:
		full, base, limit, err = s.containRead(path)
	case accessList:
		full, base, err = s.containList(path)
	default:
		roots, rootsErr := s.resolvedRoots()
		if rootsErr != nil {
			return rootedPath{}, rootsErr
		}
		full, base, err = resolveIn(roots, path, true)
	}
	if err != nil {
		return rootedPath{}, err
	}
	if err := scope.check(full); err != nil {
		return rootedPath{}, err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return rootedPath{}, wrap(err)
	}
	keep := false
	defer func() {
		if !keep {
			root.Close()
		}
	}()
	if scope.Within != "" {
		within, err := filepath.EvalSymlinks(scope.Within)
		if err != nil || !Within(within, full) {
			return rootedPath{}, ErrOutsideScope
		}
		if Within(base, within) && within != base {
			rel, err := filepath.Rel(base, within)
			if err != nil {
				return rootedPath{}, err
			}
			narrow, err := root.OpenRoot(rel)
			if err != nil {
				return rootedPath{}, wrap(err)
			}
			root.Close()
			root, base = narrow, within
		}
	}
	rel, err := filepath.Rel(base, full)
	if err != nil {
		return rootedPath{}, err
	}
	parent := root
	if dir := filepath.Dir(rel); dir != "." {
		if parent, err = root.OpenRoot(dir); err != nil {
			return rootedPath{}, wrap(err)
		}
	} else {
		keep = true
	}
	return rootedPath{root: parent, name: filepath.Base(rel), full: full, limit: limit}, nil
}
