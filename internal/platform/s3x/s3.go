// Package s3x opens an S3-compatible client (AWS S3, MinIO, SeaweedFS, ...).
package s3x

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Unanswered reports whether err means that the storage couldn't be asked or
// couldn't answer just now (no connection, a timeout, a connection cut, an
// HTTP 5xx, too many requests), and not its answer about one object.
func Unanswered(err error) bool {
	if err == nil {
		return false
	}
	var r minio.ErrorResponse
	if errors.As(err, &r) {
		return r.StatusCode >= 500 || r.StatusCode == http.StatusTooManyRequests || r.StatusCode == http.StatusRequestTimeout
	}
	return true
}

// Open returns a client and ensures the buckets exist.
func Open(ctx context.Context, endpoint, access, secret, region string, useSSL bool, buckets ...string) (*minio.Client, error) {
	c, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(access, secret, ""),
		Secure: useSSL,
		Region: region,
	})
	if err != nil {
		return nil, fmt.Errorf("s3: %w", err)
	}
	for _, b := range buckets {
		if b == "" {
			continue
		}
		ok, err := c.BucketExists(ctx, b)
		if err != nil {
			return nil, fmt.Errorf("s3: bucket %s: %w", b, err)
		}
		if !ok {
			if err := c.MakeBucket(ctx, b, minio.MakeBucketOptions{Region: region}); err != nil {
				return nil, fmt.Errorf("s3: make bucket %s: %w", b, err)
			}
		}
	}
	return c, nil
}
