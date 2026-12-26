//go:build !windows

package policy

import "path/filepath"

func resolveExistingPath(p string) (string, error) {
	return filepath.EvalSymlinks(p)
}
