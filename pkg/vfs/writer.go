package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpix/pkg/gpmc"
)

// FileHandle supports full POSIX random-access Read, ReadAt, Write, WriteAt,
// Seek, Truncate, Fsync, Flush, and Close via Copy-on-Write local staging.
type FileHandle struct {
	fs          *FS
	cleanPath   string
	filename    string
	albumKey    string
	virtualOnly bool // true if path is a virtual POSIX path (root or custom dir)
	flags       int
	perm        fs.FileMode

	existing    *gpmc.MediaItem
	existingIno uint64

	mu       sync.Mutex
	reader   SeekableReader
	staged   *os.File
	pos      int64
	dirty    bool
	closed   bool
	uploaded string // latest committed mediaKey
}

func (f *FS) newFileHandle(ctx context.Context, cleanPath string, albumKey string, virtualOnly bool, existing *gpmc.MediaItem, existingIno uint64, flags int, perm fs.FileMode) (*FileHandle, error) {
	fh := &FileHandle{
		fs:          f,
		cleanPath:   cleanPath,
		filename:    path.Base(cleanPath),
		albumKey:    albumKey,
		virtualOnly: virtualOnly,
		flags:       flags,
		perm:        perm,
		existing:    existing,
		existingIno: existingIno,
	}

	writable := flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0
	truncateNow := flags&os.O_TRUNC != 0 || existing == nil

	if writable && truncateNow {
		if err := fh.initEmptyStage(); err != nil {
			return nil, err
		}
		fh.dirty = true
		return fh, nil
	}

	if existing != nil && flags&os.O_APPEND != 0 {
		if err := fh.materializeLocked(ctx); err != nil {
			return nil, err
		}
		st, err := fh.staged.Stat()
		if err == nil {
			fh.pos = st.Size()
		}
	}
	return fh, nil
}

func (fh *FileHandle) initEmptyStage() error {
	if err := os.MkdirAll(fh.fs.stagingDir(), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(fh.fs.stagingDir(), "gpix-stage-*")
	if err != nil {
		return err
	}
	atomic.AddInt64(&fh.fs.activeStaged, 1)
	fh.staged = tmp
	return nil
}

func (fh *FileHandle) materializeLocked(ctx context.Context) error {
	if fh.staged != nil {
		return nil
	}
	if err := fh.initEmptyStage(); err != nil {
		return err
	}
	if fh.existing == nil {
		return nil
	}
	sr, err := fh.fs.OpenReader(ctx, *fh.existing, "")
	if err != nil {
		fh.cleanupStageLocked()
		return err
	}
	defer sr.Close()
	if _, err := io.Copy(fh.staged, sr); err != nil {
		fh.cleanupStageLocked()
		return err
	}
	_, _ = fh.staged.Seek(fh.pos, io.SeekStart)
	return nil
}

func (fh *FileHandle) ensureReaderLocked(ctx context.Context) error {
	if fh.reader != nil {
		return nil
	}
	if fh.existing == nil {
		return os.ErrNotExist
	}
	sr, err := fh.fs.OpenReader(ctx, *fh.existing, "")
	if err != nil {
		return err
	}
	fh.reader = sr
	return nil
}

func (fh *FileHandle) ReadAt(p []byte, off int64) (int, error) {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.closed {
		return 0, os.ErrClosed
	}
	if fh.staged != nil {
		return fh.staged.ReadAt(p, off)
	}
	if err := fh.ensureReaderLocked(context.Background()); err != nil {
		return 0, err
	}
	return fh.reader.ReadAt(p, off)
}

func (fh *FileHandle) Read(p []byte) (int, error) {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.closed {
		return 0, os.ErrClosed
	}
	var n int
	var err error
	if fh.staged != nil {
		n, err = fh.staged.ReadAt(p, fh.pos)
	} else {
		if e := fh.ensureReaderLocked(context.Background()); e != nil {
			return 0, e
		}
		n, err = fh.reader.ReadAt(p, fh.pos)
	}
	fh.pos += int64(n)
	return n, err
}

func (fh *FileHandle) WriteAt(p []byte, off int64) (int, error) {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.closed {
		return 0, os.ErrClosed
	}
	if fh.flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_APPEND) == 0 {
		return 0, os.ErrPermission
	}
	if err := fh.materializeLocked(context.Background()); err != nil {
		return 0, err
	}
	writeOff := off
	if fh.flags&os.O_APPEND != 0 {
		if st, err := fh.staged.Stat(); err == nil {
			writeOff = st.Size()
		}
	}
	n, err := fh.staged.WriteAt(p, writeOff)
	if n > 0 {
		fh.dirty = true
	}
	return n, err
}

func (fh *FileHandle) Write(p []byte) (int, error) {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.closed {
		return 0, os.ErrClosed
	}
	if fh.flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_APPEND) == 0 {
		return 0, os.ErrPermission
	}
	if err := fh.materializeLocked(context.Background()); err != nil {
		return 0, err
	}
	writeOff := fh.pos
	if fh.flags&os.O_APPEND != 0 {
		if st, err := fh.staged.Stat(); err == nil {
			writeOff = st.Size()
		}
	}
	n, err := fh.staged.WriteAt(p, writeOff)
	if n > 0 {
		fh.pos = writeOff + int64(n)
		fh.dirty = true
	}
	return n, err
}

func (fh *FileHandle) Truncate(size int64) error {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.closed {
		return os.ErrClosed
	}
	if err := fh.materializeLocked(context.Background()); err != nil {
		return err
	}
	if err := fh.staged.Truncate(size); err != nil {
		return err
	}
	if fh.pos > size {
		fh.pos = size
	}
	fh.dirty = true
	return nil
}

