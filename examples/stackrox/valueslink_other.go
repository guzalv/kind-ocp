//go:build !unix

package main

import "os"

// Link counts have no portable representation here; every supported
// runtime (macOS, Linux) is unix, where the check is enforced.

func checkValuesLinkCount(string, os.FileInfo) error { return nil }
