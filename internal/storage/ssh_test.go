// Copyright 2026 JC-Lab
// SPDX-License-Identifier: AGPL-3.0-only

package storage

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jc-lab/backupgate/internal/buffer"
	"github.com/jc-lab/backupgate/internal/config"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// startSSHServer serves SFTP on the local filesystem and runs exec requests
// through sh. A non-empty execOverride replaces the requested command.
func startSSHServer(t *testing.T, execOverride string) *config.SFTPConfig {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	cfg.AddHostKey(signer)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go serveSSHConn(t.Context(), conn, cfg, execOverride)
		}
	}()
	return &config.SFTPConfig{Host: l.Addr().String(), Username: "test", Password: "test", BasePath: filepath.ToSlash(t.TempDir())}
}

func serveSSHConn(ctx context.Context, conn net.Conn, cfg *ssh.ServerConfig, execOverride string) {
	defer conn.Close()
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, chReqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for req := range chReqs {
				_ = req.Reply(req.Type == "subsystem" || req.Type == "exec", nil)
				switch req.Type {
				case "subsystem":
					go func() {
						defer ch.Close()
						if srv, err := sftp.NewServer(ch); err == nil {
							_ = srv.Serve()
						}
					}()
				case "exec":
					var payload struct{ Command string }
					_ = ssh.Unmarshal(req.Payload, &payload)
					if execOverride != "" {
						payload.Command = execOverride
					}
					go func() {
						defer ch.Close()
						cmd := exec.CommandContext(ctx, "sh", "-c", payload.Command)
						cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
						cmd.WaitDelay = time.Second
						status := struct{ Status uint32 }{}
						if err := cmd.Run(); err != nil {
							status.Status = 1
						}
						_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(status))
					}()
				}
			}
		}()
	}
}

func newPayload(t *testing.T) (*buffer.FileBuffer, []byte) {
	t.Helper()
	buf, err := buffer.NewFileBuffer(t.TempDir(), "payload")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { buf.Close() })
	data := bytes.Repeat([]byte("backup payload\n"), 50000)
	if _, err := buf.Write(data); err != nil {
		t.Fatal(err)
	}
	return buf, data
}

func TestSFTPUploadDownloadDelete(t *testing.T) {
	cfg := startSSHServer(t, "")
	backend, err := NewSFTPBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	payload, want := newPayload(t)
	if err := backend.Upload(t.Context(), "db/file", payload, payload.Size()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(cfg.BasePath, "db", "file"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("uploaded %d bytes (err %v), want %d", len(got), err, len(want))
	}
	rc, err := backend.Download(t.Context(), "db/file")
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("downloaded %d bytes (err %v), want %d", len(got), err, len(want))
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Download(t.Context(), "db/missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("downloading a missing file: %v, want os.ErrNotExist", err)
	}
	if err := backend.Delete(t.Context(), "db/file"); err != nil {
		t.Fatal(err)
	}
	if err := backend.Delete(t.Context(), "db/file"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleting a missing file: %v, want os.ErrNotExist", err)
	}
}

func TestRsyncUpload(t *testing.T) {
	for _, bin := range []string{"sh", "rsync"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not available", bin)
		}
	}
	cfg := startSSHServer(t, "")
	uploader := NewRsyncUploader(&config.RsyncConfig{BasePath: cfg.BasePath}, cfg)
	payload, want := newPayload(t)
	if err := uploader.Upload(t.Context(), "file", payload, payload.Size()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(cfg.BasePath, "file"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("uploaded %d bytes (err %v), want %d", len(got), err, len(want))
	}
}

func TestRsyncUploadCanceled(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not available")
	}
	cfg := startSSHServer(t, "exec sleep 30")
	uploader := NewRsyncUploader(&config.RsyncConfig{BasePath: cfg.BasePath}, cfg)
	payload, _ := newPayload(t)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := uploader.Upload(ctx, "file", payload, payload.Size())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Upload error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("canceled upload returned after %s", elapsed)
	}
}
