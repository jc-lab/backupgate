// Copyright 2026 JC-Lab
// SPDX-License-Identifier: AGPL-3.0-only

package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"time"

	"github.com/jc-lab/backupgate/internal/rotation"
)

// maxMetadataSize bounds how much of a metadata file is read back.
const maxMetadataSize = 64 * 1024

// BackupMetadata is the JSON document stored next to each backup.
type BackupMetadata struct {
	Key        string    `json:"key"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	MD5        string    `json:"md5"`
	UploadedAt time.Time `json:"uploaded_at"`
}

func metadataPath(remotePath string) string {
	return path.Join(path.Dir(remotePath), rotation.MetadataName(path.Base(remotePath)))
}

// saveMetadata stores the metadata of a completed upload. The backup itself is
// already safe, so a failure is logged and only costs the ETag on HEAD.
func (p *Pipeline) saveMetadata(ctx context.Context, result *UploadResult) {
	metaPath := metadataPath(result.StoragePath)
	// The backup is complete even if the client has gone away since.
	ctx = context.WithoutCancel(ctx)
	if err := p.uploadMetadata(ctx, metaPath, result); err != nil {
		slog.Warn("failed to save backup metadata", "path", metaPath, "error", err)
		p.removeFailedUpload(ctx, metaPath)
	}
}

func (p *Pipeline) uploadMetadata(ctx context.Context, metaPath string, result *UploadResult) error {
	data, err := json.Marshal(BackupMetadata{
		Key:        result.Key,
		Size:       result.Size,
		SHA256:     result.SHA256,
		MD5:        result.MD5,
		UploadedAt: time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	size := int64(len(data))
	buf, err := p.bufMgr.NewFullBuffer("metadata", size)
	if err != nil {
		return err
	}
	defer buf.Close()
	if _, err := buf.Write(data); err != nil {
		return err
	}
	return p.uploadWithRetry(ctx, metaPath, buf, size)
}

// loadMetadata reads the metadata of a stored backup. It returns nil if there is
// none, or if it does not describe a file of the given size.
func (p *Pipeline) loadMetadata(ctx context.Context, remotePath string, size int64) (*BackupMetadata, error) {
	metaPath := metadataPath(remotePath)
	rc, err := p.backend.Download(ctx, metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("opening backup metadata: %w", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxMetadataSize))
	if err != nil {
		return nil, fmt.Errorf("reading backup metadata: %w", err)
	}

	var meta BackupMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		slog.Warn("ignoring invalid backup metadata", "path", metaPath, "error", err)
		return nil, nil
	}
	if meta.Size != size {
		slog.Warn("ignoring backup metadata with wrong size", "path", metaPath, "size", size, "metadata_size", meta.Size)
		return nil, nil
	}
	return &meta, nil
}
