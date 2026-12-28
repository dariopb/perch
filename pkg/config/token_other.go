//go:build !linux

package config

import (
	"os"
	"reflect"
)

func openToken(path string) (*os.File, error) { return os.Open(path) }

// Unix platforms expose Uid in their stat metadata. Fail closed where owner
// identity cannot be verified instead of accepting plaintext secrets.
func tokenOwner(info os.FileInfo) bool {
	v := reflect.ValueOf(info.Sys())
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return false
	}
	uid := v.Elem().FieldByName("Uid")
	return uid.IsValid() && uid.CanUint() && os.Geteuid() >= 0 && uid.Uint() == uint64(os.Geteuid())
}
