// Command gpix-fuse mounts a gpix library as a folder: on Linux (FUSE), on
// macOS (macFUSE) or on Windows (WinFsp, at a free drive letter):
//
//	gpix-fuse -data /var/lib/gpix -mount /mnt/gpix
//	gpix-fuse -data C:\gpix -mount X:
//
// It uses the same account, encryption key and albums as the gpix server, so a
// file copied into the mount is stored like an upload through the web UI
// (encrypted when that is on), and a file deleted from the mount goes to the
// Google Photos trash.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gpix/pkg/accounts"
	"gpix/pkg/albums"
	"gpix/pkg/fusefs"
	"gpix/pkg/gpmc"
	"gpix/pkg/library"
	"gpix/pkg/mediacrypt"
	"gpix/pkg/store/gpmcstore"
	"gpix/pkg/uploads"
	"gpix/pkg/vfs"
)

func main() {
	data := flag.String("data", os.Getenv("GPIX_DATA_DIR"), "gpix state directory (accounts.db, albums.db, encryption.key)")
	mount := flag.String("mount", "", "folder to mount the library on, or a free drive letter on Windows such as X: (required)")
	account := flag.String("account", "", "account to mount, by id or name (default: the active one)")
	ro := flag.Bool("ro", false, "read-only mount")
	allowOther := flag.Bool("allow-other", false, "let other users use the mount (on Linux needs user_allow_other in /etc/fuse.conf)")
	debug := flag.Bool("debug", false, "FUSE debug output")
	temp := flag.String("temp", "", "folder for downloads in progress and the block cache")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if *mount == "" {
		fmt.Fprintln(os.Stderr, "gpix-fuse: -mount is required")
		flag.Usage()
		os.Exit(2)
	}
	if err := run(context.Background(), log, *data, *mount, *account, *temp, *ro, *allowOther, *debug); err != nil {
		log.Error("gpix-fuse stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger, data, mount, account, temp string, ro, allowOther, debug bool) error {
	if data == "" {
		data = "."
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The account to mount: one from the server's accounts.db, or the
	// GP_AUTH_DATA from the environment or .env when the server has none.
	var id int64
	label := "GP_AUTH_DATA"
	authData := ""
	// accounts.Open would create an empty accounts.db, so check first.
	if _, statErr := os.Stat(filepath.Join(data, "accounts.db")); statErr == nil {
		acctStore, err := accounts.Open(filepath.Join(data, "accounts.db"))
		if err != nil {
			return fmt.Errorf("accounts db: %w", err)
		}
		defer acctStore.Close()
		a, err := pickAccount(ctx, acctStore, account)
		if err != nil {
			return err
		}
		id, label = a.ID, a.Label
		if authData, err = acctStore.AuthData(ctx, a.ID); err != nil {
			return fmt.Errorf("read account: %w", err)
		}
	} else {
		_ = loadDotEnv(filepath.Join(data, ".env"))
		authData = os.Getenv("GP_AUTH_DATA")
		if authData == "" {
			return errors.New("no accounts.db in -data and GP_AUTH_DATA is not set")
		}
	}

	var lib *library.Cache
	var uploadLog *uploads.Store
	if ul, err := uploads.Open(filepath.Join(data, "uploads.db")); err == nil {
		uploadLog = ul
		defer ul.Close()
	} else {
		log.Warn("uploads log not opened; uploads from the mount are missing from the gpix uploads list", "err", err)
	}
	hook := func(it gpmc.MediaItem) {
		// Show an upload at once instead of after the next full listing.
		if lib != nil {
			lib.Add(it)
		}
		if uploadLog != nil {
			_ = uploadLog.Record(context.Background(), id, it.MediaKey, it.Filename)
		}
	}
	gp, err := gpmc.New(authData, gpmc.WithUploadHook(hook))
	if err != nil {
		return fmt.Errorf("gpmc.New: %w", err)
	}
	// In memory only: the server keeps the on-disk listing snapshot.
	lib = library.New(gp, time.Minute, nil)
	lib.SetLogger(log)
	lib.Start(ctx, 0)
	lib.WarmUp(ctx, 20*time.Second)

	// The server's encryption key, when it has one. Without it encrypted files
	// stay encrypted; the store skips that step.
	var crypt *mediacrypt.Manager
	if keyPath := filepath.Join(data, "encryption.key"); fileExists(keyPath) {
		if crypt, err = mediacrypt.Load(keyPath, filepath.Join(data, "encryption.json")); err != nil {
			return fmt.Errorf("encryption: %w", err)
		}
	}
	if crypt == nil || !crypt.Enabled() {
		log.Info("encryption is off: files copied into the mount are stored unencrypted")
	}

	albumStore, err := albums.Open(filepath.Join(data, "albums.db"))
	if err != nil {
		return fmt.Errorf("albums db: %w", err)
	}
	defer albumStore.Close()

	v, err := vfs.New(gp, vfs.Config{
		TempDir:  temp,
		MetaFile: filepath.Join(data, "fuse-meta.json"),
		Source:   &vfs.GpixSource{Lib: lib, AlbumStore: albumStore, Account: id},
		Store:    mountStore{gpmcstore.New(gp, gpmcstore.Options{TempDir: temp, Crypt: crypt, Library: lib})},
	})
	if err != nil {
		return err
	}

	h, err := fusefs.Mount(ctx, v, fusefs.Options{
		MountPoint: mount,
		AllowOther: allowOther,
		ReadOnly:   ro,
		Debug:      debug,
		Logger:     log,
	})
	if err != nil {
		return err
	}
	log.Info("library mounted; press Ctrl+C to unmount", "mount", mount, "account", label, "read_only", ro)
	// A busy mount can refuse to unmount. The system removes a mount whose
	// program has exited, so waiting any longer is pointless.
	go func() {
		<-ctx.Done()
		time.Sleep(15 * time.Second)
		log.Error("the mount did not unmount in time; exiting, the system removes it")
		os.Exit(1)
	}()
	return h.Wait()
}

// mountStore is the server's storage backend seen as the vfs.Storage the
// mount reads and writes through (its own Put has the store.Backend shape).
type mountStore struct{ b *gpmcstore.Backend }

func (m mountStore) Open(ctx context.Context, mediaKey string) (io.ReadCloser, error) {
	return m.b.OpenKey(ctx, mediaKey)
}

func (m mountStore) Put(ctx context.Context, path, name string) (string, error) {
	return m.b.PutFile(ctx, path, name)
}

// pickAccount returns the account named by want (an id or a label), the active
// account when want is empty, or the only one there is.
func pickAccount(ctx context.Context, s *accounts.Store, want string) (accounts.Account, error) {
	list, err := s.List(ctx)
	if err != nil {
		return accounts.Account{}, fmt.Errorf("list accounts: %w", err)
	}
	if want != "" {
		id, _ := strconv.ParseInt(want, 10, 64)
		for _, a := range list {
			if a.ID == id || a.Label == want {
				return a, nil
			}
		}
		return accounts.Account{}, fmt.Errorf("no linked account %q", want)
	}
	for _, a := range list {
		if a.Active {
			return a, nil
		}
	}
	if len(list) > 0 {
		return list[0], nil
	}
	return accounts.Account{}, errors.New("no linked accounts; start the gpix server once first")
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// loadDotEnv sets the variables from a .env file that are not set already.
func loadDotEnv(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || k == "" || strings.HasPrefix(k, "#") {
			continue
		}
		if _, set := os.LookupEnv(k); !set {
			_ = os.Setenv(k, strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
	return nil
}
