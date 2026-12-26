package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// FileBatcher builds a batch in a file rather than in memory, for requests
// that carry pictures: a batch of them is tens of megabytes.
type FileBatcher interface {
	// NewBatchFile starts an empty batch in a file of its own in dir (""
	// = the system's temporary directory).
	NewBatchFile(dir string) (*BatchFile, error)
}

// BatchFile is a provider batch written to disk a request at a time and sent
// from there: only the request being added is ever in memory. The file has no
// name once it is open, so nothing of it stays behind a process that is
// killed. It is not safe for concurrent use.
type BatchFile struct {
	f    *os.File
	n    int
	size int64
	// head and tail frame the requests, which are separated by a comma;
	// encode writes one.
	head, tail string
	encode     func(Request) ([]byte, error)
	send       func(ctx context.Context, body io.Reader, size int64, requests int) (string, error)
}

// NewBatchFile creates the file, for a provider's FileBatcher.
func NewBatchFile(dir, head, tail string, encode func(Request) ([]byte, error),
	send func(ctx context.Context, body io.Reader, size int64, requests int) (string, error)) (*BatchFile, error) {
	f, err := os.CreateTemp(dir, "sb-batch-*")
	if err != nil {
		return nil, fmt.Errorf("batch file: %w", err)
	}
	err = os.Remove(f.Name())
	if err == nil {
		_, err = f.WriteAt([]byte(head), 0)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("batch file: %w", err), f.Close())
	}
	return &BatchFile{f: f, size: int64(len(head)), head: head, tail: tail, encode: encode, send: send}, nil
}

// Add writes a request. One that can't be written is not in the batch: the
// next one takes its place in the file.
func (b *BatchFile) Add(req Request) error {
	body, err := b.encode(req)
	if err != nil {
		return fmt.Errorf("batch file: %w", err)
	}
	if b.n > 0 {
		body = append([]byte{','}, body...)
	}
	if _, err := b.f.WriteAt(body, b.size); err != nil {
		return fmt.Errorf("batch file: %w", err)
	}
	b.n++
	b.size += int64(len(body))
	return nil
}

// Len is how many requests the batch holds, Size its bytes so far.
func (b *BatchFile) Len() int    { return b.n }
func (b *BatchFile) Size() int64 { return b.size }

// Submit sends the batch and returns the provider's ID for it. It can be
// called again after an error.
func (b *BatchFile) Submit(ctx context.Context) (string, error) {
	// A longer request that failed to be written may have left its bytes
	// behind the last one.
	if err := b.f.Truncate(b.size); err != nil {
		return "", fmt.Errorf("batch file: %w", err)
	}
	if _, err := b.f.WriteAt([]byte(b.tail), b.size); err != nil {
		return "", fmt.Errorf("batch file: %w", err)
	}
	size := b.size + int64(len(b.tail))
	return b.send(ctx, io.NewSectionReader(b.f, 0, size), size, b.n)
}

// Close gives the file's space back.
func (b *BatchFile) Close() error { return b.f.Close() }
