//go:build !darwin && !windows

package main

func copyFile(from, to string) error { return copyBytes(from, to) }
func fromElsewhere(string)           {}
