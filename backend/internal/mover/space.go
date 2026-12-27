package mover

import "golang.org/x/sys/unix"

// Statfs reads the room in the file system that holds path; on NFS, the server's.
func Statfs(path string) (Space, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return Space{}, err
	}
	bsize := int64(st.Bsize)
	return Space{Free: int64(st.Bavail) * bsize, Total: int64(st.Blocks) * bsize}, nil
}
