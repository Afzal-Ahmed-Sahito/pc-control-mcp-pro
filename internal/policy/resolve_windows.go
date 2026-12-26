//go:build windows

package policy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// resolveExistingPath resolves an existing path to its canonical target on Windows,
// following NTFS junctions, mount points, and symlinks via GetFinalPathNameByHandleW.
// Go's filepath.EvalSymlinks on Windows can return NTFS junction paths unresolved.
func resolveExistingPath(p string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(
		ptr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return "", os.ErrNotExist
		}
		if evalPath, evalErr := filepath.EvalSymlinks(p); evalErr == nil {
			return evalPath, nil
		}
		return "", err
	}
	defer windows.CloseHandle(h)

	// FILE_NAME_NORMALIZED | VOLUME_NAME_DOS == 0 in Win32 GetFinalPathNameByHandleW.
	const finalPathNormalizedDOS uint32 = 0
	buf := make([]uint16, 260)
	for {
		n, gErr := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), finalPathNormalizedDOS)
		if gErr != nil {
			if evalPath, evalErr := filepath.EvalSymlinks(p); evalErr == nil {
				return evalPath, nil
			}
			return "", gErr
		}
		if n == 0 {
			return filepath.EvalSymlinks(p)
		}
		if int(n) < len(buf) {
			return stripWindowsFinalPathPrefix(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n+1)
	}
}

func stripWindowsFinalPathPrefix(s string) string {
	if !strings.HasPrefix(s, `\\?\`) {
		return s
	}
	rest := s[4:]
	if len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`) {
		return `\\` + rest[4:]
	}
	if len(rest) >= 3 && isASCIIAlpha(rest[0]) && rest[1] == ':' && rest[2] == '\\' {
		return rest
	}
	return s
}
