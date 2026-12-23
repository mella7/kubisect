package manifest

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Load reads files, directories and "-" for stdin, and cleans the result.
func Load(paths []string, stdin io.Reader) (*Set, error) {
	all := &Set{}
	for _, path := range paths {
		files := []string{path}
		if path != "-" {
			info, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			if info.IsDir() {
				if files, err = filesIn(path); err != nil {
					return nil, err
				}
			}
		}
		for _, file := range files {
			set, err := readFile(file, stdin)
			if err != nil {
				return nil, err
			}
			all.Notes = append(all.Notes, set.Notes...)
			for _, o := range set.Objects {
				if all.Put(o) {
					all.Notes = append(all.Notes, fmt.Sprintf("%s is defined twice, the last one is used", o.Key))
				}
			}
		}
	}
	Clean(all)
	if len(all.Objects) == 0 {
		return nil, fmt.Errorf("%s: no Kubernetes objects found", strings.Join(paths, ", "))
	}
	return all, nil
}

func readFile(path string, stdin io.Reader) (*Set, error) {
	if path == "-" {
		if stdin == nil {
			return nil, errors.New("nothing to read on stdin")
		}
		return Parse(stdin, "stdin")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return Parse(file, path)
}

func filesIn(dir string) ([]string, error) {
	for _, name := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return nil, fmt.Errorf("%s is a kustomization, render it first: <(kubectl kustomize %s)", dir, dir)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "Chart.yaml")); err == nil {
		return nil, fmt.Errorf("%s is a Helm chart, render it first: <(helm template RELEASE %s -f VALUES)", dir, dir)
	}
	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && slices.Contains([]string{".yaml", ".yml", ".json"}, filepath.Ext(path)) {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}
