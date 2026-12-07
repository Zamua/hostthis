package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	gossh "github.com/charmbracelet/ssh"
	xssh "golang.org/x/crypto/ssh"
)

// hostSigner loads, or on first run creates, the PKCS8-PEM host key signer. A
// nil signer (empty HostKeyPath) makes wish.NewServer auto-generate an
// in-memory ed25519 key, which the test fixtures rely on.
func (s *Server) hostSigner() (xssh.Signer, error) {
	if s.HostKeyPath == "" {
		return nil, nil
	}
	signer, err := loadOrCreateHostKey(s.HostKeyPath)
	if err != nil {
		return nil, fmt.Errorf("ssh host key %q: %w", s.HostKeyPath, err)
	}
	return signer, nil
}

// withHostSigner registers a pre-loaded signer as a host key. A nil signer is
// skipped so wish's auto-generate path stays available.
func withHostSigner(signer xssh.Signer) gossh.Option {
	return func(srv *gossh.Server) error {
		if signer == nil {
			return nil
		}
		srv.AddHostKey(signer)
		return nil
	}
}

func loadOrCreateHostKey(path string) (xssh.Signer, error) {
	if body, err := os.ReadFile(path); err == nil {
		signer, err := xssh.ParsePrivateKey(body)
		if err != nil {
			return nil, fmt.Errorf("parse existing host key: %w", err)
		}
		return signer, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read host key: %w", err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate host key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal host key: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := writeFileAtomic(path, pemBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write host key: %w", err)
	}
	return xssh.ParsePrivateKey(pemBytes)
}

// writeFileAtomic leaves path either absent or whole: the bytes go to a temp
// file in the same directory, are synced, and are renamed over path, and the
// directory is synced so the rename survives a crash. A plain write cut off
// mid-way leaves a truncated file that every later start fails to parse.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// The rename is durable only once the directory is synced.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err = d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}
