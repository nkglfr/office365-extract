//go:build windows

package main

import (
	"encoding/base64"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func longPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if len(p) > 240 && !strings.HasPrefix(p, `\\?\`) {
		if strings.HasPrefix(p, `\\`) {
			return `\\?\UNC\` + p[2:]
		}
		return `\\?\` + p
	}
	return p
}

// setFileTimes sets the file creation / modification / access times.
func setFileTimes(path string, t time.Time) error {
	p, err := windows.UTF16PtrFromString(longPath(path))
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.FILE_WRITE_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	ft := windows.NsecToFiletime(t.UnixNano())
	return windows.SetFileTime(h, &ft, &ft, &ft)
}

func openInExplorer(path string) {
	_ = exec.Command("explorer.exe", path).Start()
}

// protect / unprotect: DPAPI encryption (tied to the Windows account) of stored secrets.
func protect(s string) string {
	if s == "" {
		return ""
	}
	in := []byte(s)
	blob := windows.DataBlob{Size: uint32(len(in)), Data: &in[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&blob, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return ""
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return base64.StdEncoding.EncodeToString(unsafe.Slice(out.Data, out.Size))
}

func unprotect(s string) string {
	if s == "" {
		return ""
	}
	in, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(in) == 0 {
		return ""
	}
	blob := windows.DataBlob{Size: uint32(len(in)), Data: &in[0]}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&blob, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return ""
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return string(unsafe.Slice(out.Data, out.Size))
}
