//go:build windows

package fusefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/winfsp/cgofuse/fuse"

	"gpix/pkg/vfs"
)

// Supported is true where mounting works: Linux, macOS with macFUSE, Windows
// with WinFsp.
const Supported = true

// cgofuse leaves these two out of its cgo-free Windows build.
const (
	utimeNow  = (1 << 30) - 1
	utimeOmit = (1 << 30) - 2
)

type windowsHandle struct {
	host       *fuse.FileSystemHost
	mountPoint string
	ready      <-chan struct{}
	done       chan struct{}
	err        error // set when the mount ends before it started
	once       sync.Once
}

func (h *windowsHandle) MountPoint() string { return h.mountPoint }

// Wait blocks until the drive is gone, and reports a mount that failed.
func (h *windowsHandle) Wait() error {
	<-h.done
	return h.err
}

func (h *windowsHandle) Unmount() error {
	select {
	case <-h.done: // already gone
		return nil
	case <-h.ready: // WinFsp only accepts the request once it has started
	}
	var err error
	h.once.Do(func() {
		if !h.host.Unmount() {
			err = errors.New("fusefs: unmount failed")
		}
	})
	return err
}

func mountOS(ctx context.Context, v *vfs.FS, opts Options) (Handle, error) {
	if opts.MountPoint == "" {
		return nil, errors.New("fusefs: mount point is required: a free drive letter such as X:, or an empty folder")
	}
	w := &windowsFS{v: v, ro: opts.ReadOnly, ready: make(chan struct{}), handles: map[uint64]*vfs.FileHandle{}}
	h := &windowsHandle{host: fuse.NewFileSystemHost(w), mountPoint: opts.MountPoint, ready: w.ready, done: make(chan struct{})}

	var mountOpts []string
	if opts.Debug {
		mountOpts = []string{"-d"}
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				h.err = fmt.Errorf("%v (WinFsp is installed from https://winfsp.dev)", r) // cgofuse panics without it
			}
			close(h.done)
		}()
		if !h.host.Mount(opts.MountPoint, mountOpts) {
			h.err = fmt.Errorf("fusefs: could not mount %s: is it a free drive letter such as X:?", opts.MountPoint)
		}
	}()
	select {
	case <-w.ready:
	case <-h.done:
		return nil, h.err
	case <-time.After(3 * time.Second): // started without calling Init; carry on
	}
	go func() {
		<-ctx.Done()
		_ = h.Unmount()
	}()
	return h, nil
}

// windowsFS serves the VFS through cgofuse, which talks to WinFsp. Unlike the
// go-fuse layer it is path based: every call carries the whole path.
type windowsFS struct {
	fuse.FileSystemBase
	v     *vfs.FS
	ro    bool
	ready chan struct{}

	mu      sync.Mutex
	handles map[uint64]*vfs.FileHandle // open files by handle id
	last    uint64                     // id of the most recently opened file
}

var _ fuse.FileSystemInterface = (*windowsFS)(nil)

// Init is WinFsp saying the drive is up.
func (w *windowsFS) Init() { close(w.ready) }

// vpath turns a Windows path (\library\all\x.jpg) into the form the VFS uses.
func vpath(p string) string { return vfs.CleanPath(strings.ReplaceAll(p, "\\", "/")) }

// winErr turns an error into the negative errno cgofuse returns.
func winErr(err error) int {
	if err == nil {
		return 0
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return -fuse.ENOENT
	case errors.Is(err, fs.ErrExist):
		return -fuse.EEXIST
	case errors.Is(err, fs.ErrPermission):
		return -fuse.EACCES
	case strings.Contains(err.Error(), "directory not empty"):
		return -fuse.ENOTEMPTY
	case strings.Contains(err.Error(), "is a directory"):
		return -fuse.EISDIR
	}
	return -fuse.EIO
}

func toStat(ni *vfs.NodeInfo) fuse.Stat_t {
	st := fuse.Stat_t{
		Ino:     ni.Ino,
		Nlink:   max(ni.Nlink, 1),
		Uid:     ni.UID,
		Gid:     ni.GID,
		Size:    max(ni.FileSize, 0),
		Blksize: 4096,
		Blocks:  (max(ni.FileSize, 0) + 511) / 512,
	}
	perm := uint32(ni.FileMode.Perm())
	switch {
	case ni.FileMode&fs.ModeSymlink != 0:
		st.Mode = fuse.S_IFLNK | 0o777
	case ni.IsDirFlag:
		st.Mode = fuse.S_IFDIR | perm
	default:
		st.Mode = fuse.S_IFREG | perm
	}
	mt := ni.Mtime
	if mt.IsZero() {
		mt = time.Now()
	}
	at := ni.Atime
	if at.IsZero() {
		at = mt
	}
	st.Atim, st.Mtim, st.Ctim, st.Birthtim = fuse.NewTimespec(at), fuse.NewTimespec(mt), fuse.NewTimespec(mt), fuse.NewTimespec(mt)
	return st
}