func (fh *FileHandle) Seek(offset int64, whence int) (int64, error) {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.closed {
		return 0, os.ErrClosed
	}
	curSize := fh.sizeLocked()
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = fh.pos + offset
	case io.SeekEnd:
		abs = curSize + offset
	default:
		return 0, errors.New("vfs: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("vfs: negative seek")
	}
	fh.pos = abs
	return abs, nil
}

func (fh *FileHandle) Size() int64 {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	return fh.sizeLocked()
}

func (fh *FileHandle) sizeLocked() int64 {
	if fh.staged != nil {
		if st, err := fh.staged.Stat(); err == nil {
			return st.Size()
		}
	}
	if fh.reader != nil {
		return fh.reader.Size()
	}
	if fh.existing != nil {
		return fh.fs.LogicalSize(*fh.existing)
	}
	return 0
}

func (fh *FileHandle) Stat() (fs.FileInfo, error) {
	fh.mu.Lock()
	sz := fh.sizeLocked()
	fh.mu.Unlock()
	mode := fh.perm
	if mode == 0 {
		mode = 0o644
	}
	return &NodeInfo{
		FileName: fh.filename,
		FileSize: sz,
		FileMode: mode,
		Mtime:    time.Now(),
		Ino:      StableIno(fh.cleanPath),
		Nlink:    1,
	}, nil
}

func (fh *FileHandle) Readdir(int) ([]fs.FileInfo, error) {
	return nil, errors.New("vfs: not a directory")
}

func (fh *FileHandle) Sync() error {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	return fh.commitLocked(context.Background())
}

func (fh *FileHandle) Flush() error {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	return fh.commitLocked(context.Background())
}

func (fh *FileHandle) Close() error {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if fh.closed {
		return nil
	}
	err := fh.commitLocked(context.Background())
	fh.closed = true
	if fh.reader != nil {
		_ = fh.reader.Close()
		fh.reader = nil
	}
	fh.cleanupStageLocked()
	return err
}

func (fh *FileHandle) cleanupStageLocked() {
	if fh.staged != nil {
		name := fh.staged.Name()
		_ = fh.staged.Close()
		_ = os.Remove(name)
		fh.staged = nil
		atomic.AddInt64(&fh.fs.activeStaged, -1)
	}
}

// osFile reports a file macOS or Windows writes beside the real ones: Finder
// settings (.DS_Store), AppleDouble copies (._name) and the system folders
// Spotlight and the indexer create. Uploading them would put junk in the
// library, so the mount accepts them and drops their contents.
func osFile(cleanPath string) bool {
	if name := path.Base(cleanPath); name == ".DS_Store" || name == "Thumbs.db" || name == "desktop.ini" ||
		strings.HasPrefix(name, "._") {
		return true
	}
	for _, dir := range []string{"/.Trashes/", "/.Spotlight-V100/", "/.fseventsd/", "/System Volume Information/"} {
		if strings.HasPrefix(cleanPath, dir) {
			return true
		}
	}
	return false
}

func (fh *FileHandle) commitLocked(ctx context.Context) error {
	if !fh.dirty || fh.staged == nil {
		return nil
	}
	if osFile(fh.cleanPath) {
		// Accepted, then dropped: the write succeeds and the file is not stored.
		return nil
	}
	if err := fh.staged.Sync(); err != nil {
		return err
	}
	st, err := fh.staged.Stat()
	if err != nil {
		return err
	}
	logicalSize := st.Size()
	stagePath := fh.staged.Name()

	// The store encrypts and disguises the file when gpix is set to, exactly
	// as an S3 or WebDAV upload would.
	newKey, err := fh.fs.cfg.Store.Put(ctx, stagePath, fh.filename)
	if err != nil {
		return fmt.Errorf("vfs: upload %s: %w", fh.filename, err)
	}

	fh.uploaded = newKey
	fh.fs.meta.UnhideKey(newKey)

	if fh.existingIno != 0 && fh.fs.meta.UpdateInodeMediaKey(fh.existingIno, newKey, logicalSize) > 0 {
		// Updated all hardlinks sharing this POSIX inode.
	} else {
		ino := fh.existingIno
		if ino == 0 {
			if ve, ok := fh.fs.meta.GetEntry(fh.cleanPath); ok {
				ino = ve.Ino
			}
		}
		fh.fs.meta.PutEntry(fh.cleanPath, VirtualEntry{
			MediaKey:  newKey,
			SizeBytes: logicalSize,
			Ino:       ino,
		})
	}

	// If this overwrote a previous MediaKey and nothing else references the old key, remove old version.
	if fh.existing != nil && fh.existing.MediaKey != "" && fh.existing.MediaKey != newKey {
		oldKey := fh.existing.MediaKey
		fh.fs.chunks.EvictMedia(oldKey)
		fh.fs.decCache.Delete(oldKey)
		if fh.albumKey != "" {
			_ = fh.fs.cfg.Source.RemoveFromAlbum(ctx, fh.albumKey, oldKey)
		}
		if fh.fs.meta.CountMediaKeyRefs(oldKey) == 0 {
			fh.fs.meta.HideKey(oldKey)
			_, _ = fh.fs.gp.DeleteByMediaKeys(ctx, []string{oldKey}, false)
			fh.fs.cfg.Source.Changed(oldKey)
		}
	}

	fh.existing = &gpmc.MediaItem{
		MediaKey:  newKey,
		Filename:  fh.filename,
		SizeBytes: logicalSize,
		Mtime:     time.Now(),
	}
	fh.dirty = false
	fh.fs.cfg.Source.Changed()
	return nil
}
