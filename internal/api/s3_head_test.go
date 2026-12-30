// Copyright 2026 JC-Lab
// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jc-lab/backupgate/internal/auth"
	"github.com/jc-lab/backupgate/internal/config"
	"github.com/jc-lab/backupgate/internal/pipeline"
	"github.com/jc-lab/backupgate/internal/rotation"
	"github.com/jc-lab/backupgate/internal/storage"
)

// listBackend supports List and Download, which is all HEAD needs.
type listBackend struct {
	storage.Backend
	dirs map[string][]storage.Entry
	meta map[string]string
	err  error
}

func (b *listBackend) Download(_ context.Context, p string) (io.ReadCloser, error) {
	data, ok := b.meta[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(strings.NewReader(data)), nil
}

func (b *listBackend) List(_ context.Context, dir string) ([]storage.Entry, error) {
	if b.err != nil {
		return nil, b.err
	}
	entries, ok := b.dirs[dir]
	if !ok {
		return nil, os.ErrNotExist
	}
	return entries, nil
}

func signedRequest(method, target, secret string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("x-amz-date", "20260101T000000Z")
	req.Header.Set("x-amz-content-sha256", "UNSIGNED-PAYLOAD")
	signed := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	digest := sha256.Sum256([]byte(canonicalRequest(req, signed)))
	toSign := "AWS4-HMAC-SHA256\n20260101T000000Z\n20260101/us-east-1/s3/aws4_request\n" + hex.EncodeToString(digest[:])
	signature := hex.EncodeToString(hmacSHA256(sigV4SigningKey(secret, "20260101", "us-east-1", "s3"), []byte(toSign)))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=user/20260101/us-east-1/s3/aws4_request, "+
		"SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="+signature)
	return req
}

func TestS3HeadObject(t *testing.T) {
	modTime := time.Date(2026, 1, 2, 12, 0, 0, 0, time.FixedZone("KST", 9*3600))
	entry := storage.Entry{Name: "20260102T030000Z_file", Size: 1234, ModTime: modTime}
	dirs := map[string][]storage.Entry{"bucket/db": {entry}, "other": {entry}, "bucket/old": {entry}}
	meta := map[string]string{"bucket/db/.20260102T030000Z_file.meta": `{"size":1234,"md5":"abc"}`}

	tests := []struct {
		name, method, target, secret string
		etag                         string
		listErr                      error
		want                         int
	}{
		{name: "found", method: http.MethodHead, target: "/bucket/db/file", etag: `"abc"`, want: http.StatusOK},
		{name: "without metadata", method: http.MethodHead, target: "/bucket/old/file", want: http.StatusOK},
		{name: "metadata file", method: http.MethodHead, target: "/bucket/db/.20260102T030000Z_file.meta", want: http.StatusNotFound},
		{name: "missing object", method: http.MethodHead, target: "/bucket/db/none", want: http.StatusNotFound},
		{name: "missing directory", method: http.MethodHead, target: "/bucket/none/file", want: http.StatusNotFound},
		{name: "path escaping the key", method: http.MethodHead, target: "/bucket/../other/file", want: http.StatusBadRequest},
		{name: "storage error", method: http.MethodHead, target: "/bucket/db/file", listErr: errors.New("down"), want: http.StatusInternalServerError},
		{name: "wrong secret", method: http.MethodHead, target: "/bucket/db/file", secret: "bad", want: http.StatusForbidden},
		{name: "get", method: http.MethodGet, target: "/bucket/db/file", want: http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Keys: map[string]config.KeyConfig{"bucket": {}}}
			chain := auth.NewChain(auth.NewInlineProvider([]struct{ Username, Password string }{{"user", "secret"}}))
			p := pipeline.NewPipeline(cfg, nil, &listBackend{dirs: dirs, meta: meta, err: tt.listErr}, rotation.NewManager())
			h := NewHandler(cfg, p, map[string]*auth.Chain{"bucket": chain})
			if tt.secret == "" {
				tt.secret = "secret"
			}

			rec := httptest.NewRecorder()
			h.HandleS3(rec, signedRequest(tt.method, tt.target, tt.secret))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if tt.want != http.StatusOK {
				return
			}
			if got := rec.Header().Get("Content-Length"); got != "1234" {
				t.Errorf("Content-Length = %q", got)
			}
			if got := rec.Header().Get("Last-Modified"); got != "Fri, 02 Jan 2026 03:00:00 GMT" {
				t.Errorf("Last-Modified = %q", got)
			}
			if got := rec.Header().Get("ETag"); got != tt.etag {
				t.Errorf("ETag = %q, want %q", got, tt.etag)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("HEAD response has a body: %q", rec.Body)
			}
		})
	}
}

func TestS3HeadBucket(t *testing.T) {
	newChain := func(username string) *auth.Chain {
		return auth.NewChain(auth.NewInlineProvider([]struct{ Username, Password string }{{username, "secret"}}))
	}
	tests := []struct {
		name, method, target, secret string
		auths                        map[string]*auth.Chain
		want                         int
	}{
		{name: "configured bucket", target: "/bucket", auths: map[string]*auth.Chain{"bucket": newChain("user")}, want: http.StatusOK},
		{name: "trailing slash", target: "/bucket/", auths: map[string]*auth.Chain{"bucket": newChain("user")}, want: http.StatusOK},
		{name: "only a key below", target: "/bucket", auths: map[string]*auth.Chain{"bucket/db": newChain("user")}, want: http.StatusOK},
		{name: "one of several keys below", target: "/bucket", auths: map[string]*auth.Chain{"default": newChain("a"), "bucket/x": newChain("b"), "bucket/y": newChain("user")}, want: http.StatusOK},
		{name: "default key", target: "/bucket", auths: map[string]*auth.Chain{"default": newChain("user")}, want: http.StatusOK},
		{name: "unknown bucket", target: "/bucket", auths: map[string]*auth.Chain{"bucket2/db": newChain("user")}, want: http.StatusNotFound},
		{name: "user of another bucket", target: "/bucket", auths: map[string]*auth.Chain{"bucket/db": newChain("a"), "other": newChain("user")}, want: http.StatusForbidden},
		{name: "wrong secret", target: "/bucket", secret: "bad", auths: map[string]*auth.Chain{"bucket": newChain("user")}, want: http.StatusForbidden},
		{name: "get", method: http.MethodGet, target: "/bucket", auths: map[string]*auth.Chain{"default": newChain("user")}, want: http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.method == "" {
				tt.method = http.MethodHead
			}
			if tt.secret == "" {
				tt.secret = "secret"
			}
			cfg := &config.Config{Keys: map[string]config.KeyConfig{"default": {}}}
			rec := httptest.NewRecorder()
			NewHandler(cfg, nil, tt.auths).HandleS3(rec, signedRequest(tt.method, tt.target, tt.secret))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
		})
	}
}
