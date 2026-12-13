//go:build unix

package crossing

import (
	"os"
	"syscall"
)

type owner struct{ uid, gid int }

func ownerOf(fi os.FileInfo) (owner, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return owner{}, false
	}
	return owner{int(st.Uid), int(st.Gid)}, true
}
