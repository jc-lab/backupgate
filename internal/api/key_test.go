// Copyright 2026 JC-Lab
// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jc-lab/backupgate/internal/auth"
	"github.com/jc-lab/backupgate/internal/buffer"
	"github.com/jc-lab/backupgate/internal/config"
	"github.com/jc-lab/backupgate/internal/pipeline"
	"github.com/jc-lab/backupgate/internal/reader"
	"github.com/jc-lab/backupgate/internal/rotation"
	"github.com/jc-lab/backupgate/internal/storage"
)

// uploadBackend records the paths of uploaded files.
type uploadBackend struct {
	storage.Backend
	paths []string
}

func (b *uploadBackend) Upload(_ context.Context, p string, r reader.UploadReader, _ int64) error {
	b.paths = append(b.paths, p)
	_, err := io.Copy(io.Discard, r)
	return err
}

// The user only has access to the default key, not to "database".
func TestUploadRejectsUncleanPaths(t *testing.T) {
	tests := []struct {
		target string
		ok     bool
	}{
		{"/mine/file", true},
		{"/mine/..file..", true},
		{"/mine/file/", true},
		{"/mine/../database/file", false},
		{"/mine/%2e%2e/database/file", false},
		{"/mine/..%2fdatabase/file", false},
		{"/../database/file", false},
		{"/mine/..", false},
		{"/./database/file", false},
		{"//database/file", false},
	}
	for _, protocol := range []string{"s3", "http"} {
		for _, tt := range tests {
			t.Run(protocol+" "+tt.target, func(t *testing.T) {
				newChain := func(username string) *auth.Chain {
					return auth.NewChain(auth.NewInlineProvider([]struct{ Username, Password string }{{username, "secret"}}))
				}
				cfg := &config.Config{Keys: map[string]config.KeyConfig{
					"default":  {BufferMode: config.BufferModeFullyImmediately},
					"database": {BufferMode: config.BufferModeFullyImmediately},
				}}
				backend := &uploadBackend{}
				bufMgr := buffer.NewManager(config.BufferConfig{TmpDir: t.TempDir()})
				h := NewHandler(cfg, pipeline.NewPipeline(cfg, bufMgr, backend, rotation.NewManager()),
					map[string]*auth.Chain{"default": newChain("user"), "database": newChain("dba")})

				rec := httptest.NewRecorder()
				want := http.StatusOK
				// An absolute URL keeps a leading "//" from being parsed as a host.
				target := "http://backupgate" + tt.target
				if protocol == "s3" {
					h.HandleS3(rec, signedRequest(http.MethodPut, target, "secret"))
				} else {
					want = http.StatusCreated
					req := httptest.NewRequest(http.MethodPost, target, strings.NewReader("data"))
					req.SetBasicAuth("user", "secret")
					h.HandleHTTP(rec, req)
				}
				if !tt.ok {
					want = http.StatusBadRequest
				}
				if rec.Code != want {
					t.Errorf("status = %d, want %d", rec.Code, want)
				}
				if tt.ok != (len(backend.paths) > 0) {
					t.Errorf("uploaded %v, want upload = %v", backend.paths, tt.ok)
				}
			})
		}
	}
}
