//go:build !unix

package persistence

import "os"

// Fail closed where POSIX ownership/0600 semantics cannot be verified. An ACL-
// aware implementation is required before using this store on such platforms.
func ownedByUser(os.FileInfo) bool              { return false }
func openRegular(path string) (*os.File, error) { return os.Open(path) }
