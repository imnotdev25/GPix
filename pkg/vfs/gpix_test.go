package vfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gpix/pkg/gpmc"
)

// Checks the gpix-specific paths of the mount with an in-memory listing and
// store: a wrapped file is read through the store under its original name and
// size, and a new file is uploaded through the store when it is closed.
// Deletes and plain files talk to Google directly, so they are not covered.

type fakeStore struct {
	mu   sync.Mutex
	data map[string][]byte
	puts []string
}

func (s *fakeStore) Open(_ context.Context, mediaKey string) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[mediaKey]
	if !ok {
		return nil, errors.New("no such item")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *fakeStore) Put(_ context.Context, path, name string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := "key-" + name
	s.data[key] = b
	s.puts = append(s.puts, name)
	return key, nil
}

type fakeSource struct {
	items    map[string]gpmc.MediaItem
	changed  []string // one entry per Changed call: the deleted keys, or "" for a refresh
	changedM sync.Mutex
}

func (s *fakeSource) All(context.Context) ([]gpmc.MediaItem, error) {
	var out []gpmc.MediaItem
	for _, it := range s.items {
		out = append(out, it)
	}
	return out, nil
}

func (s *fakeSource) Get(_ context.Context, key string) (gpmc.MediaItem, bool, error) {
	it, ok := s.items[key]
	return it, ok, nil
}

func (s *fakeSource) Changed(deleted ...string) {
	s.changedM.Lock()
	defer s.changedM.Unlock()
	s.changed = append(s.changed, strings.Join(deleted, ","))
}

func (s *fakeSource) Album(context.Context, string) (Album, bool, error) {
	return Album{}, false, nil
}
func (s *fakeSource) Albums(context.Context) ([]Album, error)                 { return nil, nil }
func (s *fakeSource) AlbumItems(context.Context, string) ([]gpmc.MediaItem, error) {
	return nil, nil
}
func (s *fakeSource) CreateAlbum(context.Context, string) (Album, error) { return Album{}, nil }
func (s *fakeSource) RenameAlbum(context.Context, string, string) error  { return nil }
func (s *fakeSource) DeleteAlbum(context.Context, string) error          { return nil }
func (s *fakeSource) AddToAlbum(context.Context, string, string) error   { return nil }
func (s *fakeSource) RemoveFromAlbum(context.Context, string, string) error {
	return nil
}

func TestGpixWrappedReadAndUpload(t *testing.T) {
	ctx := context.Background()
	gp, err := gpmc.New("offline")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	src := &fakeSource{items: map[string]gpmc.MediaItem{
		"key-photo": {MediaKey: "key-photo", Filename: "photo.jpg", SizeBytes: 11, Mtime: now},
		// Stored by gpix as an MP4 that wraps the real file.
		"key-doc": {MediaKey: "key-doc", Filename: "secret.pdf.mp4", SizeBytes: 100, Mtime: now},
	}}
	st := &fakeStore{data: map[string][]byte{"key-doc": []byte("hello pdf!\n\n")}}
	f, err := New(gp, Config{TempDir: t.TempDir(), Source: src, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	// What InspectMedia records after reading the headers of key-doc; its head
	// request goes to Google, so it is seeded here.
	f.meta.PutDisguise("key-doc", DisguiseMeta{Checked: true, Version: 1, PayloadOffset: 20, PayloadSize: 12, OriginalName: "secret.pdf"})

	names := map[string]bool{}
	entries, err := f.ReadDir(ctx, "all")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		names[e.FileName] = true
	}
	if !names["photo.jpg"] || !names["secret.pdf"] || names["secret.pdf.mp4"] {
		t.Fatalf("listing shows %v, want photo.jpg and secret.pdf", names)
	}

	info, err := f.Stat(ctx, "all/secret.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if info.FileSize != 12 {
		t.Fatalf("secret.pdf size %d, want 12", info.FileSize)
	}
	fh, err := f.OpenFile(ctx, "all/secret.pdf", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(fh)
	fh.Close()
	if err != nil || string(got) != "hello pdf!\n\n" {
		t.Fatalf("read %q, %v; want the stored plaintext", got, err)
	}

	fh, err = f.OpenFile(ctx, "all/note.txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	if len(st.puts) != 1 || st.puts[0] != "note.txt" || string(st.data["key-note.txt"]) != "hi" {
		t.Fatalf("uploads %v, want note.txt with its contents", st.puts)
	}
	if len(src.changed) != 1 || src.changed[0] != "" {
		t.Fatalf("Changed calls %v, want one refresh", src.changed)
	}
}

// The files macOS and Windows write beside the real ones must not reach the
// library.
func TestGpixOSFilesAreDropped(t *testing.T) {
	ctx := context.Background()
	gp, err := gpmc.New("offline")
	if err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{}
	st := &fakeStore{data: map[string][]byte{}}
	f, err := New(gp, Config{TempDir: t.TempDir(), Source: src, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".Spotlight-V100", ".Spotlight-V100/Store-V2"} {
		if err := f.Mkdir(ctx, dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{
		"all/.DS_Store", "all/._photo.jpg", "library/.DS_Store", ".Spotlight-V100/Store-V2/index",
	} {
		fh, err := f.OpenFile(ctx, name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := fh.Write([]byte("junk")); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := fh.Close(); err != nil {
			t.Fatalf("close %s: %v", name, err)
		}
	}
	if len(st.puts) != 0 || len(src.changed) != 0 {
		t.Fatalf("uploaded %v with %v refreshes, want none", st.puts, src.changed)
	}
}
