// Package dbbackup exports and restores authenticated, whole-cluster dqlite backups.
package dbbackup

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/caesium-cloud/caesium/pkg/db"
)

// The native Dump API materializes a whole database. Bound the aggregate
// image size, with room for entry framing, the version, nonce and GCM tag.
const (
	maxImages   = 256 << 20
	maxArchive  = maxImages + (1 << 20)
	maxShards   = 1024
	magic       = "CAESIUM\x01"
	sqliteMagic = "SQLite format 3\x00"
)

type Summary struct {
	CreatedAt time.Time `json:"created_at"`
	Shards    int       `json:"shards"`
	Databases []string  `json:"databases"`
	Bytes     int       `json:"bytes"`
	SHA256    string    `json:"sha256"`
}

func readKey(path string) (cipher.AEAD, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open backup key file: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 67))
	if err != nil {
		return nil, err
	}
	defer clear(data)
	s := bytes.TrimSuffix(bytes.TrimSuffix(data, []byte("\n")), []byte("\r"))
	var key [32]byte
	defer clear(key[:])
	if len(s) != 64 {
		return nil, errors.New("backup key must be 64 hexadecimal characters")
	}
	if _, err := hex.Decode(key[:], s); err != nil {
		return nil, errors.New("invalid hexadecimal backup key")
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func digest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func validShards(shards int) bool { return shards >= 1 && shards <= maxShards }

// Version 1 authenticates the magic as associated data. The encrypted payload
// contains a Unix time in nanoseconds, a shard count, then ordered length-prefixed names and
// SQLite images. All integers are big-endian. Names never become file paths.
func seal(key cipher.AEAD, captured time.Time, shards int, images map[string][]byte) (Summary, []byte, error) {
	if !validShards(shards) {
		return Summary{}, nil, errors.New("unsupported backup shard count")
	}
	names := db.BackupDatabaseNames(shards)
	if len(images) != len(names) {
		return Summary{}, nil, errors.New("incomplete backup database set")
	}
	size := 0
	for _, name := range names {
		image := images[name]
		if !bytes.HasPrefix(image, []byte(sqliteMagic)) || len(image) > maxImages-size {
			return Summary{}, nil, fmt.Errorf("invalid or oversized image for %s", name)
		}
		size += len(image)
	}
	info := Summary{CreatedAt: captured.UTC(), Shards: shards, Databases: names}
	buf := make([]byte, len(magic), len(magic)+12+size+64*len(names)+key.Overhead())
	copy(buf, magic)
	buf = binary.BigEndian.AppendUint64(buf, uint64(info.CreatedAt.UnixNano()))
	buf = binary.BigEndian.AppendUint32(buf, uint32(shards))
	for _, name := range names {
		buf = append(buf, byte(len(name)))
		buf = append(buf, name...)
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(images[name])))
		buf = append(buf, images[name]...)
	}
	out := key.Seal(buf[:len(magic)], nil, buf[len(magic):], []byte(magic))
	info.Bytes = len(out)
	info.SHA256 = digest(out)
	return info, out, nil
}

// unseal decrypts in place. Verify authentication before interpreting any
// lengths, creating temporary files or starting the isolated restore node.
func unseal(key cipher.AEAD, data []byte) (Summary, map[string][]byte, error) {
	if len(data) > maxArchive || !bytes.HasPrefix(data, []byte(magic)) {
		return Summary{}, nil, errors.New("invalid or unsupported backup format")
	}
	info := Summary{Bytes: len(data), SHA256: digest(data)}
	payload := data[len(magic):]
	plain, err := key.Open(payload[:0], nil, payload, []byte(magic))
	if err != nil {
		return Summary{}, nil, errors.New("backup authentication failed, check key and archive integrity")
	}
	if len(plain) < 12 {
		return Summary{}, nil, errors.New("truncated backup header")
	}
	info.CreatedAt = time.Unix(0, int64(binary.BigEndian.Uint64(plain))).UTC()
	info.Shards = int(binary.BigEndian.Uint32(plain[8:]))
	if !validShards(info.Shards) {
		return Summary{}, nil, errors.New("invalid backup shard count")
	}
	info.Databases = db.BackupDatabaseNames(info.Shards)
	rest := plain[12:]
	images := make(map[string][]byte, len(info.Databases))
	remaining := maxImages
	for _, name := range info.Databases {
		if len(rest) < 5+len(name) || int(rest[0]) != len(name) || string(rest[1:1+len(name)]) != name {
			return Summary{}, nil, fmt.Errorf("missing or out-of-order backup entry %s", name)
		}
		n := int(binary.BigEndian.Uint32(rest[1+len(name):]))
		rest = rest[5+len(name):]
		if n < len(sqliteMagic) || n > remaining || n > len(rest) || !bytes.HasPrefix(rest[:n], []byte(sqliteMagic)) {
			return Summary{}, nil, fmt.Errorf("invalid backup entry %s", name)
		}
		images[name], rest = rest[:n:n], rest[n:]
		remaining -= n
	}
	if len(rest) != 0 {
		return Summary{}, nil, errors.New("unexpected extra backup data")
	}
	return info, images, nil
}
