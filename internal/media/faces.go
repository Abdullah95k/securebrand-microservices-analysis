package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Faces (REQ-028, the owner's D-095): while the worker holds an image, it
// sends it to the face server and keeps the faces found (analysis.faces),
// their crops in the faces bucket. Faces belong to the file: a file with
// the same SHA-256 as one looked at before is only linked to this media.
// No AI provider is involved, so the vision budget doesn't hold faces
// back: a file waiting for the budget has its faces looked for first.

// FaceFinder finds the faces in an image (faces.Client).
type FaceFinder interface {
	Detect(ctx context.Context, img []byte) (*faces.Result, error)
}

// Crops writes and deletes face crops (analysis.faces.bucket).
type Crops interface {
	Put(ctx context.Context, key string, jpeg []byte) error
	Delete(ctx context.Context, key string) error
}

// MinioCrops keeps the crops in an S3-compatible bucket.
type MinioCrops struct {
	Client *minio.Client
	Bucket string
}

// Put writes a crop.
func (m MinioCrops) Put(ctx context.Context, key string, jpeg []byte) error {
	_, err := m.Client.PutObject(ctx, m.Bucket, key, bytes.NewReader(jpeg), int64(len(jpeg)),
		minio.PutObjectOptions{ContentType: "image/jpeg"})
	return err
}

// Delete removes a crop; one already gone is not an error.
func (m MinioCrops) Delete(ctx context.Context, key string) error {
	return m.Client.RemoveObject(ctx, m.Bucket, key, minio.RemoveObjectOptions{})
}

// errFacesUnavailable: the face server couldn't be reached or failed, or a
// crop wasn't written, or the database didn't answer. The file comes back
// after analysis.faces.retry_after without losing a try.
var errFacesUnavailable = errors.New("media: faces not looked for")

// facesOn reports whether this job's faces are looked for: faces set up,
// and an image (video frames follow in F2b).
func (w *Worker) facesOn(j core.MediaJob) bool {
	return w.Faces != nil && w.Crops != nil && !j.IsVideo()
}

// facesCanWait reports whether a file whose faces couldn't be looked for
// may go back to the queue: its deadline (or, without one, a day after it
// arrived) more than media.video.frames_only_within away, at least an hour.
func (w *Worker) facesCanWait(j core.MediaJob) bool {
	if j.DeleteAfter.IsZero() {
		return !j.ReceivedAt.IsZero() && time.Since(j.ReceivedAt) < 24*time.Hour
	}
	within := max(w.Cfg.Video.FramesOnlyWithin, time.Hour)
	return time.Until(j.DeleteAfter) > within
}

// fileSHA is the file's hex SHA-256: the announced one when well formed,
// else the bytes' own.
func fileSHA(j core.MediaJob, data []byte) string {
	if s := strings.ToLower(j.Sha256); validSHA(s) {
		return s
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// cropKey names a crop in the bucket: the file's SHA-256, then the face's
// place in its picture. The same file always gives the same keys, so a
// retry writes over its own crops.
func cropKey(sha string, i int) string {
	return fmt.Sprintf("%s/%d.jpg", sha, i)
}

// facesKnown links the job to its file when the file's faces were looked
// for already, by the announced SHA-256 (no fetch needed).
func (w *Worker) facesKnown(ctx context.Context, j core.MediaJob) (bool, error) {
	sha := strings.ToLower(j.Sha256)
	if !validSHA(sha) {
		return false, nil
	}
	done, err := w.P.Store.FacesChecked(ctx, sha)
	if err != nil || !done {
		return false, err
	}
	if err := w.P.Store.LinkFaceMedia(ctx, sha, j); err != nil {
		return false, err
	}
	ametrics.FaceFiles.WithLabelValues("reused").Inc()
	return true, nil
}

// findFaces looks for the faces in an image the worker holds (img: the
// file's bytes, or its JPEG conversion) and keeps them, linked to this
// media. errFacesUnavailable when it can't be done now.
func (w *Worker) findFaces(ctx context.Context, j core.MediaJob, img []byte) error {
	sha := fileSHA(j, img)
	done, err := w.P.Store.FacesChecked(ctx, sha)
	if err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	if done {
		if err := w.P.Store.LinkFaceMedia(ctx, sha, j); err != nil {
			return fmt.Errorf("%w: %w", errFacesUnavailable, err)
		}
		ametrics.FaceFiles.WithLabelValues("reused").Inc()
		return nil
	}
	r, err := w.Faces.Detect(ctx, img)
	switch {
	case errors.Is(err, faces.ErrUnreadable):
		// Kept as looked at, so the same file isn't sent again.
		if _, err := w.P.Store.StoreFaces(ctx, store.FaceFile{SHA256: sha, Status: store.FacesUnreadable}, nil, j); err != nil {
			return fmt.Errorf("%w: %w", errFacesUnavailable, err)
		}
		ametrics.FaceFiles.WithLabelValues("unreadable").Inc()
		return nil
	case errors.Is(err, faces.ErrRefused):
		// Too large for the server, or a setting it refuses: nothing kept,
		// and the file goes on to its vision call.
		ametrics.FaceFiles.WithLabelValues("refused").Inc()
		slog.Warn("analysis: the face server refused an image; no faces kept", "media", j.MediaID, "platform", j.Platform, "err", err)
		return nil
	case err != nil:
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	kept := make([]store.StoredFace, len(r.Faces))
	for i, f := range r.Faces {
		key := cropKey(sha, i)
		if err := w.Crops.Put(ctx, key, f.Crop); err != nil {
			return fmt.Errorf("%w: crop: %w", errFacesUnavailable, err)
		}
		kept[i] = store.StoredFace{Index: i, Box: f.Box, Landmarks: f.Landmarks, Score: f.Score, Yaw: f.Yaw, Roll: f.Roll,
			Sharpness: f.Sharpness, Quality: f.Quality(), Embedder: r.Embedder, Vector: f.Vector, CropKey: key}
	}
	file := store.FaceFile{SHA256: sha, Status: store.FacesChecked, Detector: r.Detector, Embedder: r.Embedder,
		Width: r.Width, Height: r.Height, Frames: 1, Found: r.Found, Kept: len(r.Faces),
		Small: r.Skipped.Small, Turned: r.Skipped.Turned, OverLimit: r.Skipped.OverLimit, Blurred: r.Skipped.Blurred}
	if _, err := w.P.Store.StoreFaces(ctx, file, kept, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	ametrics.FaceFiles.WithLabelValues("checked").Inc()
	return nil
}

// facesAlone looks for a file's faces when nothing else will be done with
// it now: its vision call waits for the budget, or its vision result is
// reused from an identical file. The file is fetched (unless its faces
// are known by its SHA-256) and read as for the vision call. Only
// errFacesUnavailable is returned; a file that can't be fetched or read is
// left to the vision path, which says so.
func (w *Worker) facesAlone(ctx context.Context, j core.MediaJob) error {
	if known, err := w.facesKnown(ctx, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	} else if known {
		return nil
	}
	var buf bytes.Buffer
	if _, err := w.Objects.Fetch(ctx, j.Bucket, j.Key, w.Cfg.ImageMaxBytes, &buf); err != nil {
		slog.Info("analysis: file not fetched for its faces", "media", j.MediaID, "err", err)
		return nil
	}
	_, faceImg, err := w.readImage(ctx, j, buf.Bytes())
	if err != nil {
		slog.Info("analysis: file not read for its faces", "media", j.MediaID, "err", err)
		return nil
	}
	return w.findFaces(ctx, j, faceImg)
}

// DeleteCrops deletes up to limit crops an erasure queued, and returns how
// many went; a failed one is tried again later.
func DeleteCrops(ctx context.Context, st *store.Store, crops Crops, limit int) (int, error) {
	keys, err := st.FaceCropDeletes(ctx, limit)
	if err != nil {
		return 0, err
	}
	var done []string
	for _, k := range keys {
		if err := crops.Delete(ctx, k); err != nil {
			ametrics.FaceCropDeletes.WithLabelValues("failed").Inc()
			slog.Warn("analysis: face crop not deleted; tried again later", "err", err)
			if ferr := st.FaceCropDeleteFailed(ctx, k); ferr != nil {
				return len(done), ferr
			}
			continue
		}
		ametrics.FaceCropDeletes.WithLabelValues("deleted").Inc()
		done = append(done, k)
	}
	if len(done) == 0 {
		return 0, nil
	}
	return len(done), st.FaceCropsDeleted(ctx, done)
}
