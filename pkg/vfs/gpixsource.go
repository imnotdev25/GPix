package vfs

import (
	"context"
	"fmt"
	"strconv"

	"gpix/pkg/albums"
	"gpix/pkg/gpmc"
	"gpix/pkg/library"
)

// GpixSource is gpix's library cache and album store seen as a Source. gpix
// keeps albums in its own database; they are not Google Photos albums.
type GpixSource struct {
	Lib        *library.Cache
	AlbumStore *albums.Store
	Account    int64 // the account whose albums the mount shows
}

var _ Source = (*GpixSource)(nil)

func (s *GpixSource) All(ctx context.Context) ([]gpmc.MediaItem, error) {
	return s.Lib.All(ctx)
}

func (s *GpixSource) Get(ctx context.Context, mediaKey string) (gpmc.MediaItem, bool, error) {
	return s.Lib.Get(ctx, mediaKey)
}

func (s *GpixSource) Changed(deleted ...string) {
	if len(deleted) > 0 {
		s.Lib.Remove(deleted...)
	} else {
		s.Lib.Invalidate()
	}
}

func (s *GpixSource) Albums(ctx context.Context) ([]Album, error) {
	list, err := s.AlbumStore.List(ctx, s.Account)
	if err != nil {
		return nil, err
	}
	out := make([]Album, 0, len(list))
	for _, a := range list {
		out = append(out, gpixAlbum(a))
	}
	return out, nil
}

func gpixAlbum(a albums.Album) Album {
	return Album{Key: strconv.FormatInt(a.ID, 10), Title: a.Name, Modified: a.CreatedAt}
}

func (s *GpixSource) Album(ctx context.Context, title string) (Album, bool, error) {
	list, err := s.Albums(ctx)
	if err != nil {
		return Album{}, false, err
	}
	for _, a := range list {
		if a.Title == title {
			return a, true, nil
		}
	}
	return Album{}, false, nil
}

func (s *GpixSource) AlbumItems(ctx context.Context, key string) ([]gpmc.MediaItem, error) {
	id, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("vfs: bad album key %q", key)
	}
	keys, err := s.AlbumStore.Keys(ctx, s.Account, id)
	if err != nil {
		return nil, err
	}
	items := make([]gpmc.MediaItem, 0, len(keys))
	for k := range keys {
		if it, ok := s.Lib.Peek(k); ok {
			items = append(items, it)
		}
	}
	return items, nil
}

func (s *GpixSource) CreateAlbum(ctx context.Context, title string) (Album, error) {
	a, err := s.AlbumStore.Create(ctx, s.Account, title)
	if err != nil {
		return Album{}, err
	}
	return gpixAlbum(a), nil
}

func (s *GpixSource) RenameAlbum(ctx context.Context, key, title string) error {
	id, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return fmt.Errorf("vfs: bad album key %q", key)
	}
	return s.AlbumStore.Rename(ctx, s.Account, id, title)
}

func (s *GpixSource) DeleteAlbum(ctx context.Context, key string) error {
	id, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return fmt.Errorf("vfs: bad album key %q", key)
	}
	return s.AlbumStore.Delete(ctx, s.Account, id)
}

func (s *GpixSource) AddToAlbum(ctx context.Context, key, mediaKey string) error {
	id, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return fmt.Errorf("vfs: bad album key %q", key)
	}
	return s.AlbumStore.AddItems(ctx, s.Account, id, []string{mediaKey})
}

func (s *GpixSource) RemoveFromAlbum(ctx context.Context, key, mediaKey string) error {
	id, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return fmt.Errorf("vfs: bad album key %q", key)
	}
	return s.AlbumStore.RemoveItems(ctx, s.Account, id, []string{mediaKey})
}
