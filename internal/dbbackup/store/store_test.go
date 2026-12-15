package store

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLocalRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	testRoundTrip(t, dir)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 3, "manual and two scheduled backups, no temporary files")
	for _, file := range files {
		info, err := file.Info()
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
}

func testRoundTrip(t *testing.T, prefix string) {
	t.Helper()
	ctx := t.Context()
	manual := prefix + "/manual.cdb"
	require.NoError(t, Put(ctx, manual, []byte("manual")))
	require.Error(t, Put(ctx, manual, []byte("changed")))
	_, err := Get(ctx, manual, 5)
	require.ErrorContains(t, err, "size limit")

	var uris []string
	for _, value := range []string{"one", "two", "three"} {
		uri, err := Save(ctx, prefix+"/", []byte(value), 2, time.Now())
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(uri, prefix+"/caesium-"))
		uris = append(uris, uri)
	}
	_, err = Get(ctx, uris[0], 5)
	require.Error(t, err, "oldest should have expired")
	for uri, want := range map[string]string{manual: "manual", uris[1]: "two", uris[2]: "three"} {
		got, err := Get(ctx, uri, int64(len(want)))
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}

const oldName = "caesium-20010101T000000.000000000Z-1341a23a-ec23-4f3b-b4e1-a058bc1365bf.cdb"

func TestScopedRetention(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	nested := filepath.Join(dir, oldName)
	require.ErrorContains(t, Put(ctx, nested, []byte("manual")), "reserved")
	require.NoError(t, os.Mkdir(nested, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(nested, oldName), []byte("nested"), 0600))
	link := filepath.Join(dir, strings.Replace(oldName, "2001", "2002", 1))
	require.NoError(t, os.Symlink(filepath.Join(nested, oldName), link))
	_, err := Get(ctx, link, 100)
	require.ErrorContains(t, err, "regular file")
	lookalike := filepath.Join(dir, "caesium-other.cdb")
	require.NoError(t, Put(ctx, lookalike, []byte("other")))
	_, err = Save(ctx, dir, []byte("new"), 1, time.Now())
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(nested, oldName))
	require.FileExists(t, link)
	require.FileExists(t, lookalike)
}

func TestNoPruneOnFailure(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, oldName)
	future := filepath.Join(dir, strings.Replace(oldName, "2001", "2999", 1))
	for _, file := range []string{old, future} {
		require.NoError(t, os.WriteFile(file, []byte("previous"), 0600))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Save(ctx, dir, []byte("canceled"), 1, time.Now())
	require.ErrorIs(t, err, context.Canceled)
	_, err = Save(t.Context(), dir, nil, 1, time.Now())
	require.ErrorContains(t, err, "empty")
	_, err = Save(t.Context(), dir, []byte("invalid"), 0, time.Now())
	require.ErrorContains(t, err, "retention")
	uri, err := Save(t.Context(), dir, []byte("new"), 1, time.Now())
	require.ErrorContains(t, err, "retention failed")
	require.FileExists(t, uri)
	require.FileExists(t, old)
	require.FileExists(t, future)
}

func TestValidatePrefix(t *testing.T) {
	for _, bad := range []string{"", ".", "/", "../backups", "db/../backup", "s3:/bucket/key", "s3://bucket", "s3://bucket/", "s3://bucket//", "s3://bucket/a/../b", "s3://bucket/%2e%2e", "s3://bucket/key%00", "s3://user@bucket/key", "s3://bucket/key?q", "https://bucket/key"} {
		require.Error(t, ValidatePrefix(bad), bad)
	}
	for _, good := range []string{"backup", "/tmp/backup/", "s3://bucket/db/cluster/"} {
		require.NoError(t, ValidatePrefix(good), good)
	}
}

func s3Fixture(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL_S3", server.URL)
}

func TestS3FailedUploadSkipsRetention(t *testing.T) {
	s3Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/backups/db/caesium-") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if r.Header.Get("If-None-Match") != "*" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			t.Error("expected a signed conditional PUT")
		}
		w.WriteHeader(http.StatusForbidden)
	})
	uri, err := Save(t.Context(), "s3://backups/db", []byte("failed"), 1, time.Now())
	require.ErrorContains(t, err, "403")
	require.Empty(t, uri)
}

func TestS3RetentionListsAllPagesBeforeDeleting(t *testing.T) {
	var uploaded atomic.Value
	var deleted atomic.Int32
	s3Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			uploaded.Store(strings.TrimPrefix(r.URL.Path, "/backups/"))
		case http.MethodGet:
			query := r.URL.Query()
			if query.Get("prefix") != "db/" || query.Get("delimiter") != "/" {
				t.Errorf("unscoped list %s", r.URL)
			}
			if query.Get("continuation-token") == "next" {
				fmt.Fprintf(w, "<ListBucketResult><Contents><Key>%s</Key></Contents></ListBucketResult>", uploaded.Load())
				return
			}
			fmt.Fprintf(w, `<ListBucketResult>
				<Contents><Key>db/%[1]s</Key></Contents>
				<Contents><Key>db/nested/%[1]s</Key></Contents>
				<Contents><Key>other/%[1]s</Key></Contents>
				<Contents><Key>db/manual.cdb</Key></Contents>
				<IsTruncated>true</IsTruncated>
				<NextContinuationToken>next</NextContinuationToken>
			</ListBucketResult>`, oldName)
		case http.MethodDelete:
			if r.URL.Path != "/backups/db/"+oldName {
				t.Errorf("unexpected deletion %s", r.URL)
			}
			deleted.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	})
	uri, err := Save(t.Context(), "s3://backups/db", []byte("archive"), 1, time.Now())
	require.NoError(t, err)
	require.Equal(t, "s3://backups/"+uploaded.Load().(string), uri)
	require.EqualValues(t, 1, deleted.Load())
}

func TestS3ConditionalWriteReconcilesLostResponse(t *testing.T) {
	for _, tc := range []struct {
		name, stored string
		status       int
		success      bool
	}{
		{"identical", "archive", 200, true},
		{"different", "changed", 200, false},
		{"longer", "archive!", 200, false},
		{"unreadable", "", 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var puts, gets atomic.Int32
			s3Fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/backups/manual.cdb" {
					t.Errorf("unexpected key %s", r.URL.Path)
				}
				switch r.Method {
				case http.MethodPut:
					if r.Header.Get("If-None-Match") != "*" {
						t.Error("missing conditional create")
					}
					if puts.Add(1) == 1 {
						// Simulate storage accepting the first PUT but losing its acknowledgement.
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusPreconditionFailed)
				case http.MethodGet:
					gets.Add(1)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.stored))
				default:
					t.Errorf("unexpected %s", r.Method)
				}
			})
			err := Put(t.Context(), "s3://backups/manual.cdb", []byte("archive"))
			if tc.success {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "412")
			}
			require.EqualValues(t, 2, puts.Load())
			require.EqualValues(t, 1, gets.Load())
		})
	}
}
