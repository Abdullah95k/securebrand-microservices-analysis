package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// FaceCompare compares face models on a sample of the stored crops (the
// owner's D-133): a test beside the live service, which reads none of it.
type FaceCompare struct {
	// Sample names the sample: the same name goes on where it stopped.
	Sample string
	Faces  int
	// People are face numbers by person, picked by eye.
	People [][]int64
	Server *faces.Compare
	// Crop reads a stored crop; errNoCrop when it is gone.
	Crop func(ctx context.Context, key string) ([]byte, error)
	// Wait is how long the server may take to load its models, and to come
	// back when a request fails.
	Wait time.Duration
}

var errNoCrop = errors.New("faces compare: the crop is gone")

// BucketCrops reads crops from the faces bucket.
func BucketCrops(c *minio.Client, bucket string) func(context.Context, string) ([]byte, error) {
	return func(ctx context.Context, key string) ([]byte, error) {
		o, err := c.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
		if err == nil {
			defer func() { _ = o.Close() }()
			var b []byte
			if b, err = io.ReadAll(io.LimitReader(o, 1<<20)); err == nil {
				return b, nil
			}
		}
		if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
			return nil, errNoCrop
		}
		return nil, fmt.Errorf("faces compare: a crop not read: %w", err)
	}
}

// CompareFaces chooses the sample, gets every model's vectors of it, one
// crop at a time, and measures the models. Counts only in its logs.
func (a *App) CompareFaces(ctx context.Context, c FaceCompare) (store.FaceSample, store.FaceComparison, error) {
	var out store.FaceComparison
	var models []string
	if err := c.retry(ctx, func() (err error) {
		models, err = c.Server.Models(ctx)
		return err
	}); err != nil {
		return store.FaceSample{}, out, err
	}
	sample, err := a.Store.SampleFaces(ctx, c.Sample, faces.Embedder, c.Faces, c.People)
	if err != nil {
		return sample, out, err
	}
	slog.Info("faces compare: sample", "new", sample.New, "faces", sample.Faces, "accounts", sample.Accounts,
		"people", sample.People, "of_people", sample.OfPeople, "not_found", sample.NotFound, "models", models)
	var after int64
	done, said := 0, time.Now()
	for {
		todo, err := a.Store.CompareTodo(ctx, c.Sample, models, after, 200)
		if err != nil {
			return sample, out, err
		}
		if len(todo) == 0 {
			break
		}
		for _, f := range todo {
			after = f.Face
			if err := c.face(ctx, a.Store, f); err != nil {
				return sample, out, err
			}
			done++
			if time.Since(said) >= time.Minute {
				slog.Info("faces compare: vectors", "done", done)
				said = time.Now()
			}
		}
	}
	slog.Info("faces compare: vectors complete, measuring", "done", done)
	m := a.Cfg.Analysis.Faces.Match
	out, err = a.Store.CompareFaces(ctx, c.Sample, models, faceMatchParams(m))
	return sample, out, err
}

func (c FaceCompare) face(ctx context.Context, st *store.Store, f store.CompareCrop) error {
	var v faces.Vectors
	err := c.retry(ctx, func() error {
		crop, err := c.Crop(ctx, f.CropKey)
		if err != nil {
			return err
		}
		v, err = c.Server.Embed(ctx, crop, f.Missing)
		return err
	})
	switch {
	case errors.Is(err, errNoCrop), errors.Is(err, faces.ErrUnreadable):
		return st.CompareUnreadable(ctx, c.Sample, f.Face)
	case err != nil:
		return err
	}
	return st.StoreCompareVectors(ctx, c.Sample, f.Face, v.Vectors, v.Millis)
}

// retry tries again each second until Wait is over; a crop that is gone or
// can't be read is an answer.
func (c FaceCompare) retry(ctx context.Context, fn func() error) error {
	until := time.Now().Add(c.Wait)
	for {
		err := fn()
		if err == nil || errors.Is(err, errNoCrop) || errors.Is(err, faces.ErrUnreadable) || time.Now().After(until) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
