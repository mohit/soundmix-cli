//go:build !unix

package cmd

import "os"

// ownedByCurrentUser has no portable owner check here; NTFS access lists
// decide who can read the file.
func ownedByCurrentUser(os.FileInfo) bool { return true }