func (w *windowsFS) Getattr(p string, st *fuse.Stat_t, fh uint64) int {
	path := vpath(p)
	if h := w.handle(fh); h != nil {
		ni, err := w.v.Lstat(context.Background(), path)
		if err != nil {
			// A file that is still being written exists only in the handle.
			info, serr := h.Stat()
			if serr != nil {
				return winErr(err)
			}
			ni = &vfs.NodeInfo{FileName: info.Name(), FileSize: info.Size(), FileMode: info.Mode(), Mtime: info.ModTime(), Ino: vfs.StableIno(path), Nlink: 1}
		} else {
			ni.FileSize = h.Size()
		}
		*st = toStat(ni)
		return 0
	}
	ni, err := w.v.Lstat(context.Background(), path)
	if err != nil {
		return winErr(err)
	}
	*st = toStat(ni)
	return 0
}

func (w *windowsFS) Statfs(_ string, st *fuse.Statfs_t) int {
	qi, err := w.v.Statfs(context.Background())
	if err != nil {
		return winErr(err)
	}
	*st = fuse.Statfs_t{
		Bsize:   uint64(qi.BlockSize),
		Frsize:  uint64(qi.BlockSize),
		Blocks:  qi.TotalBlocks,
		Bfree:   qi.FreeBlocks,
		Bavail:  qi.AvailBlocks,
		Files:   1_000_000,
		Ffree:   999_000,
		Namemax: 255,
	}
	return 0
}

func (w *windowsFS) Opendir(p string) (int, uint64) {
	ni, err := w.v.Lstat(context.Background(), vpath(p))
	if err != nil {
		return winErr(err), ^uint64(0)
	}
	if !ni.IsDirFlag {
		return -fuse.ENOTDIR, ^uint64(0)
	}
	return 0, 0
}

func (w *windowsFS) Readdir(p string, fill func(name string, st *fuse.Stat_t, ofst int64) bool, ofst int64, fh uint64) int {
	ctx := context.Background()
	path := vpath(p)
	items, err := w.v.ReadDir(ctx, path)
	if err != nil {
		return winErr(err)
	}
	if ni, err := w.v.Lstat(ctx, path); err == nil {
		st := toStat(ni)
		fill(".", &st, 0)
	}
	fill("..", nil, 0)
	for _, it := range items {
		st := toStat(it)
		if !fill(it.FileName, &st, 0) {
			break
		}
	}
	return 0
}

func (w *windowsFS) Open(p string, flags int) (int, uint64) {
	return w.open(p, flags, false, 0)
}

func (w *windowsFS) Create(p string, flags int, mode uint32) (int, uint64) {
	return w.open(p, flags, true, mode)
}

func (w *windowsFS) open(p string, flags int, create bool, mode uint32) (int, uint64) {
	// cgofuse's flags are not Go's; only the access mode has the same bits.
	flag := flags & fuse.O_ACCMODE
	for _, f := range []struct{ from, to int }{
		{fuse.O_TRUNC, os.O_TRUNC}, {fuse.O_APPEND, os.O_APPEND}, {fuse.O_EXCL, os.O_EXCL},
	} {
		if flags&f.from != 0 {
			flag |= f.to
		}
	}
	if create {
		flag |= os.O_CREATE
	}
	if w.ro && flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE) != 0 {
		return -fuse.EROFS, ^uint64(0)
	}
	perm := fs.FileMode(mode & 0o7777)
	if perm == 0 {
		perm = 0o644
	}
	fh, err := w.v.OpenFile(context.Background(), vpath(p), flag, perm)
	if err != nil {
		return winErr(err), ^uint64(0)
	}
	w.mu.Lock()
	w.last++
	id := w.last
	w.handles[id] = fh
	w.mu.Unlock()
	return 0, id
}

func (w *windowsFS) handle(fh uint64) *vfs.FileHandle {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.handles[fh]
}

