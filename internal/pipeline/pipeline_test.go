// Copyright 2026 JC-Lab
// SPDX-License-Identifier: AGPL-3.0-only

package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/jc-lab/backupgate/internal/buffer"
	"github.com/jc-lab/backupgate/internal/config"
	"github.com/jc-lab/backupgate/internal/reader"
	"github.com/jc-lab/backupgate/internal/rotation"
	"github.com/jc-lab/backupgate/internal/storage"
)

var errWrite = errors.New("write failed")

// fakeBackend creates the file before failing, like an SFTP server over quota.
type fakeBackend struct {
	files       map[string][]byte
	uploadErr   error
	downloadErr error
	deleteErr   error
	metaErr     error
	corrupt     bool
}

var _ storage.Backend = (*fakeBackend)(nil)

func (b *fakeBackend) HealthCheck(context.Context) error { return nil }

func (b *fakeBackend) Upload(_ context.Context, p string, r reader.UploadReader, _ int64) error {
	b.files[p] = nil
	if b.uploadErr != nil {
		return b.uploadErr
	}
	if b.metaErr != nil && strings.HasSuffix(p, ".meta") {
		return b.metaErr
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if b.corrupt {
		data = append(data, 'x')
	}
	b.files[p] = data
	return nil
}

func (b *fakeBackend) ResumeUpload(ctx context.Context, p string, r reader.UploadReader, _ int64, size int64) error {
	return b.Upload(ctx, p, r, size)
}

func (b *fakeBackend) Download(_ context.Context, p string) (io.ReadCloser, error) {
	if b.downloadErr != nil {
		return nil, b.downloadErr
	}
	data, ok := b.files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (b *fakeBackend) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.deleteErr != nil {
		return b.deleteErr
	}
	delete(b.files, p)
	return nil
}

func (b *fakeBackend) List(_ context.Context, dir string) ([]storage.Entry, error) {
	var entries []storage.Entry
	for p, data := range b.files {
		if path.Dir(p) == dir {
			entries = append(entries, storage.Entry{Name: path.Base(p), Size: int64(len(data))})
		}
	}
	return entries, nil
}

func (b *fakeBackend) RemoteSize(_ context.Context, p string) (int64, error) {
	return int64(len(b.files[p])), nil
}

// seekableReader is an in-memory stand-in for the full upload buffer.
type seekableReader struct {
	*bytes.Reader
}

func (seekableReader) Write([]byte) (int, error)               { return 0, errors.New("read-only") }
func (seekableReader) Close() error                            { return nil }
func (seekableReader) Capabilities() reader.ReaderCapabilities { return reader.ReaderCapabilities{} }
func (seekableReader) FileName() (string, bool)                { return "", false }

func TestProcessRemovesFailedUpload(t *testing.T) {
	const wrongSHA = "0000000000000000000000000000000000000000000000000000000000000000"

	tests := []struct {
		name      string
		mode      config.BufferMode
		backend   fakeBackend
		sha       string
		verify    bool
		canceled  bool
		wantErr   error
		wantFiles int
	}{
		{name: "buffered success", mode: config.BufferModeFullyComplete, verify: true, wantFiles: 2},
		{name: "metadata error keeps the backup", mode: config.BufferModeFullyComplete, backend: fakeBackend{metaErr: errWrite}, wantFiles: 1},
		{name: "streaming success", mode: config.BufferModeOff, wantFiles: 2},
		{name: "buffered upload error", mode: config.BufferModeFullyComplete, backend: fakeBackend{uploadErr: errWrite}, wantErr: errWrite},
		{name: "canceled request", mode: config.BufferModeFullyComplete, backend: fakeBackend{uploadErr: errWrite}, canceled: true, wantErr: errWrite},
		{name: "delete error keeps upload error", mode: config.BufferModeFullyComplete, backend: fakeBackend{uploadErr: errWrite, deleteErr: errors.New("delete failed")}, wantErr: errWrite, wantFiles: 1},
		{name: "buffered corrupt", mode: config.BufferModeFullyComplete, backend: fakeBackend{corrupt: true}, verify: true, wantErr: ErrVerificationFailed},
		{name: "unreadable for verification is kept", mode: config.BufferModeFullyComplete, backend: fakeBackend{downloadErr: io.ErrClosedPipe}, verify: true, wantErr: io.ErrClosedPipe, wantFiles: 1},
		{name: "streaming upload error", mode: config.BufferModeOff, backend: fakeBackend{uploadErr: errWrite}, wantErr: errWrite},
		{name: "streaming hash mismatch", mode: config.BufferModeOff, sha: wrongSHA, wantErr: ErrVerificationFailed},
		{name: "streaming corrupt", mode: config.BufferModeOff, backend: fakeBackend{corrupt: true}, verify: true, wantErr: ErrVerificationFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := tt.backend
			backend.files = map[string][]byte{}
			cfg := &config.Config{Keys: map[string]config.KeyConfig{
				"db": {BufferMode: tt.mode, Verification: tt.verify},
			}}
			p := NewPipeline(cfg, buffer.NewManager(config.BufferConfig{TmpDir: t.TempDir()}), &backend, rotation.NewManager())

			var body reader.UploadReader = seekableReader{bytes.NewReader([]byte("payload"))}
			if tt.mode == config.BufferModeOff {
				body = NewStreamingUploadReader(io.NopCloser(strings.NewReader("payload")))
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.canceled {
				cancel()
			}

			_, err := p.Process(ctx, "db/backup", body, UploadMetadata{ContentLength: 7, ExpectedSHA256: tt.sha})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Process error = %v, want %v", err, tt.wantErr)
			}
			if len(backend.files) != tt.wantFiles {
				t.Fatalf("remote files = %v, want %d", backend.files, tt.wantFiles)
			}
		})
	}
}

