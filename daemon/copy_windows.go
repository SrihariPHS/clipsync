package main

import "os"

func copyFile(from, to string) error { return copyBytes(from, to) }

// fromElsewhere marks a file as downloaded, so Windows checks a program before opening it.
func fromElsewhere(path string) {
	os.WriteFile(path+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0600)
}
