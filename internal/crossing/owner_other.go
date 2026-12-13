//go:build !unix

package crossing

import "os"

type owner struct{ uid, gid int }

func ownerOf(os.FileInfo) (owner, bool) { return owner{}, false }
