package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const claudeWritePolicyRevision = 2
const claudeReceiptName = "claude-write-capability.json"

type claudeWriteReceipt struct {
	Version     string `json:"version"`
	Fingerprint string `json:"fingerprint"`
	Policy      int    `json:"policy"`
}

func claudeFingerprint(path string) (string, error) {
	binary, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer binary.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, binary); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func privateClaudeCapabilityDir(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("Claude capability path must be absolute")
	}
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if actual != path {
		return errors.New("Claude capability directory must be canonical")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Getuid()) || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("Claude capability directory must be private and app-owned")
	}
	return nil
}

func (c *Claude) receipt() claudeWriteReceipt {
	return claudeWriteReceipt{Version: c.version, Fingerprint: c.fingerprint, Policy: claudeWritePolicyRevision}
}

func (c *Claude) readWriteReceipt() bool {
	if privateClaudeCapabilityDir(c.capabilityDir) != nil {
		return false
	}
	file, err := os.OpenFile(filepath.Join(c.capabilityDir, claudeReceiptName), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return false
	}
	blob, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(blob) > 4096 {
		return false
	}
	var receipt claudeWriteReceipt
	return json.Unmarshal(blob, &receipt) == nil && receipt == c.receipt()
}

// Only the supervised boundary test records successful installation proof.
func (c *Claude) saveWriteReceipt() error {
	if err := privateClaudeCapabilityDir(c.capabilityDir); err != nil {
		return err
	}
	if err := c.verifyIdentity(); err != nil {
		return err
	}
	blob, err := json.Marshal(c.receipt())
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(c.capabilityDir, ".claude-receipt-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(blob)
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(c.capabilityDir, claudeReceiptName))
}
