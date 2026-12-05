module gpix

go 1.25.0

// Go 1.25.0 never finishes compiling the HEIC decoder for linux/arm64, which
// stalled every release build. The go command switches to this one by itself.
toolchain go1.27.4

require (
	github.com/cenkalti/backoff/v4 v4.3.0
	google.golang.org/protobuf v1.36.6
)

require github.com/amarnathcjd/gogram v1.7.3

require (
	github.com/gen2brain/heic v0.7.1
	github.com/hanwen/go-fuse/v2 v2.9.0
	github.com/winfsp/cgofuse v1.6.0
	golang.org/x/crypto v0.53.0
	golang.org/x/image v0.43.0
	modernc.org/sqlite v1.52.0
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/ebitengine/purego v0.10.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/tetratelabs/wazero v1.12.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
	modernc.org/libc v1.72.3 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)