func (w *windowsFS) Read(p string, buff []byte, ofst int64, fh uint64) int {
	h := w.handle(fh)
	if h == nil {
		return -fuse.EBADF
	}
	n, err := h.ReadAt(buff, ofst)
	if err != nil && !errors.Is(err, io.EOF) {
		return winErr(err)
	}
	return n
}

func (w *windowsFS) Write(p string, buff []byte, ofst int64, fh uint64) int {
	h := w.handle(fh)
	if h == nil {
		return -fuse.EBADF
	}
	n, err := h.WriteAt(buff, ofst)
	if err != nil {
		return winErr(err)
	}
	return n
}

func (w *windowsFS) Flush(p string, fh uint64) int {
	h := w.handle(fh)
	if h == nil {
		return -fuse.EBADF
	}
	return winErr(h.Flush())
}

// Release closes the file, which is also when a new file is uploaded.
func (w *windowsFS) Release(p string, fh uint64) int {
	w.mu.Lock()
	h := w.handles[fh]
	delete(w.handles, fh)
	w.mu.Unlock()
	if h == nil {
		return -fuse.EBADF
	}
	return winErr(h.Close())
}

func (w *windowsFS) Fsync(p string, datasync bool, fh uint64) int {
	h := w.handle(fh)
	if h == nil {
		return -fuse.EBADF
	}
	return winErr(h.Sync())
}

func (w *windowsFS) Truncate(p string, size int64, fh uint64) int {
	if w.ro {
		return -fuse.EROFS
	}
	if h := w.handle(fh); h != nil {
		return winErr(h.Truncate(size))
	}
	return winErr(w.v.Truncate(context.Background(), vpath(p), size))
}

func (w *windowsFS) Mkdir(p string, mode uint32) int {
	if w.ro {
		return -fuse.EROFS
	}
	return winErr(w.v.Mkdir(context.Background(), vpath(p), fs.FileMode(mode&0o7777)))
}

func (w *windowsFS) Unlink(p string) int { return w.remove(p) }
func (w *windowsFS) Rmdir(p string) int  { return w.remove(p) }

func (w *windowsFS) remove(p string) int {
	if w.ro {
		return -fuse.EROFS
	}
	return winErr(w.v.Remove(context.Background(), vpath(p)))
}

func (w *windowsFS) Rename(oldPath, newPath string) int {
	if w.ro {
		return -fuse.EROFS
	}
	return winErr(w.v.Rename(context.Background(), vpath(oldPath), vpath(newPath)))
}

func (w *windowsFS) Chmod(p string, mode uint32) int {
	if w.ro {
		return -fuse.EROFS
	}
	return winErr(w.v.Chmod(context.Background(), vpath(p), fs.FileMode(mode&0o7777)))
}

func (w *windowsFS) Chown(p string, uid, gid uint32) int {
	if w.ro {
		return -fuse.EROFS
	}
	u, g := -1, -1 // -1 leaves the owner as it is
	if uid != ^uint32(0) {
		u = int(uid)
	}
	if gid != ^uint32(0) {
		g = int(gid)
	}
	return winErr(w.v.Chown(context.Background(), vpath(p), u, g))
}

// utime is the time to set, or nil to leave it as it is.
func utime(ts fuse.Timespec) *time.Time {
	if ts.Nsec == utimeOmit {
		return nil
	}
	t := time.Now()
	if ts.Nsec != utimeNow {
		t = ts.Time()
	}
	return &t
}

func (w *windowsFS) Utimens(p string, tmsp []fuse.Timespec) int {
	if w.ro {
		return -fuse.EROFS
	}
	var at, mt *time.Time // access time, then modification time
	if len(tmsp) > 0 {
		at = utime(tmsp[0])
	}
	if len(tmsp) > 1 {
		mt = utime(tmsp[1])
	}
	return winErr(w.v.Utimens(context.Background(), vpath(p), at, mt))
}

func (w *windowsFS) Symlink(target, newPath string) int {
	if w.ro {
		return -fuse.EROFS
	}
	_, err := w.v.Symlink(context.Background(), target, vpath(newPath), 0, 0)
	return winErr(err)
}

func (w *windowsFS) Readlink(p string) (int, string) {
	target, err := w.v.Readlink(context.Background(), vpath(p))
	return winErr(err), target
}

func (w *windowsFS) Link(oldPath, newPath string) int {
	if w.ro {
		return -fuse.EROFS
	}
	_, err := w.v.Link(context.Background(), vpath(oldPath), vpath(newPath))
	return winErr(err)
}
