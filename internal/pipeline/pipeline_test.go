// Copyright 2026 JC-Lab
// SPDX-License-Identifier: AGPL-3.0-only

package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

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
	corrupt     bool
}

var _ storage.Backend = (*fakeBackend)(nil)

func (b *fakeBackend) HealthCheck(context.Context) error { return nil }

func (b *fakeBackend) Upload(_ context.Context, p string, r reader.UploadReader, _ int64) error {
	b.files[p] = nil
	if b.uploadErr != nil {
		return b.uploadErr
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
	return io.NopCloser(bytes.NewReader(b.files[p])), nil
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

func (b *fakeBackend) List(context.Context, string) ([]storage.Entry, error) { return nil, nil }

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
		{name: "buffered success", mode: config.BufferModeFullyComplete, verify: true, wantFiles: 1},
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
			p := NewPipeline(cfg, nil, &backend, rotation.NewManager())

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
