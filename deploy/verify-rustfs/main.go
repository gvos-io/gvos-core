// verify-rustfs exercises the recpipe S3 backend against a live RustFS
// (compose service rustfs, host port GVOS_RUSTFS_PORT / default 29000).
//
// Usage (from repo root or deploy/):
//
//	go run ./deploy/verify-rustfs
//
// Env (optional overrides):
//
//	GVOS_RECORDING_S3_ENDPOINT   default 127.0.0.1:29000
//	GVOS_RECORDING_S3_AK         default gvos
//	GVOS_RECORDING_S3_SK         default gvos-rustfs-secret
//	GVOS_RECORDING_S3_BUCKET     default gvos-recordings
//	GVOS_RECORDING_S3_SECURE     default 0
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gvos-io/gvos-core/internal/recpipe"
)

func main() {
	ep := env("GVOS_RECORDING_S3_ENDPOINT", "127.0.0.1:29000")
	// In-compose hostname is useless from the host; rewrite for local verify.
	if strings.HasPrefix(ep, "rustfs:") {
		port := "29000"
		if p := os.Getenv("GVOS_RUSTFS_PORT"); p != "" {
			port = p
		}
		ep = "127.0.0.1:" + port
	}
	ak := env("GVOS_RECORDING_S3_AK", "gvos")
	sk := env("GVOS_RECORDING_S3_SK", "gvos-rustfs-secret")
	bucket := env("GVOS_RECORDING_S3_BUCKET", "gvos-recordings")
	secure := os.Getenv("GVOS_RECORDING_S3_SECURE") == "1" || os.Getenv("GVOS_RECORDING_S3_SECURE") == "true"

	scheme := "http"
	if secure {
		scheme = "https"
	}
	healthURL := fmt.Sprintf("%s://%s/health", scheme, ep)
	fmt.Printf("1) health %s ... ", healthURL)
	if err := waitHealth(healthURL, 30*time.Second); err != nil {
		fail(err)
	}
	fmt.Println("ok")

	fmt.Printf("2) NewS3 endpoint=%s bucket=%s ... ", ep, bucket)
	store, err := recpipe.NewS3(ep, ak, sk, bucket, secure)
	if err != nil {
		fail(err)
	}
	fmt.Println("ok")

	dir, err := os.MkdirTemp("", "rustfs-verify-*")
	if err != nil {
		fail(err)
	}
	defer os.RemoveAll(dir)
	src := filepath.Join(dir, "agent.mp3")
	payload := []byte("gvos-rustfs-verify-" + time.Now().Format(time.RFC3339Nano))
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		fail(err)
	}

	key := fmt.Sprintf("recordings/verify/%d.mp3", time.Now().UnixNano())
	fmt.Printf("3) Put %s ... ", key)
	loc, err := store.Put(context.Background(), key, src)
	if err != nil {
		fail(err)
	}
	fmt.Printf("ok locator=%s\n", loc)

	fmt.Printf("4) PresignGet ... ")
	url, err := store.PresignGet(context.Background(), key, 5*time.Minute)
	if err != nil {
		fail(err)
	}
	fmt.Println("ok")

	fmt.Printf("5) GET presigned ... ")
	resp, err := http.Get(url)
	if err != nil {
		fail(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		fail(fmt.Errorf("status %d body=%q", resp.StatusCode, truncate(body, 200)))
	}
	if string(body) != string(payload) {
		fail(fmt.Errorf("bytes mismatch got=%q", truncate(body, 80)))
	}
	fmt.Println("ok")

	fmt.Printf("6) Delete ... ")
	if err := store.Delete(context.Background(), key); err != nil {
		fail(err)
	}
	fmt.Println("ok")

	fmt.Println("rustfs verify passed")
}

func waitHealth(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
			last = fmt.Errorf("status %d", resp.StatusCode)
		} else {
			last = err
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("health not ready: %w", last)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
	os.Exit(1)
}
