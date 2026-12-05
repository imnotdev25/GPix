//go:build linux

package fusefs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	gofusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"gpix/pkg/vfs"
)

const (
	Supported               = true
	fuseOpcodeCanonicalPath = 2016
)

type linuxHandle struct {
	srv        *fuse.Server
	mountPoint string
	devFuseFD  int
	bridgeFD   int
	once       sync.Once
}

func (h *linuxHandle) Wait() error         { h.srv.Wait(); return nil }
func (h *linuxHandle) MountPoint() string { return h.mountPoint }
func (h *linuxHandle) Unmount() error {
	var err error
	h.once.Do(func() {
		err = syscall.Unmount(h.mountPoint, 0)
		if err != nil {
			err = syscall.Unmount(h.mountPoint, syscall.MNT_DETACH)
		}
		_ = syscall.Close(h.devFuseFD)
		_ = syscall.Close(h.bridgeFD)
	})
	return err
}

// openBridgedDevFuse opens /dev/fuse, mounts fuse.gpix at mountPoint, and returns a
// SOCK_SEQPACKET fd for go-fuse while safely intercepting Android/MTK kernel 4.4's
// custom FUSE_CANONICAL_PATH (opcode 2016), whose kernel handler underflows path[size-1]
// if standard ENOSYS (size=0) is returned.
func openBridgedDevFuse(mountPoint string, allowOther, readOnly bool, maxWrite int) (devFD int, bridgeFD int, goFuseFD int, err error) {
	devFD, err = syscall.Open("/dev/fuse", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, -1, -1, fmt.Errorf("open /dev/fuse: %w", err)
	}

	var st syscall.Stat_t
	if err = syscall.Stat(mountPoint, &st); err != nil {
		_ = syscall.Close(devFD)
		return -1, -1, -1, err
	}

	flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV)
	if readOnly {
		flags |= syscall.MS_RDONLY
	}

	mountOpts := []string{
		fmt.Sprintf("fd=%d", devFD),
		fmt.Sprintf("rootmode=%o", st.Mode&syscall.S_IFMT),
		fmt.Sprintf("user_id=%d", os.Geteuid()),
		fmt.Sprintf("group_id=%d", os.Getegid()),
		fmt.Sprintf("max_read=%d", maxWrite),
		"default_permissions",
	}
	if allowOther {
		mountOpts = append(mountOpts, "allow_other")
	}

	err = syscall.Mount("gpix", mountPoint, "fuse.gpix", flags, strings.Join(mountOpts, ","))
	if err != nil && allowOther {
		mountOpts = mountOpts[:len(mountOpts)-1]
		err = syscall.Mount("gpix", mountPoint, "fuse.gpix", flags, strings.Join(mountOpts, ","))
	}
	if err != nil {
		_ = syscall.Close(devFD)
		return -1, -1, -1, fmt.Errorf("mount fuse.gpix on %s: %w", mountPoint, err)
	}

	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		_ = syscall.Unmount(mountPoint, syscall.MNT_DETACH)
		_ = syscall.Close(devFD)
		return -1, -1, -1, fmt.Errorf("socketpair: %w", err)
	}
	const sockBuf = 2 * 1024 * 1024
	for _, sfd := range pair {
		_ = syscall.SetsockoptInt(sfd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, sockBuf)
		_ = syscall.SetsockoptInt(sfd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, sockBuf)
	}

	bridgeFD, goFuseFD = pair[0], pair[1]

	// Pump requests: /dev/fuse -> go-fuse (intercepting opcode 2016 FUSE_CANONICAL_PATH)
	go func() {
		buf := make([]byte, maxWrite+8192)
		// "/dev/null/gpix\x00" resolves on devtmpfs with -ENOTDIR so MTK kernel 4.4's
		// kern_path() safely falls through to default_path without out-of-bounds write or recursion.
		canonicalFallback := []byte("/dev/null/gpix\x00")
		for {
			n, rerr := syscall.Read(devFD, buf)
			if rerr != nil {
				if errors.Is(rerr, syscall.EINTR) {
					continue
				}
				_ = syscall.Close(bridgeFD)
				return
			}
			if n >= 16 {
				opcode := binary.LittleEndian.Uint32(buf[4:8])
				if opcode == fuseOpcodeCanonicalPath {
					unique := binary.LittleEndian.Uint64(buf[8:16])
					reply := make([]byte, 16+len(canonicalFallback))
					binary.LittleEndian.PutUint32(reply[0:4], uint32(len(reply)))
					binary.LittleEndian.PutUint32(reply[4:8], 0) // oh.error = 0
					binary.LittleEndian.PutUint64(reply[8:16], unique)
					copy(reply[16:], canonicalFallback)
					_, _ = syscall.Write(devFD, reply)
					continue
				}
			}
			if _, werr := syscall.Write(bridgeFD, buf[:n]); werr != nil {
				return
			}
		}
	}()

	// Pump replies: go-fuse -> /dev/fuse
	go func() {
		outBuf := make([]byte, maxWrite+8192)
		for {
			n, rerr := syscall.Read(bridgeFD, outBuf)
			if rerr != nil {
				if errors.Is(rerr, syscall.EINTR) {
					continue
				}
				return
			}
			if n > 0 {
				_, _ = syscall.Write(devFD, outBuf[:n])
			}
		}
	}()

	return devFD, bridgeFD, goFuseFD, nil
}

func mountOS(ctx context.Context, v *vfs.FS, opts Options) (Handle, error) {
	if opts.MountPoint == "" {
		return nil, errors.New("fusefs: mount point is required")
	}
	if err := os.MkdirAll(opts.MountPoint, 0o755); err != nil {
		return nil, err
	}

	const maxWrite = 128 * 1024
	devFD, bridgeFD, goFuseFD, err := openBridgedDevFuse(opts.MountPoint, opts.AllowOther, opts.ReadOnly, maxWrite)
	if err != nil {
		return nil, err
	}

	root := &gpixNode{v: v, cleanPath: "/"}
	attrTimeout := 5 * time.Second
	entryTimeout := 5 * time.Second

	fsOpts := &gofusefs.Options{
		AttrTimeout:  &attrTimeout,
		EntryTimeout: &entryTimeout,
		MountOptions: fuse.MountOptions{
			FsName:        "gpix",
			Name:          "gpix",
			MaxBackground: 32,
			MaxWrite:      maxWrite,
			DisableSplice: true,
			Debug:         opts.Debug,
		},
	}

	magicMount := fmt.Sprintf("/dev/fd/%d", goFuseFD)
	srv, err := gofusefs.Mount(magicMount, root, fsOpts)
	if err != nil {
		_ = syscall.Close(goFuseFD)
		_ = syscall.Close(bridgeFD)
		_ = syscall.Unmount(opts.MountPoint, syscall.MNT_DETACH)
		_ = syscall.Close(devFD)
		return nil, err
	}

	h := &linuxHandle{
		srv:        srv,
		mountPoint: opts.MountPoint,
		devFuseFD:  devFD,
		bridgeFD:   bridgeFD,
	}
	go func() {
		<-ctx.Done()
		_ = h.Unmount()
	}()
	return h, nil
}