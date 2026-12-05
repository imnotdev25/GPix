package vfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"gpix/pkg/disguise"
	"gpix/pkg/gpmc"
	"gpix/pkg/mediacrypt"
)

type SeekableReader interface {
	io.Reader
	io.ReaderAt
	io.Seeker
	io.Closer
	Size() int64
	Name() string
	ModTime() time.Time
	IsDisguised() bool
	IsEncrypted() bool
}

func (f *FS) InspectMedia(ctx context.Context, item gpmc.MediaItem) (DisguiseMeta, error) {
	if item.MediaKey == "" {
		return DisguiseMeta{}, errors.New("vfs: empty media key")
	}
	if d, ok := f.meta.GetDisguise(item.MediaKey); ok {
		return d, nil
	}

	head := make([]byte, 64*1024)
	n, err := f.chunks.ReadPhysicalAt(ctx, f.gp.HTTPClient(), item.MediaKey, head, 0, item.SizeBytes)
	if err != nil && err != io.EOF {
		return DisguiseMeta{}, err
	}
	head = head[:n]

	// gpix stores non-media and encrypted files inside an MP4 container, with
	// the encrypted stream (if any) starting right after the container header.
	// Reading the headers gives the plaintext size without downloading the file.
	dm := DisguiseMeta{Checked: true, PayloadSize: item.SizeBytes}
	if _, hdrEnd, perr := disguise.ParseHeader(head); perr == nil {
		dm.Version = 1
		dm.PayloadOffset = int64(hdrEnd)
		dm.PayloadSize = item.SizeBytes - int64(hdrEnd)
		if h, _, _, cerr := mediacrypt.ParseHeader(bytes.NewReader(head[hdrEnd:])); cerr == nil {
			dm.OriginalName = h.Name
			dm.PayloadSize = h.OrigSize
		}
	}
	f.meta.PutDisguise(item.MediaKey, dm)
	return dm, nil
}

// OpenReader opens an item for reading. Plain files are read in blocks straight
// from Google Photos. Wrapped and encrypted files must go through the store,
// which unwraps and decrypts them, so they are fetched whole to the disk cache.
// ponytail: a wrapped file is downloaded completely before its first byte; a chunked decrypt would need range reads in mediacrypt.
func (f *FS) OpenReader(ctx context.Context, item gpmc.MediaItem, _ string) (SeekableReader, error) {
	dm, err := f.InspectMedia(ctx, item)
	if err != nil {
		return nil, err
	}

	name := f.LogicalName(item)
	mtime := f.LogicalModTime(item)

	if dm.Version == 0 {
		size := item.SizeBytes
		return &chunkBackedReader{
			fs:          f,
			mediaKey:    item.MediaKey,
			name:        name,
			mtime:       mtime,
			logicalSize: size,
			physLimit:   size,
		}, nil
	}

	filePath, ok := f.decCache.Get(item.MediaKey)
	if !ok {
		if filePath, err = f.fetchToCache(ctx, item.MediaKey); err != nil {
			return nil, err
		}
	}
	osFile, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	st, err := osFile.Stat()
	if err != nil {
		osFile.Close()
		return nil, err
	}
	return &osFileReader{
		f:     osFile,
		name:  name,
		size:  st.Size(),
		mtime: mtime,
	}, nil
}

// fetchToCache downloads an item through the store and keeps its plaintext in
// the disk cache, returning the path.
func (f *FS) fetchToCache(ctx context.Context, mediaKey string) (string, error) {
	rc, err := f.cfg.Store.Open(ctx, mediaKey)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	return f.decCache.Put(mediaKey, rc)
}

type chunkBackedReader struct {
	fs          *FS
	mediaKey    string
	name        string
	mtime       time.Time
	physOffset  int64
	logicalSize int64
	physLimit   int64
	disguised   bool

	mu  sync.Mutex
	pos int64
}

func (r *chunkBackedReader) Size() int64        { return r.logicalSize }
func (r *chunkBackedReader) Name() string       { return r.name }
func (r *chunkBackedReader) ModTime() time.Time { return r.mtime }
func (r *chunkBackedReader) IsDisguised() bool  { return r.disguised }
func (r *chunkBackedReader) IsEncrypted() bool  { return false }
func (r *chunkBackedReader) Close() error       { return nil }

func (r *chunkBackedReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("vfs: negative offset")
	}
	if r.logicalSize >= 0 && off >= r.logicalSize {
		return 0, io.EOF
	}
	want := len(p)
	if r.logicalSize > 0 && off+int64(want) > r.logicalSize {
		want = int(r.logicalSize - off)
	}
	n, err := r.fs.chunks.ReadPhysicalAt(context.Background(), r.fs.gp.HTTPClient(), r.mediaKey, p[:want], r.physOffset+off, r.physLimit)
	if err == nil && n < len(p) && r.logicalSize > 0 && off+int64(n) >= r.logicalSize {
		return n, io.EOF
	}
	return n, err
}

func (r *chunkBackedReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, err := r.ReadAt(p, r.pos)
	r.pos += int64(n)
	return n, err
}

func (r *chunkBackedReader) Seek(offset int64, whence int) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = r.pos + offset
	case io.SeekEnd:
		abs = r.logicalSize + offset
	default:
		return 0, errors.New("vfs: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("vfs: negative seek position")
	}
	r.pos = abs
	return abs, nil
}

type osFileReader struct {
	f     *os.File
	name  string
	size  int64
	mtime time.Time
}

func (o *osFileReader) Read(p []byte) (int, error)              { return o.f.Read(p) }
func (o *osFileReader) ReadAt(p []byte, off int64) (int, error) { return o.f.ReadAt(p, off) }
func (o *osFileReader) Seek(off int64, w int) (int64, error)    { return o.f.Seek(off, w) }
func (o *osFileReader) Close() error                            { return o.f.Close() }
func (o *osFileReader) Size() int64                             { return o.size }
func (o *osFileReader) Name() string                            { return o.name }
func (o *osFileReader) ModTime() time.Time                      { return o.mtime }
func (o *osFileReader) IsDisguised() bool                       { return true }
func (o *osFileReader) IsEncrypted() bool                       { return true }