func TestStat(t *testing.T) {
	backend := &fakeBackend{files: map[string][]byte{
		"db/20260101T000000Z_a_b.bin": []byte("1"),
		"db/20260103T000000Z_a_b.bin": []byte("333"),
		"db/20260102T000000Z_a_b.bin": []byte("22"),
		"db/20260104T000000Z_b.bin":   []byte("4444"),
		"db/a_b.bin":                  []byte("55555"),
	}}
	p := NewPipeline(&config.Config{}, nil, backend, rotation.NewManager())

	check := func(key, want string) {
		t.Helper()
		entry, err := p.Stat(t.Context(), key)
		if want == "" {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Stat(%q) = %v, %v, want os.ErrNotExist", key, entry, err)
			}
			return
		}
		if err != nil || entry.Name != want {
			t.Fatalf("Stat(%q) = %v, %v, want %s", key, entry, err, want)
		}
	}
	check("db/a_b.bin", "20260103T000000Z_a_b.bin")
	check("db/missing", "")

	p.inFlight.Store("db/20260103T000000Z_a_b.bin", struct{}{})
	check("db/a_b.bin", "20260102T000000Z_a_b.bin")
	p.inFlight.Store("db/20260104T000000Z_b.bin", struct{}{})
	check("db/b.bin", "")
}

func TestMetadata(t *testing.T) {
	backend := &fakeBackend{files: map[string][]byte{}}
	cfg := &config.Config{Keys: map[string]config.KeyConfig{"db": {BufferMode: config.BufferModeFullyComplete}}}
	p := NewPipeline(cfg, buffer.NewManager(config.BufferConfig{TmpDir: t.TempDir()}), backend, rotation.NewManager())
	upload := func(key, body string) *UploadResult {
		t.Helper()
		result, err := p.Process(t.Context(), key, seekableReader{bytes.NewReader([]byte(body))}, UploadMetadata{ContentLength: int64(len(body))})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	result := upload("db/file", "payload")
	stat, err := p.Stat(t.Context(), "db/file")
	if err != nil {
		t.Fatal(err)
	}
	if m := stat.Metadata; m == nil || m.MD5 != result.MD5 || m.SHA256 != result.SHA256 || m.Size != 7 || m.Key != "db/file" {
		t.Fatalf("metadata = %+v, want that of %+v", m, result)
	}

	// Clients can neither see the metadata file nor overwrite it.
	metaPath := metadataPath(result.StoragePath)
	saved := string(backend.files[metaPath])
	if saved == "" {
		t.Fatalf("no metadata at %s", metaPath)
	}
	if _, err := p.Stat(t.Context(), metaPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(metadata) error = %v, want os.ErrNotExist", err)
	}
	upload(metaPath, "forged")
	if got := string(backend.files[metaPath]); got != saved {
		t.Fatalf("metadata was overwritten: %q", got)
	}

	for _, bad := range []string{"not json", `{"size":1,"md5":"x"}`} {
		backend.files[metaPath] = []byte(bad)
		if stat, err := p.Stat(t.Context(), "db/file"); err != nil || stat.Metadata != nil {
			t.Fatalf("Stat with metadata %q = %+v, %v, want no metadata", bad, stat, err)
		}
	}
	backend.downloadErr = errors.New("connection lost")
	if _, err := p.Stat(t.Context(), "db/file"); err == nil {
		t.Fatal("Stat hid a metadata read error")
	}
}

func TestFailedUploadKeepsBackupFromSameSecond(t *testing.T) {
	backend := &fakeBackend{files: map[string][]byte{}}
	cfg := &config.Config{Keys: map[string]config.KeyConfig{"db": {BufferMode: config.BufferModeFullyComplete}}}
	p := NewPipeline(cfg, buffer.NewManager(config.BufferConfig{TmpDir: t.TempDir()}), backend, rotation.NewManager())
	upload := func(body string) (*UploadResult, error) {
		return p.Process(t.Context(), "db/file", seekableReader{bytes.NewReader([]byte(body))}, UploadMetadata{ContentLength: int64(len(body))})
	}

	first, err := upload("first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := upload("second")
	if err != nil {
		t.Fatal(err)
	}
	backend.uploadErr = errWrite
	if _, err := upload("third"); !errors.Is(err, errWrite) {
		t.Fatalf("third upload error = %v, want %v", err, errWrite)
	}
	if string(backend.files[first.StoragePath]) != "first" || string(backend.files[second.StoragePath]) != "second" {
		t.Fatalf("earlier backups were lost: %v", backend.files)
	}
	if stat, err := p.Stat(t.Context(), "db/file"); err != nil || stat.Name != path.Base(second.StoragePath) {
		t.Fatalf("Stat = %+v, %v, want %s", stat, err, second.StoragePath)
	}
}
