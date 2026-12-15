package dbbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/caesium-cloud/caesium/internal/dbbackup/recovery"
	"github.com/caesium-cloud/caesium/internal/dbbackup/store"
	"github.com/caesium-cloud/caesium/pkg/log"
)

// Use a private runtime directory. Reclaim only a refused socket left over
// after a hard stop. A regular file or a live listener must survive startup.
func bind(ctx context.Context, path string) (net.Listener, error) {
	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "unix", path)
	if errors.Is(err, syscall.EADDRINUSE) {
		fi, statErr := os.Lstat(path)
		if statErr != nil || fi.Mode()&os.ModeSocket == 0 {
			return nil, err
		}
		conn, dialErr := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
		if dialErr == nil {
			_ = conn.Close()
			return nil, err
		}
		now, statErr := os.Lstat(path)
		if !errors.Is(dialErr, syscall.ECONNREFUSED) || statErr != nil || !os.SameFile(fi, now) {
			return nil, err
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
		ln, err = lc.Listen(ctx, "unix", path)
	}
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

func (s *Service) listen(ctx context.Context, runAsync func(func()), reportErr func(error)) error {
	ln, err := bind(ctx, s.socket)
	if err != nil {
		return fmt.Errorf("listen on backup socket: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /backup", s.serve)
	srv := &http.Server{Handler: mux, BaseContext: func(net.Listener) context.Context { return ctx }, ReadTimeout: 5 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 5 * time.Second}
	runAsync(func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			reportErr(err)
		}
	})
	runAsync(func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(stop); err != nil {
			_ = srv.Close()
		}
	})
	return nil
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	sent := false
	err := s.export(r.Context(), "manual", func(info Summary, data []byte) error {
		meta, err := json.Marshal(info)
		if err != nil {
			return err
		}
		w.Header().Set("X-Caesium-Backup", string(meta))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		sent = true
		_, err = w.Write(data)
		return err
	})
	if err != nil {
		log.Error("manual database backup failed", "error", err)
		if !sent {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		}
	}
}

// Backup sends no destination or credentials to the running server. The
// operator's own process publishes the encrypted response.
func Backup(ctx context.Context, socket, output string) (Summary, error) {
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/backup", nil)
	if err != nil {
		return Summary{}, err
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Summary{}, fmt.Errorf("backup server: %s: %s", resp.Status, body)
	}
	var info Summary
	if err := json.Unmarshal([]byte(resp.Header.Get("X-Caesium-Backup")), &info); err != nil {
		return Summary{}, err
	}
	if info.Bytes <= 0 || info.Bytes > maxArchive || int64(info.Bytes) != resp.ContentLength {
		return Summary{}, errors.New("invalid backup size")
	}
	data := make([]byte, info.Bytes)
	if _, err := io.ReadFull(resp.Body, data); err != nil {
		return Summary{}, err
	}
	if digest(data) != info.SHA256 {
		return Summary{}, errors.New("backup checksum mismatch")
	}
	return info, store.Put(ctx, output, data)
}

func Restore(ctx context.Context, input, keyFile, target string) (Summary, error) {
	key, err := readKey(keyFile)
	if err != nil {
		return Summary{}, err
	}
	data, err := store.Get(ctx, input, maxArchive)
	if err != nil {
		return Summary{}, err
	}
	info, images, err := unseal(key, data)
	if err != nil {
		return Summary{}, err
	}
	return info, recovery.Restore(ctx, target, images)
}
