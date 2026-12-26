//go:build !linux

package main

import (
	"context"
	"errors"
	"io"
)

type target struct{ what, address string }

type checkedProxy struct{ socket, second, key, private string }

func serveBox(context.Context, string, string, string, uint64, string, string) error {
	return errors.New("the box needs Linux")
}

func checkBox(context.Context, io.Writer, string, string, string, []target, []string, checkedProxy) bool {
	return false
}
