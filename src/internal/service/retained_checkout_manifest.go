package service

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

type retainedFile struct {
	hash string
	size int64
}

func parseTypedRetainedManifest(data []byte, checkout string) (map[string]retainedFile, error) {
	scan := bufio.NewScanner(bytes.NewReader(data))
	if !scan.Scan() || scan.Text() != "retained-checkout-v1" ||
		!scan.Scan() || scan.Text() != "checkout\t"+strconv.Quote(checkout) {
		return nil, errors.New("typed manifest does not name this checkout")
	}
	files := make(map[string]retainedFile)
	for scan.Scan() {
		row := strings.Split(scan.Text(), "\t")
		if len(row) != 4 || row[0] != "file" {
			return nil, errors.New("invalid typed manifest row")
		}
		if err := addRetainedManifestFile(files, row[1], row[2], row[3]); err != nil {
			return nil, err
		}
	}
	return finishRetainedManifest(scan, files)
}

func parseLegacyRetainedManifest(data []byte, revision string, fileCount int, totalSize int64) (map[string]retainedFile, error) {
	scan := bufio.NewScanner(bytes.NewReader(data))
	if !scan.Scan() || scan.Text() != "candidate-source-v1" ||
		!scan.Scan() || scan.Text() != "commit\t"+revision {
		return nil, errors.New("retained source manifest does not name this revision")
	}
	files := make(map[string]retainedFile)
	var size int64
	for scan.Scan() {
		row := strings.Split(scan.Text(), "\t")
		if len(row) == 3 && row[0] == "runtime-metadata" && row[1] == strconv.Quote(standingRuntimeMetadata) && retainedHex(row[2], 40) {
			if len(files) == 0 {
				continue
			}
		}
		if len(row) == 2 && row[0] == "selection" || len(row) == 3 && row[0] == "module" {
			if len(files) == 0 {
				continue
			}
		}
		if len(row) != 5 || row[0] != "file" || !retainedHex(row[2], 40) {
			return nil, errors.New("invalid retained source manifest row")
		}
		if err := addRetainedManifestFile(files, row[1], row[3], row[4]); err != nil {
			return nil, err
		}
		length, _ := strconv.ParseInt(row[4], 10, 64)
		if length > totalSize-size {
			return nil, errors.New("retained manifest exceeds its registered source size")
		}
		size += length
	}
	if len(files) != fileCount || size != totalSize {
		return nil, errors.New("retained manifest does not match registered source totals")
	}
	return finishRetainedManifest(scan, files)
}

func addRetainedManifestFile(files map[string]retainedFile, quotedName, hash, byteCount string) error {
	name, err := strconv.Unquote(quotedName)
	if err != nil || !candidateSourcePath(name) || !retainedHex(hash, 64) {
		return errors.New("invalid retained manifest filename or digest")
	}
	size, err := strconv.ParseInt(byteCount, 10, 64)
	if err != nil || size < 0 || size >= 1<<62 {
		return errors.New("invalid retained manifest file size")
	}
	if _, exists := files[name]; exists {
		return fmt.Errorf("duplicate retained file %q", name)
	}
	files[name] = retainedFile{hash: hash, size: size}
	return nil
}

func retainedHex(s string, length int) bool {
	if len(s) != length || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func finishRetainedManifest(scan *bufio.Scanner, files map[string]retainedFile) (map[string]retainedFile, error) {
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("the checkout manifest is empty")
	}
	return files, nil
}

func retainedManifestDigest(files map[string]retainedFile) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		row := files[name]
		fmt.Fprintf(h, "%q\t%s\t%d\n", name, row.hash, row.size)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func verifyRetainedCheckoutFiles(checkout string, files map[string]retainedFile) error {
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return err
	}
	defer root.Close()
	directories := map[string]bool{".": true}
	for file := range files {
		for parent := path.Dir(file); !directories[parent]; parent = path.Dir(parent) {
			directories[parent] = true
		}
	}
	count := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if !directories[name] {
				return fmt.Errorf("unlisted checkout directory %q", name)
			}
			return nil
		}
		expected, ok := files[name]
		if !ok {
			return fmt.Errorf("unlisted checkout entry %q", name)
		}
		file, err := openRetainedCheckoutFile(root, name)
		if err != nil {
			return err
		}
		defer file.Close()
		h := sha256.New()
		size, err := io.Copy(h, io.LimitReader(file, expected.size+1))
		if err != nil {
			return err
		}
		if size != expected.size || hex.EncodeToString(h.Sum(nil)) != expected.hash {
			return fmt.Errorf("checkout file %q differs from accepted evidence", name)
		}
		count++
		return nil
	})
	if err != nil {
		return err
	}
	if count != len(files) {
		return errors.New("the checkout is missing accepted files")
	}
	return nil
}

func openRetainedCheckoutFile(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !isSingleLinkRetainedFile(info) {
		return nil, fmt.Errorf("checkout file %q is not an independent regular file", name)
	}
	f, err := root.OpenFile(name, attachmentOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !isSingleLinkRetainedFile(actual) || !os.SameFile(info, actual) {
		_ = f.Close()
		return nil, fmt.Errorf("checkout file %q changed while opening", name)
	}
	return f, nil
}
