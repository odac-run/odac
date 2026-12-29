//go:build !unix

package backup

import "os"

func ownerOf(os.FileInfo) (uid, gid int, ok bool) { return 0, 0, false }

func sameDevice(string, string) bool { return false }
