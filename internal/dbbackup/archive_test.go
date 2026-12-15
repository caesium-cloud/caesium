package dbbackup

import (
	"bytes"
	"crypto/cipher"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/pkg/db"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/stretchr/testify/require"
)

func testKey(t *testing.T, digit string) (string, cipher.AEAD) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat(digit, 64)+"\n"), 0600))
	key, err := readKey(path)
	require.NoError(t, err)
	return path, key
}

func TestAuthenticatedArchive(t *testing.T) {
	_, key := testKey(t, "a")
	_, wrong := testKey(t, "b")
	for _, shards := range []int{1, 2, 11} {
		images := make(map[string][]byte)
		for _, name := range db.BackupDatabaseNames(shards) {
			images[name] = []byte(sqliteMagic + "private-" + name)
		}
		want, data, err := seal(key, time.Unix(10, 11), shards, images)
		require.NoError(t, err)
		require.False(t, bytes.Contains(data, []byte("private-")))
		_, other, err := seal(key, time.Unix(10, 11), shards, images)
		require.NoError(t, err)
		require.NotEqual(t, data, other)
		got, decoded, err := unseal(key, bytes.Clone(data))
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, images, decoded)
		_, _, err = unseal(wrong, bytes.Clone(data))
		require.ErrorContains(t, err, "authentication")
		for _, i := range []int{0, len(magic) - 1, len(magic), len(data) / 2, len(data) - 1} {
			bad := bytes.Clone(data)
			bad[i] ^= 1
			_, _, err = unseal(key, bad)
			require.Error(t, err)
			_, _, err = unseal(key, bytes.Clone(data[:i]))
			require.Error(t, err)
		}
		delete(images, "caesium")
		_, _, err = seal(key, time.Unix(10, 11), shards, images)
		require.Error(t, err)
	}
}

func TestRejectAuthenticatedMalformedEntries(t *testing.T) {
	_, key := testKey(t, "a")
	_, data, err := seal(key, time.Unix(10, 11), 1, map[string][]byte{"caesium": []byte(sqliteMagic)})
	require.NoError(t, err)
	plain, err := key.Open(nil, nil, data[len(magic):], []byte(magic))
	require.NoError(t, err)
	for _, i := range []int{8, 12, 13, 20, 24} {
		bad := bytes.Clone(plain)
		bad[i] = 255
		_, _, err = unseal(key, key.Seal([]byte(magic), nil, bad, []byte(magic)))
		require.Error(t, err)
	}
	for _, bad := range [][]byte{nil, plain[:12], plain[:len(plain)-1], append(plain, 0)} {
		_, _, err = unseal(key, key.Seal([]byte(magic), nil, bad, []byte(magic)))
		require.Error(t, err)
	}
}

func TestBackupConfiguration(t *testing.T) {
	dir := t.TempDir()
	key, _ := testKey(t, "c")
	v := env.Environment{DatabasePath: dir, DatabaseShards: 1}
	_, err := New(v)
	require.NoError(t, err)
	v.DatabaseShards = 2
	v.BackupSocket = filepath.Join(dir, "control.sock")
	_, err = New(v)
	require.ErrorContains(t, err, "KEY_FILE")
	v.BackupKeyFile = key
	_, err = New(v)
	require.NoError(t, err)
	v.BackupSchedule = "0 2 * * *"
	_, err = New(v)
	require.Error(t, err)
	v.BackupDestination = "s3://bucket/caesium"
	_, err = New(v)
	require.ErrorContains(t, err, "KEEP")
	v.BackupKeep = 2
	_, err = New(v)
	require.NoError(t, err)
	for _, invalid := range []string{"not cron", "@every 0s", "0 2 31 2 *"} {
		v.BackupSchedule = invalid
		_, err = New(v)
		require.Error(t, err, invalid)
	}
	v.BackupSchedule = "@every 30m"
	v.DatabaseType = "postgres"
	_, err = New(v)
	require.ErrorContains(t, err, "dqlite")
	v.DatabaseType = "internal"
	for _, raw := range []string{"", strings.Repeat("a", 65), strings.Repeat("z", 64), strings.Repeat("a", 64) + "\n\n"} {
		require.NoError(t, os.WriteFile(key, []byte(raw), 0600))
		_, err = New(v)
		require.Error(t, err)
	}
}

func TestIntervalScheduleAlignedAcrossRestarts(t *testing.T) {
	key, _ := testKey(t, "c")
	v := env.Environment{DatabaseShards: 1, BackupKeyFile: key, BackupKeep: 2, BackupDestination: t.TempDir(), BackupSchedule: "@every 6h"}
	boundary := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
	for _, before := range []time.Duration{5 * time.Hour, 3 * time.Second, time.Nanosecond} {
		s, err := New(v)
		require.NoError(t, err)
		require.Equal(t, boundary, s.schedule.Next(boundary.Add(-before)))
		require.Equal(t, boundary.Add(6*time.Hour), s.schedule.Next(boundary))
	}
}
