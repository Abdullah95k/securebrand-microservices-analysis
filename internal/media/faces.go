package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Faces (REQ-028, the owner's D-095): while the worker holds an image or a
// video's frames, it sends them to the face server and keeps the faces
// found (analysis.faces), their crops in the faces bucket; a video keeps
// the best face of each person it shows, with its frame's time. Faces
// belong to the file: a file with the same SHA-256 as one looked at before
// is only linked to this media. No AI provider is involved, so the vision
// budget doesn't hold faces back: a file waiting for the budget has its
// faces looked for first.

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

// facesOn reports whether this job's faces are looked for: faces set up
// (images and videos alike).
func (w *Worker) facesOn(core.MediaJob) bool {
	return w.Faces != nil && w.Crops != nil
}

// facesMissing reports whether faces are on in the settings but couldn't be
// set up at start (no bucket, or no analysis.faces). A commenter's picture
// then waits: acknowledged, its collector deletes it, and its faces are the
// only thing it is kept for.
func (w *Worker) facesMissing(j core.MediaJob) bool {
	return w.P.Cfg.Faces.Enabled && w.P.Cfg.Faces.AvatarDailyCap > 0 && !w.facesOn(j)
}

// facesMissingRetry is how long such a picture waits before it is looked at
// again.
const facesMissingRetry = 10 * time.Minute

// frameSide is the size a video's frames are taken at: analysis.faces.
// frame_side with faces on (the vision call gets them shrunk to media.
// video.frame_side), else media.video.frame_side.
func (w *Worker) frameSide(j core.MediaJob) int {
	if w.facesOn(j) && w.P.Cfg.Faces.FrameSide > w.Cfg.Video.FrameSide {
		return w.P.Cfg.Faces.FrameSide
	}
	return w.Cfg.Video.FrameSide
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

// videoSHA is a video's hex SHA-256: the announced one when well formed,
// else its file's (the temporary copy at path).
func videoSHA(j core.MediaJob, path string) (string, error) {
	if s := strings.ToLower(j.Sha256); validSHA(s) {
		return s, nil
	}
	f, err := os.Open(path) // #nosec G304 -- our temporary file
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// cropKey names a crop in the bucket: the file's SHA-256, then the face's
// place in its picture. The same file always gives the same keys, so a
// retry writes over its own crops.
func cropKey(sha string, i int) string {
	return fmt.Sprintf("%s/%d.jpg", sha, i)
}

// frameCropKey names a video face's crop: the file's SHA-256, the frame's
// place among the frames taken, then the face's place in the frame.
func frameCropKey(sha string, frame, i int) string {
	return fmt.Sprintf("%s/f%d-%d.jpg", sha, frame, i)
}

// linkChecked links the job to its file when the file's faces were looked
// for already, and reports whether they were.
func (w *Worker) linkChecked(ctx context.Context, sha string, j core.MediaJob) (bool, error) {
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

// facesKnown links the job to its file when the file's faces were looked
// for already, by the announced SHA-256 (no fetch needed). A file announced
// without one (fbs's, queued before 25 December 2026) is known once this
// media is linked to a file.
func (w *Worker) facesKnown(ctx context.Context, j core.MediaJob) (bool, error) {
	sha := strings.ToLower(j.Sha256)
	if !validSHA(sha) {
		return w.P.Store.FacesLinked(ctx, j.MediaID)
	}
	return w.linkChecked(ctx, sha, j)
}

// facesHold is how long a file waits for the budget with faces on, once its
// faces were looked for: long enough that the files whose faces are still to
// be looked for get their turn, rather than the same ones again and again.
const facesHold = 2 * time.Hour

// budgetHold is how long a file waits for the day's budget before it is
// looked at again; never past midnight, when the budget starts again, nor
// past the next hour when the budget opens by the hour (pipeline.Budget.Wait):
// the hour's money then goes to the newest files of all.
func (w *Worker) budgetHold(j core.MediaJob) time.Duration {
	route, hold := core.RouteImage, 10*time.Minute
	if j.IsVideo() {
		route = core.RouteVideo
	}
	if w.facesOn(j) {
		now := time.Now()
		hold = min(facesHold, w.P.Store.DayStart(now).AddDate(0, 0, 1).Sub(now)+time.Second)
	}
	return w.P.Budget.Wait(route, hold)
}

// findFaces looks for the faces in an image the worker holds (img: the
// file's bytes, or its JPEG conversion) and keeps them, linked to this
// media. errFacesUnavailable when it can't be done now.
func (w *Worker) findFaces(ctx context.Context, j core.MediaJob, img []byte) error {
	sha := fileSHA(j, img)
	if done, err := w.linkChecked(ctx, sha, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	} else if done {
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

// frameFace is a face found in one of a video's frames.
type frameFace struct {
	// frame: its place among the frames taken; checked: among the frames
	// the server read (Face.frame).
	frame, checked, idx int
	face                faces.Face
}

// bestFaces keeps a video's best face of each person: by quality, best
// first, a face as alike as same to one kept already (cosine similarity)
// is the same person, and is counted as a duplicate. The faces kept come
// back in frame order.
func bestFaces(all []frameFace, same float32) (kept []frameFace, duplicate int) {
	order := make([]frameFace, len(all))
	copy(order, all)
	sort.SliceStable(order, func(a, b int) bool { return order[a].face.Quality() > order[b].face.Quality() })
	for _, c := range order {
		dup := false
		for _, k := range kept {
			if faces.Similarity(c.face.Vector, k.face.Vector) >= same {
				dup = true
				break
			}
		}
		if dup {
			duplicate++
			continue
		}
		kept = append(kept, c)
	}
	sort.SliceStable(kept, func(a, b int) bool {
		if kept[a].frame != kept[b].frame {
			return kept[a].frame < kept[b].frame
		}
		return kept[a].idx < kept[b].idx
	})
	return kept, duplicate
}

// findVideoFaces looks for the faces in a video's frames (taken at
// analysis.faces.frame_side) and keeps them, each with its frame's time:
// the best face of each person (analysis.faces.video_dedupe), or every
// frame's. A frame the server can't read or refuses is passed over; a
// video none of whose frames it reads is kept as looked at (unreadable),
// unless it refused one: then nothing is kept, as for an image.
// errFacesUnavailable when it can't be done now.
func (w *Worker) findVideoFaces(ctx context.Context, j core.MediaJob, sha string, f *Frames) error {
	if done, err := w.linkChecked(ctx, sha, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	} else if done {
		return nil
	}
	file := store.FaceFile{SHA256: sha, Status: store.FacesChecked}
	var all []frameFace
	unreadable, refused := 0, 0
	for i, img := range f.Images {
		r, err := w.Faces.Detect(ctx, img)
		switch {
		case errors.Is(err, faces.ErrUnreadable):
			unreadable++
			continue
		case errors.Is(err, faces.ErrRefused):
			refused++
			slog.Warn("analysis: the face server refused a video frame", "media", j.MediaID, "platform", j.Platform, "frame", i, "err", err)
			continue
		case err != nil:
			return fmt.Errorf("%w: %w", errFacesUnavailable, err)
		}
		if file.Frames == 0 {
			file.Detector, file.Embedder, file.Width, file.Height = r.Detector, r.Embedder, r.Width, r.Height
		}
		file.Frames++
		file.Found += r.Found
		file.Small += r.Skipped.Small
		file.Turned += r.Skipped.Turned
		file.OverLimit += r.Skipped.OverLimit
		file.Blurred += r.Skipped.Blurred
		for k, face := range r.Faces {
			all = append(all, frameFace{frame: i, checked: file.Frames - 1, idx: k, face: face})
		}
	}
	if file.Frames == 0 {
		if refused > 0 {
			ametrics.FaceFiles.WithLabelValues("refused").Inc()
			return nil
		}
		if _, err := w.P.Store.StoreFaces(ctx, store.FaceFile{SHA256: sha, Status: store.FacesUnreadable}, nil, j); err != nil {
			return fmt.Errorf("%w: %w", errFacesUnavailable, err)
		}
		ametrics.FaceFiles.WithLabelValues("unreadable").Inc()
		return nil
	}
	if unreadable > 0 {
		slog.Info("analysis: video frames the face server can't read, passed over", "media", j.MediaID, "frames", unreadable)
	}
	kept := all
	if w.P.Cfg.Faces.VideoDedupe {
		kept, file.Duplicate = bestFaces(all, float32(w.P.Cfg.Faces.VideoSame))
	}
	stored := make([]store.StoredFace, 0, len(kept))
	for _, c := range kept {
		key := frameCropKey(sha, c.frame, c.idx)
		if err := w.Crops.Put(ctx, key, c.face.Crop); err != nil {
			return fmt.Errorf("%w: crop: %w", errFacesUnavailable, err)
		}
		var ms int64
		if c.frame < len(f.TimesMS) {
			ms = f.TimesMS[c.frame]
		}
		fc := c.face
		stored = append(stored, store.StoredFace{FrameMS: &ms, Frame: c.checked, Index: c.idx, Box: fc.Box, Landmarks: fc.Landmarks, Score: fc.Score,
			Yaw: fc.Yaw, Roll: fc.Roll, Sharpness: fc.Sharpness, Quality: fc.Quality(), Embedder: file.Embedder, Vector: fc.Vector, CropKey: key})
	}
	file.Kept = len(stored)
	if _, err := w.P.Store.StoreFaces(ctx, file, stored, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	ametrics.Faces.WithLabelValues("duplicate").Add(float64(file.Duplicate))
	ametrics.FaceFiles.WithLabelValues("checked").Inc()
	return nil
}

// videoFaces is findVideoFaces for a video at path (its temporary copy).
func (w *Worker) videoFaces(ctx context.Context, j core.MediaJob, path string, f *Frames) error {
	sha, err := videoSHA(j, path)
	if err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	return w.findVideoFaces(ctx, j, sha, f)
}

// facesAlone looks for a file's faces when nothing else will be done with
// it now: its vision call waits for the budget, or its vision result is
// reused from an identical file. The file is fetched (unless its faces
// are known by its SHA-256) and read as for the vision call: an image
// decoded, a video's frames taken (without its audio). Only
// errFacesUnavailable is returned; a file that can't be fetched or read is
// left to the vision path, which says so.
func (w *Worker) facesAlone(ctx context.Context, j core.MediaJob) error {
	if known, err := w.facesKnown(ctx, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	} else if known {
		return nil
	}
	if j.IsVideo() {
		path, err := w.fetchVideo(ctx, j)
		if err != nil {
			slog.Info("analysis: video not fetched for its faces", "media", j.MediaID, "err", err)
			return nil
		}
		defer func() { _ = os.Remove(path) }()
		f, err := w.video(ctx, j, path, 0, false)
		if err != nil {
			slog.Info("analysis: video frames not taken for its faces", "media", j.MediaID, "err", err)
			return nil
		}
		defer func() { _ = f.Close() }()
		return w.videoFaces(ctx, j, path, f)
	}
	var buf bytes.Buffer
	if _, err := w.Objects.Fetch(ctx, j.Bucket, j.Key, w.Cfg.ImageMaxBytes, &buf); err != nil {
		slog.Info("analysis: file not fetched for its faces", "media", j.MediaID, "err", err)
		return nil
	}
	_, faceImg, _, err := w.readImage(ctx, j, buf.Bytes())
	if err != nil {
		slog.Info("analysis: file not read for its faces", "media", j.MediaID, "err", err)
		return nil
	}
	return w.findFaces(ctx, j, faceImg)
}

// avatarWait: the day's analysis.faces.avatar_daily_cap is reached; the
// picture waits For, until the next day, without losing a try.
type avatarWait struct{ For time.Duration }

func (e *avatarWait) Error() string {
	return "media: commenters' pictures checked today reached the cap"
}

// avatarFaces looks for the faces of a commenter's profile picture (the
// owner's D-097), within analysis.faces.avatar_daily_cap pictures sent a
// day (0: none). A picture looked at before (the same SHA-256: a default
// avatar, say) is only linked, and uses none of the cap. Over the cap it
// waits for the next day (*avatarWait), unless its deadline is near: then
// it goes on without its faces. errFacesUnavailable gives its slot back.
func (w *Worker) avatarFaces(ctx context.Context, j core.MediaJob) error {
	limit := w.P.Cfg.Faces.AvatarDailyCap
	if limit <= 0 {
		return nil
	}
	if known, err := w.facesKnown(ctx, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	} else if known {
		ametrics.FaceAvatars.WithLabelValues("reused").Inc()
		return nil
	}
	now := time.Now()
	ok, err := w.P.Store.FaceAvatarSlot(ctx, now, limit)
	if err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	if !ok {
		if w.facesCanWait(j) {
			ametrics.FaceAvatars.WithLabelValues("capped").Inc()
			return &avatarWait{For: w.P.Store.DayStart(now).AddDate(0, 0, 1).Sub(now) + time.Minute}
		}
		ametrics.FaceAvatars.WithLabelValues("dropped").Inc()
		return nil
	}
	if err := w.facesOnly(ctx, j); err != nil {
		if uerr := w.P.Store.FaceAvatarUnslot(context.WithoutCancel(ctx), now); uerr != nil {
			slog.Warn("analysis: a commenter's picture slot not given back", "err", uerr)
		}
		return err
	}
	ametrics.FaceAvatars.WithLabelValues("checked").Inc()
	return nil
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
