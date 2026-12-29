//go:build !linux

package main

import "errors"

func diskFreeBytes(string) (uint64, error) {
	return 0, errors.New("disk checks require Linux")
}
