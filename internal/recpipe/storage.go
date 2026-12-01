// storage.go: the object-storage seam for the recording pipeline
// (recording-oss-upgrade-plan §2.2). LocalFS is the POC-grade backend;
// S3-compatible stores (local RustFS, aliyun OSS S3 mode, …) plug into
// the same interface via the minio-go S3 SDK — the R0-era decision that
// the Go uploader is the only OSS exit stays unchanged.
package recpipe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Storage is one object backend.
type Storage interface {
	// Put uploads a local file under objectKey; returns the opaque
	// locator the play endpoint resolves later.
	Put(ctx context.Context, objectKey, localPath string) (locator string, err error)
	// Delete removes the object (retention policy / manual cleanup).
	Delete(ctx context.Context, objectKey string) error
	// Kind names the backend ("local", "oss", ...) — surfaced in stats.
	Kind() string
}

// Deleter is optional: backends that can remove stored objects
// (LocalFS implements it; the S3 face follows the same shape).
type Deleter interface {
	Delete(ctx context.Context, objectKey string) error
}

// Presigner is optional: S3-compatible backends return a time-boxed
// GET URL so the browser plays audio without proxying through gv-core.
type Presigner interface {
	PresignGet(ctx context.Context, objectKey string, ttl time.Duration) (url string, err error)
}

// LocalFS stores objects under a root directory; the locator is the
// absolute file path (the play endpoint streams from it).
type LocalFS struct {
	Root string
}

// Put copies the file into the backend root (os.Rename when same
// filesystem, copy otherwise — always copy: the output dir may be a
// different mount than the archive).
func (l *LocalFS) Put(_ context.Context, objectKey, localPath string) (string, error) {
	dst := filepath.Join(l.Root, filepath.FromSlash(objectKey))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	data, err := os.ReadFile(localPath)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

// Delete removes the object file (missing = fine).
func (l *LocalFS) Delete(_ context.Context, objectKey string) error {
	err := os.Remove(filepath.Join(l.Root, filepath.FromSlash(objectKey)))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Kind implements Storage.
func (l *LocalFS) Kind() string { return "local" }

// objectKeyFromPath derives a stable content-ish key: recordings/<ymd>/<hash>.mp3
// (the call/track classification happens in the uploader; this is the
// raw-landing layout used before classification).
func objectKeyFromPath(localPath string, at time.Time) string {
	sum := sha256.Sum256([]byte(localPath))
	key := hex.EncodeToString(sum[:])[:16]
	return fmt.Sprintf("recordings/%s/%s.mp3", at.Format("2006-01"), key)
}

// fileModTime is the metadata timestamp used for the month bucket.
func fileModTime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Now()
	}
	return st.ModTime()
}

// ---- S3-compatible backend (the OSS-compatible exit) ----

// S3 stores objects on any S3-compatible endpoint (compose RustFS for
// local demos; aliyun OSS S3 mode in production). Enabled via
// GVOS_RECORDING_S3_ENDPOINT (+ _AK/_SK/_BUCKET); GVOS_RECORDING_S3_SECURE
// selects TLS (default on). The client library is minio-go (S3 SDK), not
// a MinIO server dependency.
type S3 struct {
	Client *minio.Client
	Bucket string
	scheme string
}

// NewS3 builds the backend from the env tuple; a failed client
// construction is a hard error (the pipeline refuses to run without
// its archive).
func NewS3(endpoint, accessKey, secretKey, bucket string, secure bool) (*S3, error) {
	cli, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: secure,
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cli.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
		exists, eb := cli.BucketExists(ctx, bucket)
		if !exists || eb != nil {
			return nil, fmt.Errorf("s3 bucket %s: %w", bucket, err)
		}
	}
	return &S3{Client: cli, Bucket: bucket, scheme: "http"}, nil
}

// Put streams the local file into the bucket (multipart by the SDK).
func (s *S3) Put(ctx context.Context, objectKey, localPath string) (string, error) {
	_, err := s.Client.FPutObject(ctx, s.Bucket, objectKey, localPath,
		minio.PutObjectOptions{
			ContentType:          "audio/mpeg",
			DisableContentSha256: false, // single-shot PUT (S3-simple); streaming chunked mode breaks naive proxies
		})
	if err != nil {
		return "", err
	}
	return s.Locator(objectKey), nil
}

// Delete removes the object.
func (s *S3) Delete(ctx context.Context, objectKey string) error {
	return s.Client.RemoveObject(ctx, s.Bucket, objectKey, minio.RemoveObjectOptions{})
}

// Kind implements Storage.
func (s *S3) Kind() string { return "s3" }

// Locator is the canonical object URI (play API resolves via the SDK).
func (s *S3) Locator(objectKey string) string {
	return fmt.Sprintf("s3://%s/%s", s.Bucket, objectKey)
}

// ObjectKeyFromLocator parses s3://bucket/key → key (same bucket assumed).
func (s *S3) ObjectKeyFromLocator(locator string) (string, bool) {
	const pfx = "s3://"
	if !strings.HasPrefix(locator, pfx) {
		return "", false
	}
	rest := locator[len(pfx):]
	_, key, ok := strings.Cut(rest, "/")
	if !ok || key == "" {
		return "", false
	}
	return key, true
}

// PresignGet implements Presigner (R3 OSS play path).
func (s *S3) PresignGet(ctx context.Context, objectKey string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	u, err := s.Client.PresignedGetObject(ctx, s.Bucket, objectKey, ttl, nil)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}
