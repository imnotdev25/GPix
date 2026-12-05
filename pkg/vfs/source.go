package vfs

import (
	"context"
	"io"
	"time"

	"gpix/pkg/gpmc"
)

// Storage reads and writes file contents. The VFS keeps only path and album
// metadata; unwrapping and encryption belong to the store.
type Storage interface {
	// Open returns the plaintext of an item (unwrapped and decrypted).
	Open(ctx context.Context, mediaKey string) (io.ReadCloser, error)
	// Put uploads the plaintext file at path under name and returns its media key.
	Put(ctx context.Context, path, name string) (string, error)
}

// Album is a collection in the mount. Key is opaque to the VFS.
type Album struct {
	Key      string
	Title    string
	Modified time.Time
}

// Source is the listing and the albums a mount shows.
type Source interface {
	All(ctx context.Context) ([]gpmc.MediaItem, error)
	Get(ctx context.Context, mediaKey string) (gpmc.MediaItem, bool, error)
	// Changed is called after the mount itself uploads an item, or deletes
	// the given items.
	Changed(deleted ...string)
	Albums(ctx context.Context) ([]Album, error)
	Album(ctx context.Context, title string) (Album, bool, error)
	AlbumItems(ctx context.Context, key string) ([]gpmc.MediaItem, error)
	CreateAlbum(ctx context.Context, title string) (Album, error)
	RenameAlbum(ctx context.Context, key, title string) error
	DeleteAlbum(ctx context.Context, key string) error
	AddToAlbum(ctx context.Context, key, mediaKey string) error
	RemoveFromAlbum(ctx context.Context, key, mediaKey string) error
}

func (a Album) ModTime() time.Time { return a.Modified }
