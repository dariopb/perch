package config

import (
	"errors"
	"io"
	"os"
	"strings"
)

// ResolveHTTPToken accepts a runtime token or a private file, never both.
func ResolveHTTPToken(token, file string) (string, error) {
	if token != "" {
		if file != "" {
			return "", errors.New("config: auth-token and auth-token-file are mutually exclusive")
		}
		if len(token) > 64<<10 || strings.TrimSpace(token) == "" || hasControl(token) {
			return "", bad("auth-token")
		}
		return token, nil
	}
	if file != "" {
		token, err := ReadTokenFile(file)
		if err != nil {
			return "", errors.New("config: invalid HTTP token file")
		}
		return token, nil
	}
	return "", nil
}

// ReadTokenFile reads a regular, owner-only token file (at most 64 KiB).
// Symlinks are rejected; Linux additionally uses O_NOFOLLOW on the final path
// component. Parent-directory symlinks are not resolved/rejected. Permissions
// must contain owner-read and no bits outside 0600. Exactly one trailing LF or
// CRLF is removed; other whitespace is preserved, and empty/multiline/NUL
// tokens are rejected. Errors never contain the path or token.
func ReadTokenFile(path string) (string, error) {
	fail := func() (string, error) { return "", errors.New("config: invalid token file") }
	info, err := os.Lstat(path)
	if err != nil || !validTokenMode(info) {
		return fail()
	}
	f, err := openToken(path)
	if err != nil {
		return fail()
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !validTokenMode(opened) || !os.SameFile(info, opened) {
		return fail()
	}
	data, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil || len(data) > 64<<10 {
		return fail()
	}
	token := string(data)
	if strings.HasSuffix(token, "\r\n") {
		token = strings.TrimSuffix(token, "\r\n")
	} else {
		token = strings.TrimSuffix(token, "\n")
	}
	if token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return fail()
	}
	return token, nil
}

func validTokenMode(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode().Perm()&^0600 == 0 && info.Mode().Perm()&0400 != 0 && info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}
