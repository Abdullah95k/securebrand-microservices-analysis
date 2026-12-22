package media

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
)

// ErrNoFFmpeg means video analysis is enabled but ffmpeg is missing: the
// image needs the analysis-media target.
var ErrNoFFmpeg = errors.New("media: ffmpeg not found (build the image with --target analysis-media)")

// Frames are a video's key frames and audio, extracted to a temp dir.
type Frames struct {
	Dir    string
	Images [][]byte
	// TimesMS: each frame's time in the video, in milliseconds (about: the
	// frame nearest each step of the interval).
	TimesMS []int64
	// Large: the same frames, larger, for the QR reader (nil: not asked for).
	Large [][]byte
	Audio []byte // mono 16 kHz MP3, nil when the video has no audio
}

// Close removes the temporary files.
func (f *Frames) Close() error {
	if f.Dir == "" {
		return nil
	}
	return os.RemoveAll(f.Dir)
}

// ExtractFrames runs ffmpeg on a video file: up to maxFrames evenly spaced
// frames scaled to side pixels on the longer side, and the first
// maxSeconds of audio.
func ExtractFrames(ctx context.Context, ffmpeg, video, tempDir string, durationMS int64, maxFrames, side, maxSeconds int) (*Frames, error) {
	return extractFrames(ctx, ffmpeg, video, tempDir, durationMS, maxFrames, side, side, 0, maxSeconds, true)
}

// extractFrames is ExtractFrames with the frames' longer side between
// floor and side: the video's own when it falls between (frames for faces
// aren't enlarged past the video), and the audio only withAudio. floor ==
// side scales every frame to side. large > 0 takes the same frames a second
// time with that longer side (Frames.Large), not enlarged past floor.
func extractFrames(ctx context.Context, ffmpeg, video, tempDir string, durationMS int64, maxFrames, side, floor, large, maxSeconds int, withAudio bool) (*Frames, error) {
	if _, err := exec.LookPath(ffmpeg); err != nil {
		return nil, ErrNoFFmpeg
	}
	dir, err := os.MkdirTemp(tempDir, "sb-video-")
	if err != nil {
		return nil, err
	}
	f := &Frames{Dir: dir}
	dur := float64(durationMS) / 1000
	if dur <= 0 {
		dur = 30
	}
	if maxSeconds > 0 && dur > float64(maxSeconds) {
		dur = float64(maxSeconds)
	}
	interval := dur / float64(max(maxFrames, 1))
	if interval < 1 {
		interval = 1
	}
	floor = min(floor, side)
	output := func(side, quality int, name string) []string {
		return []string{"-vf", fmt.Sprintf("fps=1/%.3f,scale='if(gt(iw,ih),min(%d,max(%d,iw)),-2)':'if(gt(iw,ih),-2,min(%d,max(%d,ih)))'",
			interval, side, floor, side, floor), "-frames:v", strconv.Itoa(maxFrames), "-q:v", strconv.Itoa(quality), filepath.Join(dir, name)}
	}
	// Two decoding threads: ffmpeg's memory grows with its threads, and it
	// counts against the container's limit (analysis.media.worker_memory_mib).
	frameArgs := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-threads", "2", "-t", strconv.Itoa(int(dur) + 1), "-i", video}
	frameArgs = append(frameArgs, output(side, 4, "f%03d.jpg")...)
	if large > 0 {
		frameArgs = append(frameArgs, output(large, 3, "l%03d.jpg")...)
	}
	// #nosec G204 -- ffmpeg path from config, arguments built here
	if out, err := exec.CommandContext(ctx, ffmpeg, frameArgs...).CombinedOutput(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("ffmpeg frames: %w: %s", err, lastLine(out))
	}
	if f.Images, err = readAll(dir, "f*.jpg"); err == nil {
		f.Large, err = readAll(dir, "l*.jpg")
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	for i := range f.Images {
		// The fps filter's first frame is at the start, then one each
		// interval.
		f.TimesMS = append(f.TimesMS, int64(math.Round(float64(i)*interval*1000)))
	}
	if len(f.Images) == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("%w: no frames extracted", ErrUndecodable)
	}
	if !withAudio {
		return f, nil
	}
	audio := filepath.Join(dir, "audio.mp3")
	audioArgs := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-threads", "2", "-i", video, "-vn", "-ac", "1", "-ar", "16000",
		"-c:a", "libmp3lame", "-b:a", "32k", "-t", strconv.Itoa(max(maxSeconds, 1)), audio}
	// #nosec G204 -- as above
	if _, err := exec.CommandContext(ctx, ffmpeg, audioArgs...).CombinedOutput(); err == nil {
		if b, err := os.ReadFile(audio); err == nil && len(b) > 1024 { // #nosec G304
			f.Audio = b
		}
	}
	return f, nil
}

// readAll reads a directory's files that match, in the order of their names.
func readAll(dir, pattern string) ([][]byte, error) {
	files, _ := filepath.Glob(filepath.Join(dir, pattern))
	sort.Strings(files)
	var out [][]byte
	for _, p := range files {
		b, err := os.ReadFile(p) // #nosec G304 -- our temp dir
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func lastLine(b []byte) string {
	s := string(b)
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	if i := lastIndex(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func lastIndex(s string, c byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == c {
			return i
		}
	}
	return -1
}
