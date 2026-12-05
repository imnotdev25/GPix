//go:build darwin

package fusefs

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	gofusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"gpix/pkg/vfs"
)

// Supported is true where mounting works: Linux, macOS with macFUSE, Windows
// with WinFsp.
const Supported = true

type darwinHandle struct {
	srv        *fuse.Server
	mountPoint string
	once       sync.Once
}

func (h *darwinHandle) Wait() error         { h.srv.Wait(); return nil }
func (h *darwinHandle) MountPoint() string { return h.mountPoint }
func (h *darwinHandle) Unmount() error {
	var err error
	h.once.Do(func() { err = h.srv.Unmount() })
	return err
}

func mountOS(ctx context.Context, v *vfs.FS, opts Options) (Handle, error) {
	if opts.MountPoint == "" {
		return nil, errors.New("fusefs: mount point is required")
	}
	if err := os.MkdirAll(opts.MountPoint, 0o755); err != nil {
		return nil, err
	}
	// go-fuse runs macFUSE's own mount helper and serves the same node tree as
	// on Linux.
	attrTimeout := 5 * time.Second
	entryTimeout := 5 * time.Second
	mountOpts := fuse.MountOptions{
		FsName:        "gpix",
		Name:          "gpix",
		MaxBackground: 32,
		AllowOther:    opts.AllowOther,
		Debug:         opts.Debug,
	}
	if opts.ReadOnly {
		mountOpts.Options = []string{"ro"}
	}
	srv, err := gofusefs.Mount(opts.MountPoint, &gpixNode{v: v, cleanPath: "/"}, &gofusefs.Options{
		AttrTimeout:  &attrTimeout,
		EntryTimeout: &entryTimeout,
		MountOptions: mountOpts,
	})
	if err != nil {
		if err.Error() == "no FUSE mount utility found" {
			return nil, errors.New("fusefs: macFUSE is not installed (https://osxfuse.github.io)")
		}
		return nil, err
	}
	h := &darwinHandle{srv: srv, mountPoint: opts.MountPoint}
	go func() {
		<-ctx.Done()
		_ = h.Unmount()
	}()
	return h, nil
}
