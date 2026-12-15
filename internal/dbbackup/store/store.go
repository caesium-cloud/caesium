// Package store publishes encrypted backup archives locally or to S3.
package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

type location struct {
	bucket string // empty for a local file
	key    string
}

func parse(uri string, prefix bool) (location, error) {
	if strings.TrimSpace(uri) == "" || strings.ContainsRune(uri, 0) {
		return location{}, errors.New("empty or invalid backup destination")
	}
	if !strings.Contains(uri, "://") {
		if strings.HasPrefix(uri, "s3:") {
			return location{}, errors.New("expected s3://bucket/key")
		}
		if prefix {
			if slices.Contains(strings.Split(filepath.ToSlash(uri), "/"), "..") {
				return location{}, errors.New("backup directory must not contain parent references")
			}
			uri = filepath.Clean(uri)
			if uri == "." || filepath.Dir(uri) == uri {
				return location{}, errors.New("choose a dedicated backup directory")
			}
		}
		return location{key: uri}, nil
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "s3" || u.User != nil || u.Host == "" || u.Hostname() != u.Host ||
		u.Host == "." || u.Host == ".." || strings.ContainsAny(uri, "?#\\") {
		return location{}, errors.New("expected s3://bucket/key without credentials, query or fragment")
	}
	key := strings.TrimPrefix(u.Path, "/")
	if prefix {
		key = strings.TrimSuffix(key, "/")
	}
	if key == "" || path.Clean(key) != key || strings.HasPrefix(key, "/") || key == "." || key == ".." || strings.HasPrefix(key, "../") || strings.ContainsAny(key, "\\\x00") {
		return location{}, errors.New("expected a nonempty, unambiguous S3 key or dedicated prefix")
	}
	return location{bucket: u.Host, key: key}, nil
}

// ValidatePrefix checks the scope of scheduled retention without contacting storage.
func ValidatePrefix(prefix string) error {
	_, err := parse(prefix, true)
	return err
}

// Put creates one archive without overwriting an existing backup.
func Put(ctx context.Context, uri string, data []byte) error {
	dst, err := parse(uri, false)
	if err != nil {
		return err
	}
	if scheduled.MatchString(path.Base(dst.key)) {
		return errors.New("filename reserved for scheduled backup retention")
	}
	return dst.put(ctx, data)
}

func (dst location) put(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("refusing to publish an empty archive")
	}
	if dst.bucket != "" {
		return dst.upload(ctx, data)
	}
	dir := filepath.Dir(dst.key)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".caesium-backup-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close(), ctx.Err()); err != nil {
		return err
	}
	// A hard link publishes the complete 0600 file atomically and, unlike
	// rename, fails if another writer already claimed this name.
	if err := os.Link(f.Name(), dst.key); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Get bounds reads even when storage returns an unknown or false content length.
func Get(ctx context.Context, uri string, maxBytes int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, errors.New("invalid backup size limit")
	}
	src, err := parse(uri, false)
	if err != nil {
		return nil, err
	}
	var r io.ReadCloser
	if src.bucket != "" {
		r, err = src.download(ctx)
	} else {
		info, statErr := os.Lstat(src.key)
		if statErr != nil {
			return nil, statErr
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("backup must be a regular file")
		}
		r, err = os.Open(src.key)
	}
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err = errors.Join(err, r.Close(), ctx.Err()); err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("backup exceeds size limit")
	}
	return data, nil
}

const timestamp = "20060102T150405.000000000Z"

var scheduled = regexp.MustCompile(`^caesium-[0-9]{8}T[0-9]{6}\.[0-9]{9}Z-[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.cdb$`)

// Save publishes before pruning. A nonempty URI with an error means the new
// backup was published but retention could not be completed.
func Save(ctx context.Context, prefix string, data []byte, keep int, captured time.Time) (string, error) {
	if keep < 1 {
		return "", errors.New("backup retention must be positive")
	}
	dir, err := parse(prefix, true)
	if err != nil {
		return "", err
	}
	name := "caesium-" + captured.UTC().Format(timestamp) + "-" + uuid.NewString() + ".cdb"
	dst := dir
	dst.key = filepath.Join(dir.key, name)
	uri := dst.key
	if dir.bucket != "" {
		dst.key = dir.key + "/" + name
		uri = (&url.URL{Scheme: "s3", Host: dir.bucket, Path: "/" + dst.key}).String()
	}
	if err := dst.put(ctx, data); err != nil {
		return "", err
	}
	if err := dir.prune(ctx, name, keep); err != nil {
		return uri, fmt.Errorf("backup published, retention failed: %w", err)
	}
	return uri, nil
}

func (dir location) prune(ctx context.Context, current string, keep int) error {
	var names []string
	var remove func(string) error
	if dir.bucket != "" {
		var err error
		names, remove, err = dir.listS3(ctx)
		if err != nil {
			return err
		}
	} else {
		entries, err := os.ReadDir(dir.key)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && scheduled.MatchString(entry.Name()) {
				names = append(names, entry.Name())
			}
		}
		remove = func(name string) error { return os.Remove(filepath.Join(dir.key, name)) }
	}
	slices.Sort(names)
	// A stale listing or a clock moving backwards must not destroy the
	// backup we just took. A later successful run can retry retention.
	if !slices.Contains(names, current) {
		return errors.New("new backup missing from listing")
	}
	cut := len(names) - keep
	if cut > 0 && names[cut-1] >= current {
		return errors.New("new backup sorts before retained archives")
	}
	for i := 0; i < cut; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := remove(names[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
