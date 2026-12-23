package main

import (
	"io"
	"os"
)

func copyBytes(from, to string) error {
	in, e := os.Open(from)
	if e != nil {
		return e
	}
	defer in.Close()
	out, e := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	// A file still being written to could grow for ever.
	_, e = io.Copy(out, io.LimitReader(in, maxShelfFile+1))
	if c := out.Close(); e == nil {
		e = c
	}
	return e
}
