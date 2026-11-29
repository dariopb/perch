//go:build !unix

package main

import "errors"

func lockSessions(string) (func(), error) {
	return nil, errors.New("managed persistent sessions currently require Unix; use an external TCP endpoint on this platform")
}
